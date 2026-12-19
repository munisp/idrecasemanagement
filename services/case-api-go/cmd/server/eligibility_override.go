package main

// eligibility_override.go — client feedback 2026-12-19 #1: "Require Legal and Operations approval when overriding
// an eligibility determination to Eligible."
//
// With the tenant feature override_approval on (off by default: featureDefaultOff), an Admin's override of an
// INELIGIBLE result is a request, not a decision:
//
//   - nothing is recorded on the case yet, so the case is neither found ineligible (no lock, no ineligible letter)
//     nor eligible while the request waits;
//   - the Attorney signs for Legal and the PM (or the Tenant Admin) for Operations. The requester cannot sign, and
//     one person cannot sign both parts;
//   - once both have signed, the review is recorded exactly as an override always was (decideEligibility), with
//     the two approvals kept in its evidence;
//   - a decline records the rules' own result (normally INELIGIBLE), so the case goes on from there.
//
// The rules are evaluated again from the stored inputs when the last signature lands, so a request can never
// record a result the rules would not give today. Schema: scripts/eligibility_override_requests.sql.
//
//	GET  /cases/{caseId}/eligibility/overrides                       the case's requests, newest first
//	POST /cases/{caseId}/eligibility/overrides/{reqId}/approve       {"as":"legal"|"operations"}
//	POST /cases/{caseId}/eligibility/overrides/{reqId}/decline       {"reason":"…"}

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
)

// overrideSigners: who may sign each part of an override request.
var overrideSigners = map[string][]string{
	"legal":      {"ATTORNEY"},
	"operations": {"PM", "TENANT_ADMIN"},
}

// overrideSignerOK: whether this person may sign this part of a request (pure, for tests).
func overrideSignerOK(p principal, as, requesterSub, otherSignerSub string) string {
	roles, ok := overrideSigners[as]
	if !ok {
		return `say "as": "legal" or "operations"`
	}
	if !hasAnyRole(p, roles...) {
		if as == "legal" {
			return "Legal approval is given by the Attorney"
		}
		return "Operations approval is given by the PM"
	}
	if p.Subject == requesterSub {
		return "the person who asked for the override cannot approve it"
	}
	if otherSignerSub != "" && p.Subject == otherSignerSub {
		return "one person cannot give both approvals"
	}
	return ""
}

func (s *server) requestEligibilityOverride(w http.ResponseWriter, r *http.Request, tenant, id string, cfg *ProgramConfig,
	in eligibilityInput, reason, notes string) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	result, reasons, _ := evalEligibilityAll(cfg, in)
	if result != "INELIGIBLE" {
		// Nothing to override: record the review as it stands.
		out, status, msg := s.decideEligibility(r, tenant, id, cfg, in, false, "", displayName(p), p, notes, nil)
		if msg != "" {
			http.Error(w, msg, status)
			return
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	if anyNoOverride(reasons) {
		http.Error(w, `{"error":"this result cannot be overridden: the filing window is not extendable (AHCA no longer grants extensions). If the final determination date is wrong, correct it and recompute."}`, http.StatusUnprocessableEntity)
		return
	}
	if !validOverrideReason(reason) {
		http.Error(w, `{"error":"override requires a written reason (min 10 chars) — the legal record must show why the computed result was set aside"}`, http.StatusUnprocessableEntity)
		return
	}
	var pending int
	_ = s.db.QueryRow(r.Context(), `SELECT count(*) FROM public.eligibility_override_requests
		WHERE tenant=$1 AND case_id=$2 AND decision='PENDING'`, tenant, id).Scan(&pending)
	if pending > 0 {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "an override on this case is already waiting for approval"})
		return
	}
	input, _ := json.Marshal(in)
	var reqID string
	if err := s.db.QueryRow(r.Context(), `INSERT INTO public.eligibility_override_requests
		(tenant, case_id, requested_by_sub, requested_by, reason, notes, input, computed_reason, computed_reasons)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id::text`,
		tenant, id, p.Subject, displayName(p), strings.TrimSpace(reason), notes, input, reasons[0], reasons).Scan(&reqID); err != nil {
		http.Error(w, `{"error":"the override request could not be saved"}`, http.StatusInternalServerError)
		return
	}
	why := strings.ReplaceAll(strings.Join(reasons, ", "), "_", " ")
	msg := fmt.Sprintf("%s asks to override the ineligible result (%s) to Eligible: %s — needs Legal (Attorney) and Operations (PM) approval",
		displayName(p), why, strings.TrimSpace(reason))
	s.notifyRoles(r, tenant, id, "ELIGIBILITY_OVERRIDE_REQUEST", msg, "ATTORNEY", "PM")
	s.logActivity(r.Context(), tenant, id, "ELIGIBILITY_OVERRIDE_REQUESTED", msg)
	s.logAudit(r.Context(), tenant, id, "ELIGIBILITY_OVERRIDE_REQUESTED", map[string]any{
		"by": p.Subject, "request_id": reqID, "computed_reasons": reasons, "override_reason": strings.TrimSpace(reason)})
	writeJSON(w, http.StatusAccepted, map[string]any{"override_request": reqID, "status": "PENDING",
		"computed_result": result, "reasons": reasons, "needs": []string{"legal", "operations"}})
}

func (s *server) listEligibilityOverrides(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	id := chi.URLParam(r, "caseId")
	rows, err := s.queryRows(r, `SELECT id::text AS id, requested_by, reason, computed_reasons, decision,
		  legal_by, legal_at, ops_by, ops_at, declined_by, declined_reason, review_id, created_at, decided_at
		FROM public.eligibility_override_requests WHERE tenant=$1 AND case_id=$2 ORDER BY created_at DESC LIMIT 20`, tenant, id)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"requests": []any{}, "enabled": s.featureEnabled(r, tenant, "override_approval")})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requests": rows, "enabled": s.featureEnabled(r, tenant, "override_approval")})
}

type overrideReq struct {
	requesterSub, requester, reason, notes, legalSub, legalBy, opsSub, opsBy string
	input                                                                    []byte
}

func (s *server) loadOverrideReq(r *http.Request, tenant, caseID, reqID string) (*overrideReq, bool) {
	var o overrideReq
	err := s.db.QueryRow(r.Context(), `SELECT requested_by_sub, requested_by, reason, coalesce(notes,''), coalesce(legal_sub,''),
		  coalesce(legal_by,''), coalesce(ops_sub,''), coalesce(ops_by,''), input
		FROM public.eligibility_override_requests WHERE id::text=$1 AND tenant=$2 AND case_id=$3 AND decision='PENDING'`,
		reqID, tenant, caseID).Scan(&o.requesterSub, &o.requester, &o.reason, &o.notes, &o.legalSub, &o.legalBy, &o.opsSub, &o.opsBy, &o.input)
	return &o, err == nil
}

func (s *server) approveEligibilityOverride(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	tenant := r.Context().Value(ctxTenant{}).(string)
	id, reqID := chi.URLParam(r, "caseId"), chi.URLParam(r, "reqId")
	var body struct {
		As string `json:"as"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body)
	o, ok := s.loadOverrideReq(r, tenant, id, reqID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no override request waiting with that id"})
		return
	}
	other := o.opsSub
	if body.As == "operations" {
		other = o.legalSub
	}
	if msg := overrideSignerOK(p, body.As, o.requesterSub, other); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": msg})
		return
	}
	col := map[string]string{"legal": "legal", "operations": "ops"}[body.As]
	tag, err := s.db.Exec(r.Context(), fmt.Sprintf(`UPDATE public.eligibility_override_requests
		SET %[1]s_sub=$4, %[1]s_by=$5, %[1]s_at=now()
		WHERE id::text=$1 AND tenant=$2 AND case_id=$3 AND decision='PENDING' AND %[1]s_sub IS NULL`, col),
		reqID, tenant, id, p.Subject, displayName(p))
	if err != nil || tag.RowsAffected() == 0 {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "that approval has already been given"})
		return
	}
	label := map[string]string{"legal": "Legal", "operations": "Operations"}[body.As]
	s.logActivity(r.Context(), tenant, id, "ELIGIBILITY_OVERRIDE_APPROVED",
		fmt.Sprintf("%s approval of the override to Eligible given by %s", label, displayName(p)))
	if col == "legal" {
		o.legalSub, o.legalBy = p.Subject, displayName(p)
	} else {
		o.opsSub, o.opsBy = p.Subject, displayName(p)
	}
	if o.legalSub == "" || o.opsSub == "" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "PENDING", "signed": body.As})
		return
	}
	// Both approvals are in: record the override as the Admin asked for it, with the rules run again.
	cfg := s.loadProgram(r, tenant)
	var in eligibilityInput
	if cfg == nil || json.Unmarshal(o.input, &in) != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "the request's inputs could not be read"})
		return
	}
	approvals := map[string]any{"legal": o.legalBy, "operations": o.opsBy, "requested_by": o.requester, "request_id": reqID}
	if o.notes != "" {
		approvals["request_notes"] = o.notes
	}
	out, status, msg := s.decideEligibility(r, tenant, id, cfg, in, true, o.reason, o.requester, p, "", approvals)
	if msg != "" {
		http.Error(w, msg, status)
		return
	}
	_, _ = s.db.Exec(r.Context(), `UPDATE public.eligibility_override_requests SET decision='APPROVED', decided_at=now(), review_id=$4
		WHERE id::text=$1 AND tenant=$2 AND case_id=$3`, reqID, tenant, id, out["review_id"])
	out["status"] = "APPROVED"
	writeJSON(w, http.StatusOK, out)
}

func (s *server) declineEligibilityOverride(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	tenant := r.Context().Value(ctxTenant{}).(string)
	id, reqID := chi.URLParam(r, "caseId"), chi.URLParam(r, "reqId")
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body)
	if !hasAnyRole(p, "ATTORNEY", "PM", "TENANT_ADMIN") {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "an override is declined by the Attorney or the PM"})
		return
	}
	if len(strings.TrimSpace(body.Reason)) < 10 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "say why the override is declined (10 characters or more)"})
		return
	}
	o, ok := s.loadOverrideReq(r, tenant, id, reqID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no override request waiting with that id"})
		return
	}
	if p.Subject == o.requesterSub {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "withdraw your own request by running the review again without the override"})
		return
	}
	cfg := s.loadProgram(r, tenant)
	var in eligibilityInput
	if cfg == nil || json.Unmarshal(o.input, &in) != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "the request's inputs could not be read"})
		return
	}
	tag, err := s.db.Exec(r.Context(), `UPDATE public.eligibility_override_requests
		SET decision='DECLINED', declined_by=$4, declined_reason=$5, decided_at=now()
		WHERE id::text=$1 AND tenant=$2 AND case_id=$3 AND decision='PENDING'`, reqID, tenant, id, displayName(p), strings.TrimSpace(body.Reason))
	if err != nil || tag.RowsAffected() == 0 {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the request was decided already"})
		return
	}
	// The rules' own result stands.
	out, status, msg := s.decideEligibility(r, tenant, id, cfg, in, false, "", o.requester+" (override declined by "+displayName(p)+")", p, "", nil)
	if msg != "" {
		http.Error(w, msg, status)
		return
	}
	_, _ = s.db.Exec(r.Context(), `UPDATE public.eligibility_override_requests SET review_id=$4 WHERE id::text=$1 AND tenant=$2 AND case_id=$3`,
		reqID, tenant, id, out["review_id"])
	s.logActivity(r.Context(), tenant, id, "ELIGIBILITY_OVERRIDE_DECLINED",
		fmt.Sprintf("The override to Eligible was declined by %s: %s", displayName(p), strings.TrimSpace(body.Reason)))
	s.caseAlert(r, tenant, id, "ELIGIBILITY_OVERRIDE_DECLINED",
		fmt.Sprintf("Override declined by %s — the rules' result stands: %s", displayName(p), strings.TrimSpace(body.Reason)), "", "CASE_MANAGER")
	out["status"] = "DECLINED"
	writeJSON(w, http.StatusOK, out)
}
