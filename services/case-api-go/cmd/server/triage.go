// Author: Patrick Munis at newwave
package main

// Case-worker productivity: eligibility auto-adjudication + queue triage.
//
// The workload analysis is unambiguous about where case-manager minutes go:
// eligibility review is the single biggest sink (the federal program found
// the same — it is their primary processing bottleneck), and a FIFO queue
// forces expert judgment onto cases that needed one-click confirmation.
//
//   Lever 1 — auto-eligibility: evalEligibility is the SAME decision logic
//     checkEligibility has always used, refactored pure. autoEligibility
//     derives the inputs from the case record + analyzed document
//     extractions and only decides when every input the program rules
//     actually need is present — anything missing routes to a human with
//     an explicit "what's missing" list. Miss, don't guess: an auto
//     "ELIGIBLE" fabricated from absent evidence would be worse than no
//     automation.
//   Lever 2/4 — triage lanes + SLA: listCases computes a triage_lane
//     (AUTO_REVIEW | STANDARD | COMPLEX) and sla_days_remaining per case,
//     sortable (sort=sla = oldest first) and filterable (lane=). Lanes are
//     computed in SQL from signals the platform already has: batches,
//     duplicates, escalation history, dollar materiality, and whether the
//     numbers needed for a one-click confirm are even present.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	chi "github.com/go-chi/chi/v5"
)

// eligibilityInput is everything evalEligibility needs. Pointer fields are
// tri-state: nil = unknown (auto-adjudication must NOT decide on unknowns
// the rules would have used).
type eligibilityInput struct {
	ProviderType         string   `json:"provider_type"`
	Contracted           *bool    `json:"contracted"`
	DisputedAmountCents  int64    `json:"disputed_amount_cents"`
	FinalDeterminationAt string   `json:"final_determination_at"` // YYYY-MM-DD
	Flags                []string `json:"flags"`
	AORValid             *bool    `json:"aor_valid"`
	AORReason            string   `json:"aor_reason"`   // why the Admin found the AOR valid or not
	ServiceDate          string   `json:"service_date"` // YYYY-MM-DD, earliest date of service in dispute
	DisputeType          string   `json:"dispute_type"` // denied_in_full | denied_in_part | underpaid | overpaid
	// FiledOn is when the dispute was filed (YYYY-MM-DD): the filing window is about that day, not the day the
	// review happens to run. Empty = today (a check before filing).
	FiledOn string `json:"filed_on,omitempty"`
	// DeterminationFrom says where FinalDeterminationAt came from ("the case" | "the documents"), for the evidence.
	DeterminationFrom string `json:"determination_from,omitempty"`
}

// computedIneligibilityReasons: the reasons evalEligibility itself can give (beside the program's own
// eligibility.ineligibility_reasons, which an Admin ticks). GET /program publishes them, so every reason a review
// can carry is one the program lists.
var computedIneligibilityReasons = []string{"below_threshold", "over_filing_window", "service_before_program_start",
	"not_an_eligible_dispute_type", "unrecognized_provider_type", "aor_invalid_pending_attorney"}

// noOverrideReasons are computed INELIGIBLE results a reviewer may not set
// aside: the filing window is statutory and not extendable.
var noOverrideReasons = map[string]bool{"over_filing_window": true, "over_12_months": true}

// invalidEligibilityInput returns a message when a supplied date is not a YYYY-MM-DD calendar date, is in the
// future, or has the plan deciding the claim before the service was rendered; "" otherwise. Each is a date entered
// (or read) wrong, and each would have been measured as if it were true -- a determination dated next month is
// always inside the filing window.
func invalidEligibilityInput(in eligibilityInput) string {
	today := time.Now().UTC().Format("2006-01-02") // UTC is a few hours ahead of the program's day: never too strict
	for _, d := range []struct{ name, v string }{{"final_determination_at", in.FinalDeterminationAt}, {"service_date", in.ServiceDate}} {
		if d.v == "" {
			continue
		}
		if _, err := time.Parse("2006-01-02", d.v); err != nil {
			return d.name + " must be a date in YYYY-MM-DD form"
		}
		if d.v > today {
			return d.name + " is in the future (" + d.v + ")"
		}
	}
	if in.ServiceDate != "" && in.FinalDeterminationAt != "" && in.FinalDeterminationAt < in.ServiceDate {
		return "final_determination_at (" + in.FinalDeterminationAt + ") is before the service_date (" + in.ServiceDate +
			"): the plan decides a claim after the service"
	}
	return ""
}

// evalEligibility is the pure decision core shared by checkEligibility
// (human-invoked) and autoEligibility (system-invoked). Same rules, same
// thresholds, same window math — one implementation, two callers, so the
// auto path can never drift from what a human reviewer would compute.
func evalEligibility(cfg *ProgramConfig, in eligibilityInput) (result, reason string, evidence map[string]any) {
	result, reasons, evidence := evalEligibilityAll(cfg, in)
	if len(reasons) > 0 {
		reason = reasons[0]
	}
	return result, reason, evidence
}

// evalEligibilityAll checks every rule and returns every reason a dispute fails on, in rule order (client feedback
// 2026-12-19 #1: more than one reason may apply). The first reason is the one evalEligibility has always returned,
// so a review's recorded reason and its letter are unchanged; the others are kept as evidence["reasons"].
func evalEligibilityAll(cfg *ProgramConfig, in eligibilityInput) (result string, reasons []string, evidence map[string]any) {
	result = "ELIGIBLE"
	evidence = map[string]any{"flags": in.Flags, "provider_type": in.ProviderType}
	if in.AORValid != nil {
		evidence["aor_valid"] = *in.AORValid
		if strings.TrimSpace(in.AORReason) != "" {
			evidence["aor_reason"] = strings.TrimSpace(in.AORReason)
		}
	}

	// explicit ineligibility flags win
	for _, f := range in.Flags {
		if contains(cfg.Eligibility.Reasons, f) {
			reasons = append(reasons, f)
		}
	}
	// claim type: the program takes denied, underpaid and overpaid claims.
	if len(cfg.Eligibility.DisputeTypes) > 0 && in.DisputeType != "" {
		evidence["dispute_type"] = in.DisputeType
		if !contains(cfg.Eligibility.DisputeTypes, in.DisputeType) {
			reasons = append(reasons, "not_an_eligible_dispute_type")
		}
	}
	// date of service: only services rendered after the program start count.
	if cfg.Eligibility.ServicesAfter != "" && in.ServiceDate != "" {
		floor, ferr := time.Parse("2006-01-02", cfg.Eligibility.ServicesAfter)
		sd, serr := time.Parse("2006-01-02", in.ServiceDate)
		if ferr == nil && serr == nil {
			evidence["services_after"] = cfg.Eligibility.ServicesAfter
			evidence["service_date"] = in.ServiceDate
			if !sd.After(floor) {
				reasons = append(reasons, "service_before_program_start")
			}
		}
	}
	// filing window (12-month style): measured on the day the dispute was FILED. Using the day the review runs
	// would turn a dispute filed in time into a late one just because its review came after the deadline.
	if cfg.Eligibility.FilingWindowMonths > 0 && in.FinalDeterminationAt != "" {
		if fd, err := time.Parse("2006-01-02", in.FinalDeterminationAt); err == nil {
			deadline := fd.AddDate(0, cfg.Eligibility.FilingWindowMonths, 0)
			filed := time.Now()
			if in.FiledOn != "" {
				if f, err := time.Parse("2006-01-02", in.FiledOn); err == nil {
					filed = f
				}
			}
			evidence["final_determination_at"] = in.FinalDeterminationAt
			if in.DeterminationFrom != "" {
				evidence["determination_from"] = in.DeterminationFrom
			}
			evidence["filing_deadline"] = deadline.Format("2006-01-02")
			evidence["filed_on"] = filed.Format("2006-01-02")
			if filed.After(deadline) {
				reasons = append(reasons, "over_filing_window")
			}
		}
	}
	// threshold matrix. A provider_type that matches none of the configured
	// entries (typo, free-text mismatch, or simply blank) is a data error,
	// not "no threshold applies" -- FL's own matrix already has an explicit
	// "other" catch-all with min_cents:0 for anything that doesn't fit the
	// named categories, so a real submission always matches SOMETHING.
	// Silently falling through left evalEligibility defaulting to its
	// initial ELIGIBLE regardless of amount -- confirmed live, a malformed
	// provider_type passed eligibility at $1.
	knownType := false
	for _, th := range cfg.Eligibility.Thresholds {
		if th.ProviderType != in.ProviderType {
			continue
		}
		knownType = true
		if th.Contracted != nil && in.Contracted != nil && *th.Contracted != *in.Contracted {
			continue
		}
		evidence["threshold_min_cents"] = th.MinCents
		evidence["disputed_amount_cents"] = in.DisputedAmountCents
		if in.DisputedAmountCents < th.MinCents {
			reasons = append(reasons, "below_threshold")
		}
		break
	}
	if len(cfg.Eligibility.Thresholds) > 0 && !knownType {
		reasons = append(reasons, "unrecognized_provider_type")
	}
	if len(reasons) > 0 {
		if len(reasons) > 1 {
			evidence["reasons"] = reasons
		}
		return "INELIGIBLE", reasons, evidence
	}
	// AOR hold
	if in.AORValid != nil && !*in.AORValid {
		return "HOLD_AOR", []string{"aor_invalid_pending_attorney"}, evidence
	}
	return result, nil, evidence
}

// missingEligibilityInputs lists which rule-required inputs are absent.
// The auto path decides ONLY when this is empty (or the missing inputs
// belong to rules the program doesn't use).
func missingEligibilityInputs(cfg *ProgramConfig, in eligibilityInput) []string {
	var missing []string
	if len(cfg.Eligibility.Thresholds) > 0 {
		knownType := in.ProviderType != ""
		if knownType {
			knownType = false
			for _, th := range cfg.Eligibility.Thresholds {
				if th.ProviderType == in.ProviderType {
					knownType = true
					break
				}
			}
		}
		// Blank AND unrecognized (typo/corrupt data) both route to a human
		// -- evalEligibility now decides INELIGIBLE on an unrecognized type,
		// which is the right call for a human who explicitly submitted it,
		// but auto-adjudication shouldn't fire a closure letter off what
		// could just be a data-entry error it has no way to tell apart.
		if !knownType {
			missing = append(missing, "provider_type")
		}
	}
	// Network status only matters where it picks the threshold: FL's
	// physician/dentist threshold is the same either way, so a physician's
	// dispute is not held for it. With the provider type unknown, any
	// network-dependent threshold may be the one.
	needsContracted := false
	for _, th := range cfg.Eligibility.Thresholds {
		if in.ProviderType != "" && th.ProviderType != in.ProviderType {
			continue
		}
		if th.Contracted != nil {
			needsContracted = true
			break
		}
	}
	if needsContracted && in.Contracted == nil {
		missing = append(missing, "contracted")
	}
	if cfg.Eligibility.FilingWindowMonths > 0 && in.FinalDeterminationAt == "" {
		missing = append(missing, "final_determination_at")
	}
	return missing
}

// deriveEligibilityInput assembles the input from the case row and the
// case's analyzed documents (doc-intel persists ctx including normalized
// fields into public.doc_analysis.result). Details jsonb wins over
// document guesses — a value a human put on the case beats an extraction.
func (s *server) deriveEligibilityInput(r *http.Request, tenant, caseID string) (eligibilityInput, error) {
	tbl := sanitizeTenant(tenant)
	var in eligibilityInput
	var details []byte
	err := s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT coalesce(disputed_amount_cents,0), coalesce(details,'{}'::jsonb), coalesce(opened_at::date::text,'')
		 FROM tenant_%s.cases WHERE id=$1`, tbl), caseID).Scan(&in.DisputedAmountCents, &details, &in.FiledOn)
	if err != nil {
		return in, err
	}
	var d map[string]any
	_ = json.Unmarshal(details, &d)
	if v, _ := d["provider_type"].(string); v != "" {
		in.ProviderType = v
	}
	if v, ok := d["contracted"].(bool); ok {
		in.Contracted = &v
	}
	if v, _ := d["final_determination_at"].(string); v != "" {
		in.FinalDeterminationAt, in.DeterminationFrom = v, "the case"
	}
	if v, ok := d["aor_valid"].(bool); ok {
		in.AORValid = &v
	}
	if v, _ := d["service_date"].(string); v != "" {
		in.ServiceDate = v
	}
	if v, _ := d["dispute_type"].(string); v != "" {
		in.DisputeType = v
	}
	if arr, ok := d["eligibility_flags"].([]any); ok {
		for _, f := range arr {
			if s2, ok := f.(string); ok {
				in.Flags = append(in.Flags, s2)
			}
		}
	}
	// Document-derived fallbacks: with MULTIPLE EOBs/determinations on one
	// dispute (the common case — a claim bundle), the filing window runs from
	// the LAST EOB/determination date ("proof of timeliness: last_eob_date"
	// in program rules), not from whichever document happened to be analyzed
	// most recently. Take the max determination date across every analyzed EOB
	// and determination letter; ISO dates order lexicographically. Only a
	// determination date counts: a date of service is not one (it comes before
	// the plan decides, often by months), and using it made disputes filed in
	// time look late. The filing packet's claim table states the same dates (final determination, else denial),
	// so the latest of those and the documents' counts too. No determination date anywhere = the Admin enters it.
	if in.FinalDeterminationAt == "" {
		var fromDocs, fromClaims string
		// Any analyzed document's labelled decision date counts, whatever type it was read as: a final
		// determination letter read as "unrelated", or a filed set's "denials_eobs" / "final_determination_letter",
		// still states it, and only a date printed under a decision label is ever read as one (fields.py).
		_ = s.db.QueryRow(r.Context(), `
			SELECT coalesce(MAX(dt), '') FROM (
			  SELECT NULLIF(result->'normalized'->>'determination_date','') AS dt FROM public.doc_analysis
			  WHERE tenant=$1 AND case_id=$2 AND status LIKE 'ANALYZED%'
			  UNION ALL
			  SELECT NULLIF(result->'extracted'->>'determination_date','') FROM public.doc_analysis
			  WHERE tenant=$1 AND case_id=$2 AND status LIKE 'ANALYZED%') x
			WHERE dt ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$'`, tenant, caseID).Scan(&fromDocs)
		_ = s.db.QueryRow(r.Context(), `
			SELECT coalesce(MAX(coalesce(date_of_final_determination, date_of_denial))::text, '')
			FROM public.case_claims WHERE tenant=$1 AND case_id=$2`, tenant, caseID).Scan(&fromClaims)
		switch {
		case fromClaims != "" && fromClaims > fromDocs:
			in.FinalDeterminationAt, in.DeterminationFrom = fromClaims, "the filing packet's claims (latest final determination / denial)"
		case fromDocs != "":
			in.FinalDeterminationAt, in.DeterminationFrom = fromDocs, "the documents (the latest decision date they state)"
		}
	}
	// Earliest analyzed date of service, for the program-start floor. The
	// earliest is the conservative one: a single pre-program service line
	// makes that part of the dispute out of scope.
	if in.ServiceDate == "" {
		_ = s.db.QueryRow(r.Context(), `
			SELECT coalesce(MIN(NULLIF(result->'normalized'->>'service_date','')), '')
			FROM public.doc_analysis
			WHERE tenant=$1 AND case_id=$2 AND status LIKE 'ANALYZED%'
			  AND doc_type IN ('idr_claim','eob')`, tenant, caseID).Scan(&in.ServiceDate)
	}
	return in, nil
}

// packetProviderType maps the filing packet's provider type (and, for a hospital, its type of service) to the
// program's eligibility provider types.
func packetProviderType(d map[string]any) string {
	pt, _ := d["packet_provider_type"].(string)
	svc, _ := d["type_of_service"].(string)
	switch pt {
	case "Rural Hospital":
		return "rural_hospital"
	case "Hospital":
		switch svc {
		case "Hospital Inpatient":
			return "hospital_inpatient"
		case "Hospital Outpatient":
			return "hospital_outpatient"
		}
		return ""
	case "Physician/Medical Group", "Dentist":
		return "physician_dentist"
	case "":
		return ""
	}
	return "other"
}

// eligibilityInputs: GET /cases/{caseId}/eligibility/inputs -- what the case, its filing packet and its documents
// say for each eligibility input, without deciding (change log #9: the review form opens prefilled to verify).
func (s *server) eligibilityInputs(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, "CASE_MANAGER", "PM", "ATTORNEY", "TENANT_ADMIN", "FEDERAL_ADMIN", "PLATFORM_ADMIN") {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	in, err := s.deriveEligibilityInput(r, tenant, caseID)
	if err != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	// For the form only -- never for an automatic decision: what the filer stated on the packet, to verify.
	from := map[string]string{}
	var raw []byte
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`SELECT coalesce(details,'{}'::jsonb) FROM tenant_%s.cases WHERE id::text=$1`, sanitizeTenant(tenant)), caseID).Scan(&raw)
	var d map[string]any
	_ = json.Unmarshal(raw, &d)
	if in.ProviderType == "" {
		if v := packetProviderType(d); v != "" {
			in.ProviderType, from["provider_type"] = v, "filing packet"
		} else if pt, _ := d["packet_provider_type"].(string); pt == "Hospital" {
			// A hospital whose packet's type of service doesn't say inpatient or outpatient (2026-11-26): the claim
			// lines' type of service, then what the documents read (a UB-04's type of bill), else the reviewer chooses.
			var svc, docs string
			_ = s.db.QueryRow(r.Context(), `SELECT coalesce(string_agg(lower(type_of_service), ' '), '') FROM public.case_claims
				WHERE tenant=$1 AND case_id=$2`, tenant, caseID).Scan(&svc)
			_ = s.db.QueryRow(r.Context(), `SELECT coalesce(string_agg(result->'normalized'->>'provider_type', ' '), '') FROM public.doc_analysis
				WHERE tenant=$1 AND case_id=$2 AND status LIKE 'ANALYZED%'`, tenant, caseID).Scan(&docs)
			switch {
			case strings.Contains(svc, "inpatient") && !strings.Contains(svc, "outpatient"):
				in.ProviderType, from["provider_type"] = "hospital_inpatient", "filing packet (Hospital; the claims say inpatient)"
			case strings.Contains(svc, "outpatient") && !strings.Contains(svc, "inpatient"):
				in.ProviderType, from["provider_type"] = "hospital_outpatient", "filing packet (Hospital; the claims say outpatient)"
			case strings.Contains(docs, "hospital_inpatient") && !strings.Contains(docs, "hospital_outpatient"):
				in.ProviderType, from["provider_type"] = "hospital_inpatient", "filing packet (Hospital) and the documents (inpatient)"
			case strings.Contains(docs, "hospital_outpatient") && !strings.Contains(docs, "hospital_inpatient"):
				in.ProviderType, from["provider_type"] = "hospital_outpatient", "filing packet (Hospital) and the documents (outpatient)"
			default:
				from["provider_type_hint"] = "the filing packet says Hospital — choose inpatient or outpatient"
			}
		}
	}
	if in.ServiceDate == "" {
		_ = s.db.QueryRow(r.Context(), `SELECT coalesce(MIN(date_of_service)::text, '') FROM public.case_claims
			WHERE tenant=$1 AND case_id=$2`, tenant, caseID).Scan(&in.ServiceDate)
		if in.ServiceDate != "" {
			from["service_date"] = "filing packet"
		}
	}
	// Network status (2026-11-26): the packet's "Out-of-network provider" Yes/No, else what every analyzed
	// document that states it agrees on.
	if in.Contracted == nil {
		switch strings.ToLower(strings.TrimSpace(fmt.Sprint(d["out_of_network"]))) {
		case "yes", "true":
			v := false
			in.Contracted, from["contracted"] = &v, "filing packet"
		case "no", "false":
			v := true
			in.Contracted, from["contracted"] = &v, "filing packet"
		default:
			var docs string
			_ = s.db.QueryRow(r.Context(), `SELECT coalesce(string_agg(DISTINCT lower(result->'normalized'->>'contracted'), ','), '')
				FROM public.doc_analysis WHERE tenant=$1 AND case_id=$2 AND status LIKE 'ANALYZED%'
				AND lower(result->'normalized'->>'contracted') IN ('true','false')`, tenant, caseID).Scan(&docs)
			if docs == "true" || docs == "false" {
				v := docs == "true"
				in.Contracted = &v
			}
		}
	}
	// Claim type (2026-11-26): the packet's disputed issue; a denial is "in part" when the plan paid something
	// on the claims, "in full" when it paid nothing. Without a stated issue, claims with a denial on them say so.
	if in.DisputeType == "" {
		var paid, denied, billed, claims, unpaid int64
		_ = s.db.QueryRow(r.Context(), `SELECT coalesce(SUM(paid_cents),0),
			count(*) FILTER (WHERE date_of_denial IS NOT NULL OR coalesce(denial_reason,'') <> ''),
			coalesce(SUM(billed_cents),0), count(*), count(*) FILTER (WHERE coalesce(paid_cents,0) = 0)
			FROM public.case_claims WHERE tenant=$1 AND case_id=$2`, tenant, caseID).Scan(&paid, &denied, &billed, &claims, &unpaid)
		issue := strings.ToLower(fmt.Sprint(d["disputed_issue"]))
		denial := func() string {
			if paid > 0 {
				return "denied_in_part"
			}
			return "denied_in_full"
		}
		switch {
		case strings.Contains(issue, "underpa"):
			in.DisputeType, from["dispute_type"] = "underpaid", "filing packet"
		case strings.Contains(issue, "overpa"):
			in.DisputeType, from["dispute_type"] = "overpaid", "filing packet"
		case strings.Contains(issue, "denial") || strings.Contains(issue, "denied"):
			in.DisputeType, from["dispute_type"] = denial(), "filing packet"
		case denied > 0:
			in.DisputeType, from["dispute_type"] = denial(), "filing packet (its claims show a denial)"
		// No issue or denial stated: the amounts on the claim lines. Every claim paid something, less than billed:
		// underpaid. Nothing paid on any claim: denied in full.
		case claims > 0 && billed > 0 && unpaid == 0 && paid < billed:
			in.DisputeType, from["dispute_type"] = "underpaid", "filing packet (its claims were paid less than billed)"
		case claims > 0 && billed > 0 && paid == 0:
			in.DisputeType, from["dispute_type"] = "denied_in_full", "filing packet (nothing was paid on its claims)"
		}
	}
	if in.FinalDeterminationAt == "" {
		from["final_determination_hint"] = "no final determination or denial date is on the filing's claims or read from its documents — enter the last EOB / final determination date"
	} else if in.DeterminationFrom != "" && in.DeterminationFrom != "the case" {
		from["final_determination_at"] = in.DeterminationFrom
	}
	writeJSON(w, http.StatusOK, map[string]any{"inputs": in, "from_packet": from})
}

// persistEligibilityOutcome records the review and applies the same side
// effects as the manual endpoint (status moves, AOR notify, workflow signal,
// activity + audit). One helper, both callers.
func (s *server) persistEligibilityOutcome(r *http.Request, tenant, caseID, decidedBy,
	result, reason string, evidence map[string]any, opts eligibilityPersistOpts) string {
	ev, _ := json.Marshal(evidence)
	var reviewID string
	_ = s.db.QueryRow(r.Context(), `
		INSERT INTO public.eligibility_reviews (tenant, case_id, result, reason, evidence, decided_by, rule_version, borderline, override, override_reason)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING id`,
		tenant, caseID, result, reason, ev, decidedBy,
		opts.ruleVersion, opts.borderline, opts.override, opts.overrideReason).Scan(&reviewID)
	s.notifyEligibilityIssue(r, tenant, caseID, result, reason) // the PM hears of eligibility problems (change log #14)
	if opts.borderline {
		s.notify(r, tenant, "role:PM", "ELIGIBILITY_BORDERLINE",
			fmt.Sprintf("Case %s: borderline eligibility decision (%s) — PM second review required: %s",
				caseID, result, strings.Join(opts.borderlineReasons, "; ")), "#/cases/"+caseID)
	}
	if opts.override {
		s.caseAlertAll(r, tenant, caseID, "ELIGIBILITY_OVERRIDE",
			fmt.Sprintf("Case %s: INELIGIBLE overridden to ELIGIBLE by %s — reason: %s",
				caseID, decidedBy, opts.overrideReason), "#/cases/"+caseID)
	}

	reopened := false
	switch result {
	case "ELIGIBLE":
		s.tellRespondentOpened(r.Context(), tenant, caseID) // the other side is in the dispute now
		reopened = s.reopenIneligibleClosure(r, tenant, caseID)
	case "INELIGIBLE":
		s.tellRespondentClosed(r.Context(), tenant, caseID) // it was told of it: tell it it ended
	}
	switch result {
	case "HOLD_AOR":
		_, _ = s.db.Exec(r.Context(),
			fmt.Sprintf(`UPDATE tenant_%s.cases SET internal_status='Hold', agency_status='Other', updated_at=now() WHERE id=$1`, sanitizeTenant(tenant)), caseID)
		s.caseAlert(r, tenant, caseID, "AOR_REVIEW", fmt.Sprintf("Case %s: AOR flagged invalid — please confirm (case page, Eligibility review)", caseID), "", "ATTORNEY")
	case "INELIGIBLE":
		// Nothing to set here any more: "Provider Closure Letter Issued" is a
		// fact about a letter, so the status is taken when the Ineligible
		// Dispute letter has passed QA and gone out (afterLetterSent). The
		// case is frozen meanwhile by the review itself (caselock.go).
		s.notify(r, tenant, "role:CASE_MANAGER", "ELIGIBILITY_INELIGIBLE",
			fmt.Sprintf("Case %s: found ineligible (%s) — send the Ineligible Dispute letter through QA; the case closes when it has been sent", caseID, orDash(reason)), "#/cases/"+caseID)
	}
	var caseNumber string
	if err := s.db.QueryRow(r.Context(),
		fmt.Sprintf(`SELECT case_number FROM tenant_%s.cases WHERE id=$1`, sanitizeTenant(tenant)), caseID).Scan(&caseNumber); err == nil {
		wfID := fmt.Sprintf("AHCA-%s-%s", strings.ToUpper(tenant), caseNumber)
		sig := map[string]any{"result": result, "reason": reason}
		if reopened && s.tc != nil {
			// The closed case's workflow had ended with the ineligible letter: start it again with the new result as
			// its last signal, so the new run goes on to the acceptance letter instead of closing the case again.
			_, derr := s.tc.DescribeWorkflowExecution(r.Context(), wfID, "")
			if err := s.resumeCaseWorkflow(r.Context(), tenant, caseID, caseNumber, "Initial Review Pending", wfID, derr == nil,
				map[string]any{"name": "ELIGIBILITY_RESULT", "data": sig}); err != nil {
				slog.Error("reopen: workflow resume failed", "workflow", wfID, "err", err)
				_ = s.sigCase(r.Context(), tenant, caseID, wfID, "ELIGIBILITY_RESULT", sig)
			}
		} else {
			_ = s.sigCase(r.Context(), tenant, caseID, wfID, "ELIGIBILITY_RESULT", sig)
		}
	}
	// The SOP has the Admin tell the PM and the Coder the result.
	reasonSuffix := ""
	if reason != "" {
		reasonSuffix = " — " + strings.ReplaceAll(reason, "_", " ")
	}
	s.caseAlert(r, tenant, caseID, "ELIGIBILITY_RESULT",
		fmt.Sprintf("Case %s: eligibility %s%s", orDash(caseNumber), result, reasonSuffix), "", "PM", "CODER")
	if caseNumber != "" {
		s.fileEligibilityChecklist(r, tenant, caseID, caseNumber, result, reason, decidedBy, evidence)
	}
	s.logActivity(r.Context(), tenant, caseID, "ELIGIBILITY_REVIEW",
		fmt.Sprintf("Eligibility %s%s — evidence recorded (review %s, by %s)", result, orDash(" — "+reason), reviewID, decidedBy))
	s.logAudit(r.Context(), tenant, caseID, "ELIGIBILITY_DECIDED", map[string]any{
		"by": decidedBy, "result": result, "reason": reason, "review_id": reviewID,
		"rule_version": opts.ruleVersion, "borderline": opts.borderline,
		"override": opts.override, "override_reason": opts.overrideReason,
	})
	return reviewID
}

// autoEligibility (Lever 1): derive -> decide-if-complete -> persist.
// Returns NEEDS_HUMAN with the missing input list when the rules can't be
// fully evaluated from platform data — the case then surfaces in the human
// eligibility queue with the blanks already enumerated, which is itself a
// minutes-per-touch saving.
func (s *server) autoEligibility(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, "CASE_MANAGER", "FEDERAL_ADMIN", "PLATFORM_ADMIN", serviceRole) {
		http.Error(w, `{"error":"forbidden: the eligibility review is done by the Admin"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	id := chi.URLParam(r, "caseId")
	if !s.stepGuard(w, r, tenant, id, "eligibility") {
		return
	}
	cfg := s.loadProgram(r, tenant)
	if cfg == nil {
		http.Error(w, `{"error":"no program rules for tenant"}`, http.StatusBadRequest)
		return
	}
	in, err := s.deriveEligibilityInput(r, tenant, id)
	if err != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	// A date read off a document that is not a real calendar date ("2026-02-30")
	// would make evalEligibility skip the rule that needs it -- the filing
	// window or the service-date floor -- and decide without it. That is a
	// question for a person, not a pass.
	if msg := invalidEligibilityInput(in); msg != "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"result": "NEEDS_HUMAN", "missing": []string{strings.SplitN(msg, " ", 2)[0]}, "inputs": in,
			"detail": "a date read from the documents is not a valid calendar date (" + msg + "): enter it by hand",
		})
		return
	}
	if missing := missingEligibilityInputs(cfg, in); len(missing) > 0 {
		// What was found goes back too, so the form can be filled with it
		// and only the blanks are left to the Admin.
		writeJSON(w, http.StatusOK, map[string]any{
			"result": "NEEDS_HUMAN", "missing": missing, "inputs": in,
			"detail": "rule-required inputs are not derivable from the case record or analyzed documents",
		})
		return
	}
	result, reason, evidence := evalEligibility(cfg, in)
	// Claim by claim (partial eligibility, claim_level_eligibility.go), before the duplicate check below.
	result, reason = s.claimLevelEligibility(r.Context(), tenant, id, cfg, in, result, reason, evidence)
	// The same inputs give the same decision: running it again returns the review already on file instead of
	// recording a duplicate and repeating its side effects (notices, the ineligible letter task, the workflow signal).
	if inJSON, err := json.Marshal(in); err == nil {
		var prevID string
		if s.db.QueryRow(r.Context(), `
			SELECT id::text FROM (SELECT id, result, reason, decided_by, evidence FROM public.eligibility_reviews
			                      WHERE tenant=$1 AND case_id::text=$2 ORDER BY created_at DESC LIMIT 1) last
			WHERE decided_by = 'auto: case+document data' AND result=$3 AND coalesce(reason,'')=$4
			  AND evidence->'auto_inputs' = $5::jsonb`, tenant, id, result, reason, string(inJSON)).Scan(&prevID) == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"review_id": prevID, "result": result, "reason": reason, "evidence": evidence, "auto": true, "unchanged": true,
			})
			return
		}
	}
	evidence["auto_inputs"] = in
	bl := eligibilityBorderline(cfg, in, evidence)
	if conflicts := s.eligibilityConflicts(r, tenant, id); len(conflicts) > 0 {
		evidence["document_conflicts"] = conflicts
		bl = append(bl, conflicts...)
	}
	if inferred := s.inferredInputs(r, tenant, id); len(inferred) > 0 {
		evidence["inferred_inputs"] = inferred
		bl = append(bl, inferred...)
	}
	if len(bl) > 0 {
		evidence["borderline"] = true
		evidence["borderline_reasons"] = bl
	}
	reviewID := s.persistEligibilityOutcome(r, tenant, id,
		"auto: case+document data", result, reason, evidence, eligibilityPersistOpts{
			ruleVersion: eligibilityRuleVersion(cfg),
			borderline:  len(bl) > 0, borderlineReasons: bl,
		})
	s.markReviewedClaims(r.Context(), tenant, id, result, evidence)
	writeJSON(w, http.StatusOK, map[string]any{
		"review_id": reviewID, "result": result, "reason": reason,
		"evidence": evidence, "auto": true,
	})
}

// --- triage lanes + SLA (listCases enrichment) ----------------------------

// triageLaneSQL computes AUTO_REVIEW | STANDARD | COMPLEX from signals the
// platform already tracks. COMPLEX first (batched, duplicated, escalated,
// or high-materiality), then AUTO_REVIEW (everything needed for a one-click
// confirm is present and nothing is on fire), else STANDARD.
const triageLaneSQL = `
	CASE
	  WHEN c.batch_id IS NOT NULL OR c.duplicate_of IS NOT NULL
	       OR coalesce(c.disputed_amount_cents,0) >= 10000000
	       OR esc.case_id IS NOT NULL
	  THEN 'COMPLEX'
	  WHEN coalesce(c.qpa_cents,0) > 0 AND coalesce(c.disputed_amount_cents,0) > 0
	  THEN 'AUTO_REVIEW'
	  ELSE 'STANDARD'
	END`

// slaDaysSQL: 30 statutory business days ≈ 42 calendar days (the NG
// platform computes exact business days against its holidays table; the
// original uses the conservative calendar approximation).
const slaDaysSQL = `42 - GREATEST(0, (CURRENT_DATE - c.opened_at::date))`

// eligibilityProviderTypes lists the provider types the program's threshold
// matrix knows, in configured order.
func eligibilityProviderTypes(cfg *ProgramConfig) []string {
	var out []string
	for _, th := range cfg.Eligibility.Thresholds {
		if !contains(out, th.ProviderType) {
			out = append(out, th.ProviderType)
		}
	}
	return out
}

// eligibilityConflicts returns, as sentences, the places where an analyzed
// document disagrees with a value the case already carries. doc-intel keeps
// the first value it reads and records every later disagreement in
// details.eligibility_conflicts; nothing is overwritten.
func (s *server) eligibilityConflicts(r *http.Request, tenant, caseID string) []string {
	var raw []byte
	if err := s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT coalesce(details->'eligibility_conflicts','[]'::jsonb) FROM tenant_%s.cases WHERE id::text=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&raw); err != nil {
		return nil
	}
	return conflictSentences(raw)
}

// inferredInputs returns a sentence for each eligibility input the document
// reader worked out rather than read (today: the provider type, on a
// document with no place-of-service code). The decision still stands; the
// sentence makes it a borderline one, so the PM takes a second look.
func (s *server) inferredInputs(r *http.Request, tenant, caseID string) []string {
	var basis string
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT coalesce(details->>'provider_type_basis','') FROM tenant_%s.cases WHERE id::text=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&basis)
	if strings.HasPrefix(basis, "inferred") {
		return []string{"provider type was " + basis + " — confirm it before relying on the result"}
	}
	return nil
}

func conflictSentences(raw []byte) []string {
	var items []struct {
		Field    string `json:"field"`
		Case     any    `json:"case_value"`
		Document any    `json:"document_value"`
		Source   string `json:"document"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var out []string
	for _, it := range items {
		src := it.Source
		if src == "" {
			src = "a document"
		}
		out = append(out, fmt.Sprintf("documents disagree on %s: the case has %v, %s says %v",
			strings.ReplaceAll(it.Field, "_", " "), it.Case, src, it.Document))
	}
	return out
}

// reopenIneligibleClosure (client feedback 2026-12-19 #1, decided 2026-12-22): an Eligible review -- a corrected
// review or an approved override -- after the Ineligible Dispute letter has gone out reopens the case. Only a case the
// ineligible letter closed ("Ineligible - Closed"); a dismissal, an opt-out or a refund stays closed. The case goes back
// to Initial Review Pending, where an eligible case waits for its acceptance letter, and loses the closure reason.
func (s *server) reopenIneligibleClosure(r *http.Request, tenant, caseID string) bool {
	tag, err := s.db.Exec(r.Context(), fmt.Sprintf(`
		UPDATE tenant_%s.cases SET internal_status='Initial Review Pending', agency_status='Pending Initial Review',
		       details = details - 'withdrawal_dismissed_reason' - 'case_outcome', updated_at=now()
		 WHERE id::text=$1 AND internal_status='Provider Closure Letter Issued'
		   AND coalesce(details->>'case_outcome','')='Ineligible - Closed'`, sanitizeTenant(tenant)), caseID)
	if err != nil || tag.RowsAffected() == 0 {
		return false
	}
	s.logActivity(r.Context(), tenant, caseID, "CASE_REOPENED",
		"Found eligible after the Ineligible Dispute letter had gone: the case is open again and goes on to the acceptance letter")
	s.caseAlertAll(r, tenant, caseID, "CASE_REOPENED",
		"Case "+caseID+": found eligible after the ineligible letter -- the case is open again; next: the acceptance letter", "#/cases/"+caseID)
	return true
}
