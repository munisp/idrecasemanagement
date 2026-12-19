// Author: Patrick Munis at newwave
package main

// Agentic copilot — Phase 1: grounded, READ-ONLY case briefs.
//
// Value model (from the workload analysis): a case manager's expensive
// minutes go to RECONSTRUCTING context — eligibility posture, what the
// documents actually say, which numbers conflict. The copilot eliminates
// the reconstruction: on demand it assembles the facts the platform has
// ALREADY VERIFIED (auto-eligibility core, trusted doc-intel extractions,
// triage lane, SLA) and has the local ollama render them as a decision-
// ready brief. The worker confirms instead of assembling.
//
// Hard boundaries (deliberate, non-negotiable):
//   - ADVISORY ONLY. The brief never touches case state, never decides,
//   	is labeled DRAFT in the activity stream, and its generation is
//   	audit-logged. Payment determinations stay with the human reviewer.
//   - GROUNDED OR SILENT. The prompt carries only platform-verified facts
//   	and instructs the model to write "not in record" for anything absent.
//   	Low-confidence doc-intel fields are explicitly flagged as such.
//   - ONE BOUNDED CALL. The endpoint is the shared LOCAL ollama (known OOM
//   	history) — a single temperature-0 call with a token cap, never an
//   	agent loop. LangGraph-style multi-step loops were evaluated and
//   	rejected: Temporal already owns durable orchestration on this
//   	platform, and per-step LLM loops are the wrong economics against a
//   	single shared 7B endpoint.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	chi "github.com/go-chi/chi/v5"
)

// copilotDocFact is one analyzed document's trusted view for the brief.
type copilotDocFact struct {
	DocType       string         `json:"doc_type"`
	Status        string         `json:"status"`
	TrustedFields map[string]any `json:"trusted_fields,omitempty"`
	LowConfidence []string       `json:"low_confidence_fields,omitempty"`
	FindingIssues []string       `json:"findings,omitempty"`
}

// copilotFacts is everything the brief is allowed to know. Every element is
// platform-derived; nothing is model-generated upstream of the prompt.
type copilotFacts struct {
	CaseNumber          string   `json:"case_number"`
	InternalStatus      string   `json:"internal_status"`
	AgencyStatus        string   `json:"agency_status"`
	ServiceLine         string   `json:"service_line,omitempty"`
	FilingPartyType     string   `json:"filing_party_type,omitempty"`
	DisputedAmountCents int64    `json:"disputed_amount_cents"`
	QPACents            int64    `json:"qpa_cents"`
	OpenedAt            string   `json:"opened_at"`
	TriageLane          string   `json:"triage_lane"`
	SLADaysRemaining    int      `json:"sla_days_remaining"`
	EligibilityResult   string   `json:"eligibility_result,omitempty"`
	EligibilityReason   string   `json:"eligibility_reason,omitempty"`
	EligibilityMissing  []string `json:"eligibility_missing_inputs,omitempty"`
	// LastEligibilityReview is the most recent ACTUAL human/auto decision
	// on record (eligibility_reviews), distinct from EligibilityResult
	// above, which is a fresh re-derivation from current case/doc data --
	// without this, the brief had no way to know a human already reviewed
	// and decided eligibility, even when that decision was on record.
	LastEligibilityReview string           `json:"last_eligibility_review,omitempty"`
	Documents             []copilotDocFact `json:"documents,omitempty"`
	RecentActivity        []string         `json:"recent_activity,omitempty"`
	// 2026-12-08: the November features, so the assistant can answer about them on a case.
	AssignedTo         string             `json:"assigned_to,omitempty"` // "not assigned" when nobody is
	Claims             []copilotClaimFact `json:"claims,omitempty"`
	PartialEligibility string             `json:"partial_eligibility,omitempty"`
	FiledDateChanges   []string           `json:"filed_date_changes,omitempty"`
	DraftsWaitingInQA  []string           `json:"drafts_waiting_in_qa,omitempty"`
	Refunds            []string           `json:"refunds,omitempty"`
	ProgramDates       map[string]string  `json:"program_dates,omitempty"`
	FinalOrderNumber   string             `json:"final_order_number,omitempty"`
}

// copilotClaimFact is one claim on the dispute (case_claims).
type copilotClaimFact struct {
	ClaimNumber      string `json:"claim_number,omitempty"`
	CPT              string `json:"cpt,omitempty"`
	Provider         string `json:"provider,omitempty"`
	DisputedCents    int64  `json:"disputed_cents,omitempty"`
	IneligibleReason string `json:"ineligible_reason,omitempty"`
}

// copilotPrompt renders the system+user pair. The grounding contract is
// stated as instructions AND enforced structurally: the user message is a
// JSON fact sheet, so the model has no reason (and no permission) to reach
// outside it.
func copilotPrompt(f copilotFacts) (system, user string) {
	system = `You are a case-review assistant inside a No Surprises Act IDRE case-management platform.
Write a decision-preparation brief for the human case worker, in exactly these sections:
1. ELIGIBILITY BRIEF — posture, rule basis, and (if listed) exactly which inputs are missing for auto-adjudication.
2. EVIDENCE COMPARISON — what the analyzed documents establish, QPA vs disputed amount when both present, and any conflicts between documents.
3. UNCERTAINTIES — low-confidence fields, findings, and anything a human must verify before relying on this brief.
Rules: use ONLY the JSON facts below. If a fact is absent write "not in record". NEVER invent identifiers, amounts, dates, or parties. Cite the source field for every number (e.g. "per doc eob trusted field allowed_amount_usd"). Keep each section to 1-2 short sentences — this runs on a slow local model, so brevity matters; target 120 words total, never more than 200. Close with one line: "DRAFT — advisory only; not a determination."`
	facts, _ := json.MarshalIndent(f, "", "  ")
	user = "CASE FACT SHEET (platform-verified):\n" + string(facts)
	return system, user
}

// ollamaChat is one bounded OpenAI-compatible chat call against the LOCAL
// ollama. Extracted pure for testing (httptest fake).
func ollamaChat(ctx context.Context, endpoint, model, system, user string, maxTokens int) (string, error) {
	return ollamaChatMessages(ctx, endpoint, model, []map[string]string{
		{"role": "system", "content": system},
		{"role": "user", "content": user},
	}, maxTokens)
}

// Latency contract: the platform budget for one bounded call is under 60
// seconds end to end (see deploy/ollama/README.md "Response-time budget").
// Two server-side levers live here; the rest live on the Ollama host.
//
//	copilotMaxPromptBytes caps the prompt we will pay prefill for. Prompt
//	evaluation is the dominant latency term on modest hardware — an
//	unbounded fact sheet or a long thread can cost minutes of prefill
//	before a single token is generated. ~12 KB ≈ 3k tokens, comfortably
//	inside num_ctx 4096 with room for the response.
//
//	copilotHTTPTimeout fails the call past 90 s so a degraded model host
//	degrades the feature (briefing falls back to its structured narration,
//	party chat to its grounded template) instead of hanging the worker.
const (
	copilotMaxPromptBytes = 12000
	copilotHTTPTimeout    = 90 * time.Second
)

// budgetMessages enforces copilotMaxPromptBytes on the total prompt. System
// prompts are short and load-bearing, so truncation lands on the largest
// non-system message, keeping its head and tail (the head carries the
// question, the tail the most recent facts) and marking the cut.
func budgetMessages(messages []map[string]string) []map[string]string {
	total := 0
	for _, m := range messages {
		total += len(m["content"])
	}
	if total <= copilotMaxPromptBytes {
		return messages
	}
	big, bigLen := -1, 0
	for i, m := range messages {
		if m["role"] == "system" {
			continue
		}
		if len(m["content"]) > bigLen {
			big, bigLen = i, len(m["content"])
		}
	}
	if big < 0 {
		return messages
	}
	keep := bigLen - (total - copilotMaxPromptBytes)
	if keep < 2000 {
		keep = 2000 // never gut a message below a usable fragment
	}
	head := keep * 2 / 3
	tail := keep - head
	c := messages[big]["content"]
	out := make([]map[string]string, len(messages))
	copy(out, messages)
	out[big] = map[string]string{
		"role":    messages[big]["role"],
		"content": c[:head] + "\n[...middle truncated to meet the latency budget...]\n" + c[len(c)-tail:],
	}
	return out
}

// ollamaChatMessages is the shared wire call — the chat thread's history
// variant and the single-shot primitives both bottom out here.
func ollamaChatMessages(ctx context.Context, endpoint, model string, messages []map[string]string, maxTokens int) (string, error) {
	// Deterministic decode contract (see deploy/ollama/): temperature 0 makes
	// sampling greedy; the fixed seed pins any residual sampling the server
	// applies; bitwise-stable replay additionally requires single-stream
	// serving (OLLAMA_NUM_PARALLEL=1) and a pinned quantization — batched
	// kernels are not bit-identical across load shapes, on any stack.
	body, _ := json.Marshal(map[string]any{
		"model":       model,
		"messages":    budgetMessages(messages),
		"temperature": 0,
		"seed":        42,
		"max_tokens":  maxTokens,
		"stream":      false,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(endpoint, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: copilotHTTPTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("ollama response not parseable: %w", err)
	}
	if out.Error != nil {
		return "", fmt.Errorf("ollama: %s", out.Error.Message)
	}
	if len(out.Choices) == 0 || strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", fmt.Errorf("ollama returned no content (HTTP %d)", resp.StatusCode)
	}
	return strings.TrimSpace(out.Choices[0].Message.Content), nil
}

// gatherCopilotFacts assembles the fact sheet from platform records.
func (s *server) gatherCopilotFacts(r *http.Request, tenant, caseID string) (copilotFacts, error) {
	tbl := sanitizeTenant(tenant)
	var f copilotFacts
	var batchID, dupOf *string
	var opened time.Time
	var details []byte
	err := s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT case_number, coalesce(internal_status,''), coalesce(agency_status,''),
		        coalesce(service_line,''), coalesce(details,'{}'::jsonb),
		        coalesce(disputed_amount_cents,0), coalesce(qpa_cents,0),
		        opened_at, batch_id::text, duplicate_of::text
		 FROM tenant_%s.cases WHERE id=$1`, tbl), caseID,
	).Scan(&f.CaseNumber, &f.InternalStatus, &f.AgencyStatus, &f.ServiceLine, &details,
		&f.DisputedAmountCents, &f.QPACents, &opened, &batchID, &dupOf)
	if err != nil {
		return f, err
	}
	f.OpenedAt = opened.Format("2006-01-02")
	var d map[string]any
	_ = json.Unmarshal(details, &d)
	if v, _ := d["filing_party_type"].(string); v != "" {
		f.FilingPartyType = v
	}

	// Lane: same signal logic as listCases' triageLaneSQL, computed Go-side
	// for one case. Escalation history escalates to COMPLEX.
	hasEscalation := false
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT EXISTS(SELECT 1 FROM tenant_%s.escalations WHERE case_id=$1)`, tbl), caseID,
	).Scan(&hasEscalation)
	switch {
	case batchID != nil || dupOf != nil || f.DisputedAmountCents >= 10000000 || hasEscalation:
		f.TriageLane = "COMPLEX"
	case f.QPACents > 0 && f.DisputedAmountCents > 0:
		f.TriageLane = "AUTO_REVIEW"
	default:
		f.TriageLane = "STANDARD"
	}
	// SLA via the repo's own slaDaysSQL (calendar approximation here; exact
	// business days on the NG platform — one expression, per-repo behavior).
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT %s FROM tenant_%s.cases c WHERE c.id=$1`, slaDaysSQL, tbl), caseID,
	).Scan(&f.SLADaysRemaining)

	// Eligibility posture from the SAME pure core as auto/manual review.
	if cfg := s.loadProgram(r, tenant); cfg != nil {
		if in, derr := s.deriveEligibilityInput(r, tenant, caseID); derr == nil {
			if missing := missingEligibilityInputs(cfg, in); len(missing) > 0 {
				f.EligibilityResult = "NEEDS_HUMAN"
				f.EligibilityMissing = missing
			} else {
				f.EligibilityResult, f.EligibilityReason, _ = evalEligibility(cfg, in)
			}
		}
	}
	var lastResult, lastReason, lastBy string
	var lastAt time.Time
	if err := s.db.QueryRow(r.Context(), `
		SELECT result, coalesce(reason,''), decided_by, created_at
		FROM public.eligibility_reviews WHERE tenant=$1 AND case_id=$2
		ORDER BY created_at DESC LIMIT 1`, tenant, caseID).
		Scan(&lastResult, &lastReason, &lastBy, &lastAt); err == nil {
		reasonPart := ""
		if lastReason != "" {
			reasonPart = " (" + lastReason + ")"
		}
		f.LastEligibilityReview = fmt.Sprintf("%s%s — decided by %s on %s",
			lastResult, reasonPart, lastBy, lastAt.Format("2006-01-02"))
	}

	// Trusted document views: latest analysis per doc_type. Only the
	// verified normalized fields are offered as fact; low-confidence fields
	// are named so the brief can flag them instead of quoting them.
	rows, err := s.db.Query(r.Context(), `
		SELECT DISTINCT ON (coalesce(result->>'doc_type','unknown'))
		       coalesce(result->>'doc_type','unknown'), coalesce(status,''), result
		FROM public.doc_analysis
		WHERE tenant=$1 AND case_id=$2
		ORDER BY coalesce(result->>'doc_type','unknown'), created_at DESC
		LIMIT 12`, tenant, caseID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var d copilotDocFact
			var raw []byte
			if rows.Scan(&d.DocType, &d.Status, &raw) != nil {
				continue
			}
			var res map[string]any
			if json.Unmarshal(raw, &res) == nil {
				if norm, ok := res["normalized"].(map[string]any); ok && len(norm) > 0 {
					d.TrustedFields = norm
				}
				if conf, ok := res["field_confidence"].(map[string]any); ok {
					for k, v := range conf {
						if v == "low" {
							d.LowConfidence = append(d.LowConfidence, k)
						}
					}
				}
				if findings, ok := res["findings"].([]any); ok {
					for _, fnd := range findings {
						if m, ok := fnd.(map[string]any); ok {
							if iss, _ := m["issue"].(string); iss != "" {
								d.FindingIssues = append(d.FindingIssues, iss)
							}
						}
					}
				}
			}
			f.Documents = append(f.Documents, d)
		}
	}

	s.gatherNovemberFacts(r, tenant, caseID, tbl, d, &f)

	actRows, err := s.db.Query(r.Context(), `
		SELECT type || ' — ' || left(body, 300)
		FROM public.case_activities
		WHERE tenant=$1 AND case_id=$2 AND type <> 'COPILOT_BRIEF'
		ORDER BY created_at DESC LIMIT 8`, tenant, caseID)
	if err == nil {
		defer actRows.Close()
		for actRows.Next() {
			var line string
			if actRows.Scan(&line) == nil {
				f.RecentActivity = append(f.RecentActivity, line)
			}
		}
	}
	return f, nil
}

var copilotRoles = []string{"CASE_MANAGER", "ATTORNEY", "FEDERAL_ADMIN", "PLATFORM_ADMIN", serviceRole}

// copilotBrief handles POST /cases/{caseId}/copilot/brief — generate and
// persist a grounded advisory brief. Generation is audit-logged; the brief
// itself lands in case_activities labeled DRAFT, visible in the stream.
func (s *server) copilotBrief(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, copilotRoles...) {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return
	}
	if s.cfg.CopilotEndpoint == "" {
		http.Error(w, `{"error":"copilot disabled (COPILOT_ENDPOINT unset)"}`, http.StatusServiceUnavailable)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	id := chi.URLParam(r, "caseId")
	facts, err := s.gatherCopilotFacts(r, tenant, id)
	if err != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	system, user := copilotPrompt(facts)
	// 320 tokens ≈ 200 words, matching the prompt's own cap -- at this
	// model's observed ~3.3 tok/s on this hardware, 1200 meant a brief
	// could run 5-6 minutes and 504/502 at every proxy layer in front of
	// it (confirmed live). The real fix is the shorter prompt above; this
	// is just the hard backstop in case the model doesn't fully comply.
	brief, err := ollamaChat(r.Context(), s.cfg.CopilotEndpoint, s.cfg.CopilotModel, system, user, 320)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":  "copilot model unreachable — the brief is advisory; the facts below are still authoritative",
			"detail": err.Error(), "facts": facts,
		})
		return
	}
	attribution := fmt.Sprintf(
		"%s\n\n———\nDRAFT — advisory only; not a determination. model=%s generated=%s facts=platform-verified",
		brief, s.cfg.CopilotModel, time.Now().UTC().Format(time.RFC3339))
	s.logActivity(r.Context(), tenant, id, "COPILOT_BRIEF", truncate(attribution, 8000))
	s.logAudit(r.Context(), tenant, id, "COPILOT_BRIEF_GENERATED", map[string]any{
		"by": p.Subject, "model": s.cfg.CopilotModel, "lane": facts.TriageLane,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"brief": attribution, "facts": facts, "model": s.cfg.CopilotModel,
		"advisory": true,
	})
}

// copilotBriefLatest handles GET /cases/{caseId}/copilot/brief — the most
// recent persisted brief, 404 when none has been generated yet.
func (s *server) copilotBriefLatest(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, copilotRoles...) {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	id := chi.URLParam(r, "caseId")
	var body string
	var at time.Time
	err := s.db.QueryRow(r.Context(), `
		SELECT body, created_at FROM public.case_activities
		WHERE tenant=$1 AND case_id=$2 AND type='COPILOT_BRIEF'
		ORDER BY created_at DESC LIMIT 1`, tenant, id).Scan(&body, &at)
	if err != nil {
		http.Error(w, `{"error":"no brief generated yet"}`, http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"brief": body, "generated_at": at.UTC().Format(time.RFC3339), "advisory": true,
	})
}


// gatherNovemberFacts adds what the November 2026 features record on a case: who it is assigned to, its claims and
// partial eligibility, filed-date corrections, drafts waiting in QA (and whose turn), refunds, the program dates and the
// final order number. Every line is read from the record; a query that fails just leaves its fact out.
func (s *server) gatherNovemberFacts(r *http.Request, tenant, caseID, tbl string, details map[string]any, f *copilotFacts) {
	ctx := r.Context()
	var assignedTo, assignedRole string
	var programDates []byte
	if s.db.QueryRow(ctx, fmt.Sprintf(`SELECT coalesce(assigned_to,''), coalesce(assigned_role,''), coalesce(program_dates,'{}'::jsonb)
		FROM tenant_%s.cases WHERE id=$1`, tbl), caseID).Scan(&assignedTo, &assignedRole, &programDates) == nil {
		if assignedTo == "" {
			f.AssignedTo = "not assigned"
		} else {
			name := ""
			_ = s.db.QueryRow(ctx, `SELECT coalesce(max(display_name),'') FROM public.presence WHERE tenant=$1 AND user_sub=$2`,
				tenant, assignedTo).Scan(&name)
			if name == "" {
				name = "a staff member"
			}
			if assignedRole != "" {
				name += " (" + strings.ToLower(strings.ReplaceAll(assignedRole, "_", " ")) + ")"
			}
			f.AssignedTo = name
		}
		var dates map[string]any
		if json.Unmarshal(programDates, &dates) == nil && len(dates) > 0 {
			f.ProgramDates = map[string]string{}
			for k, v := range dates {
				if str, ok := v.(string); ok && str != "" {
					if len(str) > 10 {
						str = str[:10]
					}
					f.ProgramDates[k] = str
				}
			}
		}
	}
	if v, _ := details["final_order_number"].(string); v != "" {
		f.FinalOrderNumber = v
	}
	if rows, err := s.db.Query(ctx, `SELECT coalesce(claim_number,''), coalesce(cpt,''), coalesce(provider_name,''),
		coalesce(disputed_cents,0), coalesce(ineligible_reason,'') FROM public.case_claims
		WHERE tenant=$1 AND case_id=$2 ORDER BY id LIMIT 40`, tenant, caseID); err == nil {
		for rows.Next() {
			var c copilotClaimFact
			if rows.Scan(&c.ClaimNumber, &c.CPT, &c.Provider, &c.DisputedCents, &c.IneligibleReason) == nil {
				f.Claims = append(f.Claims, c)
			}
		}
		rows.Close()
		ineligible := 0
		for _, c := range f.Claims {
			if c.IneligibleReason != "" {
				ineligible++
			}
		}
		switch {
		case len(f.Claims) == 0:
			f.PartialEligibility = "no claims are recorded on this case"
		case ineligible == 0:
			f.PartialEligibility = fmt.Sprintf("NOT partially eligible: fully eligible, all %d claims are eligible and none is marked ineligible", len(f.Claims))
		case ineligible == len(f.Claims):
			f.PartialEligibility = fmt.Sprintf("NOT partially eligible: all %d claims are marked ineligible", len(f.Claims))
		default:
			f.PartialEligibility = fmt.Sprintf("PARTIALLY eligible: %d of %d claims marked ineligible, the rest go ahead",
				ineligible, len(f.Claims))
		}
	}
	if rows, err := s.db.Query(ctx, `SELECT coalesce(payload->>'from',''), coalesce(payload->>'to',''), coalesce(payload->>'reason',''),
		created_at FROM public.audit_log WHERE tenant=$1 AND case_id::text=$2 AND action='OPENED_DATE_CHANGED'
		ORDER BY created_at`, tenant, caseID); err == nil {
		for rows.Next() {
			var from, to, reason string
			var at time.Time
			if rows.Scan(&from, &to, &reason, &at) == nil {
				line := fmt.Sprintf("filed date corrected from %s to %s on %s", from, to, at.Format("2006-01-02"))
				if reason != "" {
					line += " (reason: " + reason + ")"
				}
				f.FiledDateChanges = append(f.FiledDateChanges, line)
			}
		}
		rows.Close()
	}
	if rows, err := s.db.Query(ctx, `SELECT artifact, pre_approved_at IS NOT NULL, created_at FROM public.qa_reviews
		WHERE tenant=$1 AND case_id=$2 AND status='PENDING' ORDER BY created_at LIMIT 10`, tenant, caseID); err == nil {
		for rows.Next() {
			var artifact string
			var checked bool
			var at time.Time
			if rows.Scan(&artifact, &checked, &at) == nil {
				step := "waiting for its first check"
				if checked {
					step = "checked, waiting for approval"
				}
				f.DraftsWaitingInQA = append(f.DraftsWaitingInQA, fmt.Sprintf("%s: %s (since %s)",
					strings.ReplaceAll(artifact, "_", " "), step, at.Format("2006-01-02")))
			}
		}
		rows.Close()
		if len(f.DraftsWaitingInQA) == 0 {
			f.DraftsWaitingInQA = []string{"none"}
		}
	}
	if len(f.FiledDateChanges) == 0 {
		f.FiledDateChanges = []string{"none: the case keeps the date it was filed"}
	}
	if rows, err := s.db.Query(ctx, `SELECT coalesce(kind,''), coalesce(status,''), coalesce(amount_cents,0), created_at
		FROM public.refunds WHERE tenant=$1 AND case_id=$2 ORDER BY created_at`, tenant, caseID); err == nil {
		for rows.Next() {
			var kind, status string
			var cents int64
			var at time.Time
			if rows.Scan(&kind, &status, &cents, &at) == nil {
				f.Refunds = append(f.Refunds, fmt.Sprintf("%s refund of $%.2f, %s, %s", strings.ToLower(kind),
					float64(cents)/100, strings.ToLower(status), at.Format("2006-01-02")))
			}
		}
		rows.Close()
	}
	if len(f.Refunds) == 0 {
		f.Refunds = []string{"none"}
	}
}
