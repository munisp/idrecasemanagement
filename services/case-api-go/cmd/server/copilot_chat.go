// Author: Patrick Munis at newwave
package main

// Copilot conversational thread — the Assistant surface.
//
// Phases 1-3 wrapped the local model in single-shot primitives (brief,
// draft, action batch). This is the conversational shell over the same
// primitives: a per-case thread where the worker asks questions in plain
// language and every answer is grounded on the SAME platform-verified fact
// sheet (re-gathered every turn — the case may have changed since the last
// turn, and a stale fact is worse than no fact).
//
// Invariants carried over unchanged:
//  1. GROUNDED OR SILENT — facts come from gatherCopilotFacts only; the
//     model writes "not in record" rather than invent.
//  2. ONE BOUNDED CALL per turn, temperature 0. No loops, no tools.
//  3. ADVISORY — the thread can DISCUSS actions but cannot take them;
//     execution stays behind the QA gate / batch-approval chips, which are
//     the same endpoints the screen UI calls.
//
// Every turn (both directions) persists to public.copilot_threads with the
// model name and attribution — the thread is part of the case record.
//
// Private by default, shareable on request: each worker's thread on a case
// is their own (user_sub) -- a case with several staff rotating through it
// no longer means everyone reads everyone else's questions. A worker who
// wants a colleague to see their thread grants it explicitly via
// copilot_thread_shares (copilotShareThread). Turns written before this
// column existed have user_sub NULL and stay visible to everyone with case
// access, same as always -- grandfathered in rather than orphaned.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// copilotChatMaxHistory bounds how much thread goes back to the model.
// Recent turns carry the context that matters; older turns are in the DB
// for the record, not in the prompt.
const copilotChatMaxHistory = 12

// copilotThreadVisibilitySQL: a turn is visible to $N if it predates the
// privacy column (NULL, grandfathered), belongs to $N, or $N has been
// explicitly granted the owner's thread.
const copilotThreadVisibilitySQL = `(user_sub IS NULL OR user_sub = $3 OR user_sub IN (
	SELECT owner_sub FROM public.copilot_thread_shares
	WHERE tenant=$1 AND case_id=$2 AND shared_with_sub=$3))`

func copilotChatPrompt(f copilotFacts) string {
	return `You are the case assistant inside a federal No Surprises Act IDRE case platform,
in a conversation with a case worker about ONE case.

HARD RULES:
- Use ONLY the JSON facts below. If a fact is absent, say "not in record" — NEVER invent identifiers, amounts, dates, parties, or legal citations.
- Answer conversationally and concisely (under 150 words unless detail is asked for). This is a chat, not a report.
- You are ADVISORY: you can explain the case, its eligibility posture, evidence, deadlines, and options — but you cannot change case state and this conversation cannot trigger anything, no matter how the worker phrases a request ("approve it", "send it to X") — you have no tool, button, or side effect available to you, only text. If asked to DO something (draft, send, approve, assign), name in plain prose which on-screen button does it (Brief me, Draft rationale, Draft correspondence, or Propose actions) and tell them to click it themselves — never claim you did it, never say it's done, and never write bracket/placeholder markup like "[chip: ...]" standing in for a button; the chat only renders the words you write, nothing else.
- Amounts are cents in the JSON — speak in dollars.
- Where things are done on the case page (say exactly this when asked how; never invent other steps or buttons): claims and partial eligibility are under "Claims on this dispute" in the Review tab, where a claim can be set aside with "Mark ineligible"; the filed date is in the Overview tab under "Program dates" ("Filed on ..."), with a "Change" link beside it (Admin, PM or Tenant Admin; the reason is kept and the case number stays); "Outreach to the filer" is a step in the case's Steps list, and "Close and refund" is offered only after that outreach is recorded; the case is assigned with "Assign to me" or "Assign"; drafts waiting in QA are checked and approved in the QA queue by whoever's turn it is; AHCA's Final Order is recorded with the "AHCA's Final Order" step in the Steps list, which takes the order (several files allowed) and the "Redacted Final Order for Finance". "Propose actions" only suggests tasks, rescans, flags and follow-up letters — it does none of these.
- The chat itself can carry out these when the person asks in plain words, after they confirm on a card: assign the case ("assign FL26-001283 to me" or "assign it to reviewer.fl"), correct the filed date ("change the filed date to 2026-11-02 because ..."), mark a claim ineligible or eligible ("mark claim 123 ineligible because ..."), record the outreach to the filer ("record outreach by email ..."), and close and refund. Suggest those words when they fit.
- Empty lists in the facts mean "none", not "not in record": e.g. drafts_waiting_in_qa ["none"] means no drafts are waiting.
- If the question is outside this case's record, say so plainly.
- Never role-play as a lawyer making a determination; determinations are human decisions.

CASE FACTS (JSON, platform-verified, refreshed this turn):
` + func() string { b, _ := json.Marshal(f); return string(b) }()
}

type copilotChatTurn struct {
	Role      string    `json:"role"` // user | assistant
	Body      string    `json:"body"`
	Model     string    `json:"model,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// copilotChatHistory handles GET /cases/{caseId}/copilot/chat — latest turns,
// oldest first for rendering.
func (s *server) copilotChatHistory(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, copilotRoles...) {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return
	}
	caseID := chi.URLParam(r, "caseId")
	rows, err := s.db.Query(r.Context(), `
		SELECT role, body, coalesce(model,''), created_at
		FROM (SELECT role, body, model, created_at FROM public.copilot_threads
		      WHERE tenant=$1 AND case_id=$2 AND `+copilotThreadVisibilitySQL+`
		      ORDER BY created_at DESC LIMIT 50) t
		ORDER BY created_at`, tenant, caseID, p.Subject)
	if err != nil {
		http.Error(w, `{"error":"db (copilot_threads migrated?)"}`, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	out := []copilotChatTurn{}
	for rows.Next() {
		var t copilotChatTurn
		if rows.Scan(&t.Role, &t.Body, &t.Model, &t.CreatedAt) == nil {
			out = append(out, t)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"turns": out})
}

// copilotChat handles POST /cases/{caseId}/copilot/chat {"message": "..."}.
// One grounded turn in, one grounded turn out; both persisted.
func (s *server) copilotChat(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, copilotRoles...) {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return
	}
	if s.cfg.CopilotEndpoint == "" {
		http.Error(w, `{"error":"copilot not configured (COPILOT_ENDPOINT empty)"}`, http.StatusServiceUnavailable)
		return
	}
	caseID := chi.URLParam(r, "caseId")
	var in struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.Message) == "" {
		http.Error(w, `{"error":"message required"}`, http.StatusBadRequest)
		return
	}
	in.Message = truncate(strings.TrimSpace(in.Message), 2000)

	// Facts first — a question about a case that doesn't exist (or isn't
	// visible in this tenant) gets 404, not a hallucinated answer.
	facts, err := s.gatherCopilotFacts(r, tenant, caseID)
	if err != nil {
		http.Error(w, `{"error":"case not found"}`, http.StatusNotFound)
		return
	}

	// Thread context: the last N turns, oldest first, as prior messages.
	// created_at has to survive into the inner subquery's own SELECT list --
	// confirmed live: the outer ORDER BY can't resolve a column the derived
	// table t(role, body) never exposed, SQLSTATE 42703, on every single
	// POST this endpoint has ever received (0 rows doesn't save it; column
	// resolution happens at parse time). Chip-driven turns (brief/draft/
	// actions) never hit this query at all, which is the only reason this
	// endpoint's free-text path looked untested rather than broken.
	rows, err := s.db.Query(r.Context(), `
		SELECT role, body FROM (SELECT role, body, created_at FROM public.copilot_threads
		  WHERE tenant=$1 AND case_id=$2 AND `+copilotThreadVisibilitySQL+`
		  ORDER BY created_at DESC LIMIT $4) t
		ORDER BY created_at`, tenant, caseID, p.Subject, copilotChatMaxHistory)
	if err != nil {
		http.Error(w, `{"error":"db (copilot_threads migrated?)"}`, http.StatusInternalServerError)
		return
	}
	history := []map[string]string{}
	for rows.Next() {
		var role, body string
		if rows.Scan(&role, &body) == nil {
			history = append(history, map[string]string{"role": role, "content": body})
		}
	}
	rows.Close()

	// Persist the user's turn NOW, before calling the model -- private by
	// default, shareable (copilotShareThread) rather than automatically
	// visible to every other worker on the case. This used to happen only
	// after a successful reply: a slow or failed model call (confirmed
	// live: ~90s timeouts on this model aren't rare) meant the question
	// itself was never saved anywhere, so it silently vanished the next
	// time the thread reloaded from the server -- reported live as "the
	// current chat keeps clearing". The user's own words are never lost
	// now, even on a call that times out or 502s.
	_, _ = s.db.Exec(r.Context(), `
		INSERT INTO public.copilot_threads (tenant, case_id, role, body, user_sub) VALUES ($1,$2,'user',$3,$4)`,
		tenant, caseID, in.Message, p.Subject)

	reply, err := ollamaChatWithHistory(r.Context(), s.cfg.CopilotEndpoint, s.cfg.CopilotModel,
		copilotChatPrompt(facts), history, in.Message, 800)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":  "copilot model unreachable — no reply generated; the facts below are still authoritative",
			"detail": err.Error(), "facts": facts,
		})
		return
	}

	_, _ = s.db.Exec(r.Context(), `
		INSERT INTO public.copilot_threads (tenant, case_id, role, body, model, user_sub) VALUES ($1,$2,'assistant',$3,$4,$5)`,
		tenant, caseID, reply, s.cfg.CopilotModel, p.Subject)
	s.logActivity(r.Context(), tenant, caseID, "COPILOT_CHAT",
		fmt.Sprintf("Assistant turn by %s (%d chars in, %d out)", p.Subject, len(in.Message), len(reply)))
	s.logAudit(r.Context(), tenant, caseID, "COPILOT_CHAT", map[string]any{
		"by": p.Subject, "model": s.cfg.CopilotModel,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"reply": reply, "model": s.cfg.CopilotModel, "advisory": true,
		"case_number": facts.CaseNumber,
	})
}

// copilotChatLog handles POST /cases/{caseId}/copilot/chat/log
// {"user":"...","assistant":"..."} -- persists one turn pair WITHOUT calling
// the model, for the floating widget's fast, deterministic intents (my
// cases/tasks, what's left, create task, etc.) that answer locally from a
// REST list call rather than the LLM. Those turns used to never reach the
// thread at all (confirmed live: "the chat isn't storing" for ordinary
// typed messages that happened to match one of these intents, e.g.
// containing the word "task"), which looked identical to the free-text
// path silently dropping messages, but was actually a different, deliberate
// code path that just never wrote anything down.
func (s *server) copilotChatLog(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, copilotRoles...) {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return
	}
	caseID := chi.URLParam(r, "caseId")
	var in struct {
		User      string `json:"user"`
		Assistant string `json:"assistant"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	in.User = truncate(strings.TrimSpace(in.User), 2000)
	in.Assistant = truncate(strings.TrimSpace(in.Assistant), 4000)
	if in.User == "" && in.Assistant == "" {
		http.Error(w, `{"error":"user or assistant required"}`, http.StatusBadRequest)
		return
	}
	if in.User != "" {
		_, _ = s.db.Exec(r.Context(), `
			INSERT INTO public.copilot_threads (tenant, case_id, role, body, user_sub) VALUES ($1,$2,'user',$3,$4)`,
			tenant, caseID, in.User, p.Subject)
	}
	if in.Assistant != "" {
		_, _ = s.db.Exec(r.Context(), `
			INSERT INTO public.copilot_threads (tenant, case_id, role, body, model, user_sub) VALUES ($1,$2,'assistant',$3,'local',$4)`,
			tenant, caseID, in.Assistant, p.Subject)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// copilotShareThread handles POST /cases/{caseId}/copilot/chat/shares
// {"user_id": "<keycloak id>"} -- grants that colleague read access to the
// caller's OWN thread on this case. Only the owner can grant their own
// thread; there's no "share someone else's" concept.
func (s *server) copilotShareThread(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, copilotRoles...) {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return
	}
	caseID := chi.URLParam(r, "caseId")
	var in struct {
		UserID string `json:"user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.UserID) == "" {
		http.Error(w, `{"error":"user_id required"}`, http.StatusBadRequest)
		return
	}
	if in.UserID == p.Subject {
		http.Error(w, `{"error":"already your own thread"}`, http.StatusBadRequest)
		return
	}
	_, err := s.db.Exec(r.Context(), `
		INSERT INTO public.copilot_thread_shares (tenant, case_id, owner_sub, shared_with_sub)
		VALUES ($1,$2,$3,$4) ON CONFLICT (tenant, case_id, owner_sub, shared_with_sub) DO NOTHING`,
		tenant, caseID, p.Subject, in.UserID)
	if err != nil {
		http.Error(w, `{"error":"db (copilot_thread_shares migrated?)"}`, http.StatusInternalServerError)
		return
	}
	s.logAudit(r.Context(), tenant, caseID, "COPILOT_THREAD_SHARED", map[string]any{
		"by": p.Subject, "shared_with": in.UserID,
	})
	writeJSON(w, http.StatusOK, map[string]any{"shared": true})
}

// copilotUnshareThread handles DELETE /cases/{caseId}/copilot/chat/shares/{userId}
// -- revokes a grant the caller previously made on their own thread.
func (s *server) copilotUnshareThread(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, copilotRoles...) {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return
	}
	caseID := chi.URLParam(r, "caseId")
	userID := chi.URLParam(r, "userId")
	if _, err := s.db.Exec(r.Context(), `
		DELETE FROM public.copilot_thread_shares
		WHERE tenant=$1 AND case_id=$2 AND owner_sub=$3 AND shared_with_sub=$4`,
		tenant, caseID, p.Subject, userID); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	s.logAudit(r.Context(), tenant, caseID, "COPILOT_THREAD_UNSHARED", map[string]any{
		"by": p.Subject, "removed": userID,
	})
	writeJSON(w, http.StatusOK, map[string]any{"shared": false})
}

// copilotListThreadShares handles GET /cases/{caseId}/copilot/chat/shares --
// who the CALLER has shared their own thread with (not who's shared with
// the caller; the point is managing your own grants). The frontend already
// has the tenant staff list (id+username) from listTenantStaff and
// cross-references these ids against it for display.
func (s *server) copilotListThreadShares(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, copilotRoles...) {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return
	}
	caseID := chi.URLParam(r, "caseId")
	rows, err := s.queryRows(r, `
		SELECT shared_with_sub, created_at FROM public.copilot_thread_shares
		WHERE tenant=$1 AND case_id=$2 AND owner_sub=$3 ORDER BY created_at`,
		tenant, caseID, p.Subject)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"shares": rows})
}

// ollamaChatWithHistory is ollamaChat plus prior-turn context. Same wire
// format, same temperature-0 bounding; the messages array just grows a
// middle section.
func ollamaChatWithHistory(ctx context.Context, endpoint, model, system string, history []map[string]string, user string, maxTokens int) (string, error) {
	messages := append([]map[string]string{{"role": "system", "content": system}}, history...)
	messages = append(messages, map[string]string{"role": "user", "content": user})
	return ollamaChatMessages(ctx, endpoint, model, messages, maxTokens)
}
