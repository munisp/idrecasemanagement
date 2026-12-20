// Author: Patrick Munis at newwave
// sopfields.go — the case fields the SOP assigns to one role each.
//
//   - Review notes: five fields, each written by the role that owns it
//     (Admin/PM: Internal Case Review; Coder: Coder Review;
//     Nurse/Physician: Clinical Review; Attorney: Legal Review; and the
//     external Comments/Notes that go to the agency).
//   - Dispute Summary: the Coder's -- plan type verified from the plan's
//     letterhead, the summary, and the full review cost estimate.
//   - AOR confirmation: the Attorney's ruling on an AOR the Admin flagged.
//   - Eligibility checklist: a printable record of the latest review.
//
// Everything is kept in the case's details JSON, so it travels with the case
// and needs no schema of its own.
package main

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// reviewNoteFields: field -> label and the roles that may write it.
var reviewNoteFields = map[string]struct {
	Label string
	Roles []string
}{
	"internal_case_review": {"Internal Case Review notes", []string{"CASE_MANAGER", "PM"}},
	"coder_review":         {"Coder Review notes", []string{"CODER"}},
	"clinical_review":      {"Clinical Review notes", []string{"NURSE_PHYSICIAN", "DOCTOR", "NURSE"}},
	"legal_review":         {"Legal Review notes", []string{"ATTORNEY"}},
	"external":             {"Comments/Notes (External for Florida)", []string{"CASE_MANAGER", "PM"}},
}

// mayWriteReviewNote: the owning roles, plus the admins.
func mayWriteReviewNote(p principal, field string) bool {
	f, ok := reviewNoteFields[field]
	if !ok {
		return false
	}
	return hasAnyRole(p, append(append([]string{}, f.Roles...), "FEDERAL_ADMIN", "PLATFORM_ADMIN")...)
}

// setDetailsPath writes one object under details.<key>.<sub> (or details.<key>
// when sub is ""), creating the parent if the case has none yet.
func (s *server) setDetailsPath(r *http.Request, tenant, caseID, key, sub string, value any) error {
	vj, _ := json.Marshal(value)
	q := `UPDATE tenant_%s.cases SET details = jsonb_set(details, ARRAY[$2::text], $3::jsonb, true), updated_at=now() WHERE id::text=$1`
	args := []any{caseID, key, string(vj)}
	if sub != "" {
		q = `UPDATE tenant_%s.cases SET details = jsonb_set(details, ARRAY[$2::text],
		       coalesce(details->$2::text, '{}'::jsonb) || jsonb_build_object($4::text, $3::jsonb), true), updated_at=now()
		     WHERE id::text=$1`
		args = append(args, sub)
	}
	res, err := s.db.Exec(r.Context(), fmt.Sprintf(q, sanitizeTenant(tenant)), args...)
	if err == nil && res.RowsAffected() == 0 {
		return fmt.Errorf("not found")
	}
	return err
}

// setReviewNote: PUT /cases/{caseId}/review-notes {field, text}
func (s *server) setReviewNote(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	var in struct {
		Field string `json:"field"`
		Text  string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	f, ok := reviewNoteFields[in.Field]
	if !ok {
		http.Error(w, `{"error":"unknown notes field"}`, http.StatusBadRequest)
		return
	}
	if !mayWriteReviewNote(p, in.Field) {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("forbidden: %s are written by %s", f.Label, strings.Join(f.Roles, " / "))})
		return
	}
	in.Text = strings.TrimSpace(in.Text)
	if len(in.Text) > 20000 {
		http.Error(w, `{"error":"notes are too long (20,000 characters at most)"}`, http.StatusBadRequest)
		return
	}
	note := map[string]string{"text": in.Text, "by": displayName(p), "at": time.Now().UTC().Format(time.RFC3339)}
	if err := s.setDetailsPath(r, tenant, caseID, "review_notes", in.Field, note); err != nil {
		http.Error(w, `{"error":"case not found"}`, http.StatusNotFound)
		return
	}
	s.logActivity(r.Context(), tenant, caseID, "REVIEW_NOTES", f.Label+" updated by "+displayName(p))
	s.logAudit(r.Context(), tenant, caseID, "REVIEW_NOTES_UPDATED", map[string]any{"by": p.Subject, "field": in.Field})
	writeJSON(w, http.StatusOK, map[string]any{"field": in.Field, "note": note})
}

// setDisputeSummary: PUT /cases/{caseId}/dispute-summary — the Coder's tab.
func (s *server) setDisputeSummary(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	// Client feedback 2026-12-19 #2: with coder_when_needed the Admin writes it and the Coder joins only when needed.
	adminWrites := s.featureEnabled(r, tenant, "coder_when_needed")
	writers := []string{"CODER", "FEDERAL_ADMIN", "PLATFORM_ADMIN"}
	who := "the Coder"
	if adminWrites {
		writers, who = []string{"CASE_MANAGER", "FEDERAL_ADMIN", "PLATFORM_ADMIN"}, "the Admin"
	}
	if adminWrites && s.featureEnabled(r, tenant, "summary_at_review") {
		s.setDisputeSummaryAtReview(w, r, p, tenant, caseID)
		return
	}
	if !hasAnyRole(p, writers...) {
		http.Error(w, fmt.Sprintf(`{"error":"forbidden: the Dispute Summary is completed by %s"}`, who), http.StatusForbidden)
		return
	}
	if !s.stepGuard(w, r, tenant, caseID, "summary") {
		return
	}
	var in struct {
		PlanType             string `json:"plan_type"`
		VerifiedFromLetter   bool   `json:"plan_type_verified_from_letterhead"`
		Summary              string `json:"summary"`
		CodingReviewRequired *bool  `json:"coding_review_required"`
		// Which filing-packet facts the Coder checked against the packet itself (change log 2026-11-25 #10).
		PacketVerified map[string]bool `json:"packet_verified"`
		// Client feedback 2026-12-19 #2/#5: the case details, carried from the filing and checked here, and what
		// review the dispute needs.
		CaseInfo   map[string]any `json:"case_info"`   // health_plan, disputed_issue, amount_cents, claims, network
		ReviewType string         `json:"review_type"` // coding | medical | both
		AORMissing *bool          `json:"aor_missing"` // the Coder found the AOR missing: the Attorney rules on it
		AORDoubt   bool           `json:"aor_doubt"`   // the Admin thinks the AOR may be missing: the Coder checks
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	if len(in.Summary) > 20000 {
		http.Error(w, `{"error":"summary is too long (20,000 characters at most)"}`, http.StatusBadRequest)
		return
	}
	// An empty summary was accepted and recorded, and the workflow then
	// counted the Dispute Summary step as done. It is done when it says
	// something: the plan type and the summary itself.
	if strings.TrimSpace(in.PlanType) == "" || strings.TrimSpace(in.Summary) == "" {
		http.Error(w, `{"error":"the Dispute Summary needs the health plan type and the summary text"}`, http.StatusBadRequest)
		return
	}
	if in.ReviewType != "" && !summaryReviewTypes[in.ReviewType] {
		http.Error(w, `{"error":"review_type must be coding, medical or both"}`, http.StatusBadRequest)
		return
	}
	if adminWrites && in.ReviewType == "" {
		http.Error(w, `{"error":"say which review the dispute needs: coding, medical or both"}`, http.StatusBadRequest)
		return
	}
	info, bad := cleanCaseInfo(in.CaseInfo)
	if bad != "" {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, bad), http.StatusBadRequest)
		return
	}
	sum := map[string]any{
		"plan_type": strings.TrimSpace(in.PlanType), "plan_type_verified_from_letterhead": in.VerifiedFromLetter,
		"summary": strings.TrimSpace(in.Summary),
		"by":      displayName(p), "at": time.Now().UTC().Format(time.RFC3339),
	}
	// The cost estimate is the Admin's (change log #14, PUT /cost-estimate): the Coder's save keeps what is recorded.
	for k, v := range s.storedEstimate(r, tenant, caseID) {
		sum[k] = v
	}
	if in.CodingReviewRequired != nil {
		sum["coding_review_required"] = *in.CodingReviewRequired
	}
	if len(in.PacketVerified) > 0 && len(in.PacketVerified) <= 40 {
		sum["packet_verified"] = in.PacketVerified
	}
	if len(info) > 0 {
		sum["case_info"] = info
	}
	if in.ReviewType != "" {
		sum["review_type"] = in.ReviewType
		sum["coding_review_required"] = in.ReviewType != "medical"
	}
	// The Coder's own finding (default path): a missing AOR goes to the Attorney.
	if in.AORMissing != nil && !adminWrites {
		sum["aor_missing"] = *in.AORMissing
	}
	if adminWrites {
		sum["aor_doubt"] = in.AORDoubt
		sum["needs_coder"] = summaryNeedsCoder(in.ReviewType, in.AORDoubt)
		// A re-save keeps the Coder's verification and finding.
		for k, v := range s.storedSummaryKeys(r, tenant, caseID, "coder_verified", "aor_missing") {
			sum[k] = v
		}
	}
	if err := s.setDetailsPath(r, tenant, caseID, "dispute_summary", "", sum); err != nil {
		http.Error(w, `{"error":"case not found"}`, http.StatusNotFound)
		return
	}
	msg := "Dispute Summary completed by " + displayName(p)
	if nc, _ := sum["needs_coder"].(bool); nc {
		msg += " — the Coder is asked to verify it"
		s.caseAlert(r, tenant, caseID, "DISPUTE_SUMMARY_CODER",
			fmt.Sprintf("Case %s: the Dispute Summary needs the Coder (%s)", s.caseNumberOf(r.Context(), tenant, caseID),
				summaryCoderWhy(in.ReviewType, in.AORDoubt)), "", "CODER")
	}
	if am, _ := sum["aor_missing"].(bool); am && !adminWrites {
		s.caseAlert(r, tenant, caseID, "AOR_REVIEW",
			fmt.Sprintf("Case %s: the Coder found the AOR missing — please rule on it", s.caseNumberOf(r.Context(), tenant, caseID)), "", "ATTORNEY")
	}
	s.logActivity(r.Context(), tenant, caseID, "DISPUTE_SUMMARY", msg)
	s.logAudit(r.Context(), tenant, caseID, "DISPUTE_SUMMARY_UPDATED", map[string]any{"by": p.Subject, "summary": sum})
	writeJSON(w, http.StatusOK, map[string]any{"dispute_summary": sum})
}

// summaryReviewTypes: what review a dispute needs, as the Dispute Summary records it.
var summaryReviewTypes = map[string]bool{"coding": true, "medical": true, "both": true}

// summaryNeedsCoder (client feedback 2026-12-19 #2): the Coder is involved when the AOR may be missing or a coding
// review is needed.
func summaryNeedsCoder(reviewType string, aorDoubt bool) bool {
	return aorDoubt || reviewType == "coding" || reviewType == "both"
}

func summaryCoderWhy(reviewType string, aorDoubt bool) string {
	var why []string
	if aorDoubt {
		why = append(why, "the AOR may be missing")
	}
	if reviewType == "coding" || reviewType == "both" {
		why = append(why, "a coding review is needed")
	}
	return strings.Join(why, "; ")
}

// summaryNetworks: the provider's network status with the plan.
var summaryNetworks = map[string]bool{"in_network": true, "out_of_network": true, "unknown": true}

// cleanCaseInfo keeps the known case-detail fields, each checked (client feedback 2026-12-19 #2: health plan,
// disputed issue, amount in controversy, number of claims, network status), and which of them were verified.
func cleanCaseInfo(in map[string]any) (map[string]any, string) {
	out := map[string]any{}
	if len(in) == 0 {
		return out, ""
	}
	for _, k := range []string{"health_plan", "disputed_issue"} {
		if v, ok := in[k].(string); ok && strings.TrimSpace(v) != "" {
			if len(v) > 2000 {
				return nil, k + " is too long"
			}
			out[k] = strings.TrimSpace(v)
		}
	}
	if v, ok := in["amount_cents"].(float64); ok {
		if v < 0 || v > float64(maxDisputedAmountCents) {
			return nil, "amount_cents is out of range"
		}
		out["amount_cents"] = int64(v)
	}
	if v, ok := in["claims"].(float64); ok {
		if v < 0 || v > 10000 {
			return nil, "claims is out of range"
		}
		out["claims"] = int(v)
	}
	if v, ok := in["network"].(string); ok && v != "" {
		if !summaryNetworks[v] {
			return nil, "network must be in_network, out_of_network or unknown"
		}
		out["network"] = v
	}
	if ver, ok := in["verified"].(map[string]any); ok {
		kept := map[string]bool{}
		for _, k := range []string{"health_plan", "disputed_issue", "amount_cents", "claims", "network", "summary"} {
			if b, _ := ver[k].(bool); b {
				kept[k] = true
			}
		}
		out["verified"] = kept
	}
	return out, ""
}

// storedSummaryKeys: these keys of the case's current Dispute Summary, as stored.
func (s *server) storedSummaryKeys(r *http.Request, tenant, caseID string, keys ...string) map[string]any {
	var raw []byte
	out := map[string]any{}
	if s.db.QueryRow(r.Context(), fmt.Sprintf(`SELECT coalesce(details->'dispute_summary','{}'::jsonb) FROM tenant_%s.cases WHERE id::text=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&raw) != nil {
		return out
	}
	var ds map[string]any
	if json.Unmarshal(raw, &ds) != nil {
		return out
	}
	for _, k := range keys {
		if v, ok := ds[k]; ok {
			out[k] = v
		}
	}
	return out
}

// verifyDisputeSummary: PUT /cases/{caseId}/dispute-summary/verify — the Coder checks the Admin's Dispute Summary
// (coder_when_needed, client feedback 2026-12-19 #2): which case details are right, the review needed, and whether
// the AOR is missing (a missing AOR goes to the Attorney).
func (s *server) verifyDisputeSummary(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, "CODER", "FEDERAL_ADMIN", "PLATFORM_ADMIN") {
		http.Error(w, `{"error":"forbidden: the Coder verifies the Dispute Summary"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	if !s.stepGuard(w, r, tenant, caseID, "summary_verify") {
		return
	}
	var in struct {
		Verified   map[string]bool `json:"verified"`
		ReviewType string          `json:"review_type"`
		AORMissing bool            `json:"aor_missing"`
		Note       string          `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	if in.ReviewType != "" && !summaryReviewTypes[in.ReviewType] {
		http.Error(w, `{"error":"review_type must be coding, medical or both"}`, http.StatusBadRequest)
		return
	}
	if len(in.Note) > 4000 {
		http.Error(w, `{"error":"the note is limited to 4000 characters"}`, http.StatusBadRequest)
		return
	}
	cur := s.storedSummaryKeys(r, tenant, caseID, "summary", "review_type")
	if cur["summary"] == nil && cur["review_type"] == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the Admin has not written the Dispute Summary yet"})
		return
	}
	ver := map[string]any{"by": displayName(p), "at": time.Now().UTC().Format(time.RFC3339), "verified": in.Verified,
		"note": strings.TrimSpace(in.Note)}
	_ = s.setDetailsPath(r, tenant, caseID, "dispute_summary", "coder_verified", ver)
	_ = s.setDetailsPath(r, tenant, caseID, "dispute_summary", "aor_missing", in.AORMissing)
	if in.ReviewType != "" {
		_ = s.setDetailsPath(r, tenant, caseID, "dispute_summary", "review_type", in.ReviewType)
		_ = s.setDetailsPath(r, tenant, caseID, "dispute_summary", "coding_review_required", in.ReviewType != "medical")
	}
	msg := "Dispute Summary verified by the Coder (" + displayName(p) + ")"
	if in.AORMissing {
		msg += " — the AOR is missing: the Attorney rules on it"
		s.caseAlert(r, tenant, caseID, "AOR_REVIEW",
			fmt.Sprintf("Case %s: the Coder found the AOR missing — please rule on it", s.caseNumberOf(r.Context(), tenant, caseID)), "", "ATTORNEY")
	}
	s.logActivity(r.Context(), tenant, caseID, "DISPUTE_SUMMARY_VERIFIED", msg)
	s.logAudit(r.Context(), tenant, caseID, "DISPUTE_SUMMARY_VERIFIED", map[string]any{"by": p.Subject, "verification": ver,
		"aor_missing": in.AORMissing, "review_type": in.ReviewType})
	writeJSON(w, http.StatusOK, map[string]any{"coder_verified": ver, "aor_missing": in.AORMissing})
}

// confirmAOR: POST /cases/{caseId}/aor-confirmation {valid, reason} — the
// Attorney's ruling on an AOR the Admin recorded as invalid.
func (s *server) confirmAOR(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, "ATTORNEY", "FEDERAL_ADMIN", "PLATFORM_ADMIN") {
		http.Error(w, `{"error":"forbidden: AOR validity is confirmed by the Attorney"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	if !s.stepGuard(w, r, tenant, caseID, "aor_confirm") {
		return
	}
	var in struct {
		Valid  *bool  `json:"valid"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Valid == nil || strings.TrimSpace(in.Reason) == "" {
		http.Error(w, `{"error":"valid (true/false) and a reason are required"}`, http.StatusBadRequest)
		return
	}
	conf := map[string]any{"valid": *in.Valid, "reason": strings.TrimSpace(in.Reason),
		"by": displayName(p), "at": time.Now().UTC().Format(time.RFC3339)}
	if err := s.setDetailsPath(r, tenant, caseID, "aor_confirmation", "", conf); err != nil {
		http.Error(w, `{"error":"case not found"}`, http.StatusNotFound)
		return
	}
	verdict, next := "INVALID", "ask the filer for a revised AOR; the case stays on hold until it arrives"
	if *in.Valid {
		verdict, next = "VALID", "record the AOR as valid and run the eligibility review again"
		_ = s.setDetailsPath(r, tenant, caseID, "aor_valid", "", true)
	}
	s.logActivity(r.Context(), tenant, caseID, "AOR_CONFIRMATION",
		fmt.Sprintf("Attorney %s confirmed the AOR is %s — %s", displayName(p), verdict, conf["reason"]))
	s.logAudit(r.Context(), tenant, caseID, "AOR_CONFIRMED", map[string]any{"by": p.Subject, "valid": *in.Valid, "reason": conf["reason"]})
	s.notify(r, tenant, "role:CASE_MANAGER", "AOR_CONFIRMED",
		fmt.Sprintf("Case %s: the Attorney confirmed the AOR is %s — %s.", caseID, verdict, next), "#/cases/"+caseID)
	writeJSON(w, http.StatusOK, map[string]any{"aor_confirmation": conf})
}

// eligibilityChecklist: GET /cases/{caseId}/eligibility/checklist — the
// Eligibility Checklist for the latest review, as a page to print or save.
func (s *server) eligibilityChecklist(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, caseStaffRoles...) {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	var caseNumber string
	if err := s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT case_number FROM tenant_%s.cases WHERE id::text=$1`, sanitizeTenant(tenant)), caseID).Scan(&caseNumber); err != nil {
		http.Error(w, `{"error":"case not found"}`, http.StatusNotFound)
		return
	}
	var result, reason, decidedBy string
	var evJ []byte
	var at time.Time
	if err := s.db.QueryRow(r.Context(), `
		SELECT result, coalesce(reason,''), evidence, coalesce(decided_by,''), created_at
		FROM public.eligibility_reviews WHERE tenant=$1 AND case_id=$2 ORDER BY created_at DESC LIMIT 1`,
		tenant, caseID).Scan(&result, &reason, &evJ, &decidedBy, &at); err != nil {
		http.Error(w, `{"error":"no eligibility review has been recorded on this case"}`, http.StatusNotFound)
		return
	}
	ev := map[string]any{}
	_ = json.Unmarshal(evJ, &ev)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="Eligibility Checklist %s.html"`, caseNumber))
	fmt.Fprint(w, eligibilityChecklistHTML(caseNumber, result, reason, decidedBy, at, ev))
}

// eligibilityChecklistHTML renders the checklist. Pure, so it can be tested.
func eligibilityChecklistHTML(caseNumber, result, reason, decidedBy string, at time.Time, ev map[string]any) string {
	e := html.EscapeString
	keys := make([]string, 0, len(ev))
	for k := range ev {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var rows strings.Builder
	for _, k := range keys {
		if k == "claims" { // printed as its own table below
			continue
		}
		v := ev[k]
		if v == nil {
			v = "—"
		}
		fmt.Fprintf(&rows, "<tr><td>%s</td><td>%s</td></tr>", e(strings.ReplaceAll(k, "_", " ")), e(fmt.Sprint(v)))
	}
	shown := result
	claimsHTML := checklistClaimsHTML(ev)
	if reason == "partially_eligible" {
		shown, reason = "PARTIALLY ELIGIBLE", fmt.Sprintf(" — %v of %v claims go on to review", ev["eligible_claims"], len(checklistClaims(ev)))
	} else if reason != "" {
		reason = " — " + strings.ReplaceAll(reason, "_", " ")
	}
	return fmt.Sprintf(`<!doctype html><html><head><meta charset="utf-8"><title>Eligibility Checklist %s</title>
<style>body{font:14px/1.5 Georgia,serif;max-width:720px;margin:32px auto;padding:0 16px;color:#111}
h1{font-size:20px}table{border-collapse:collapse;width:100%%;margin-top:12px}
td{border:1px solid #999;padding:6px 10px;vertical-align:top}td:first-child{width:42%%;text-transform:capitalize}
.r{font-weight:bold}</style></head><body>
<h1>Eligibility Checklist — %s</h1>
<p>Result: <span class="r">%s</span>%s<br>Reviewed by %s on %s</p>
<table>%s</table>%s
<p style="margin-top:24px;font-size:12px">Generated from the eligibility review recorded on the case. The review record itself cannot be edited; a correction is a new review.</p>
</body></html>`, e(caseNumber), e(caseNumber), e(shown), e(reason),
		e(decidedBy), at.UTC().Format("January 2, 2006"), rows.String(), claimsHTML)
}

// checklistClaims reads the review's claim results, whether they come straight from the review ([]claimCheck) or
// back from the database (JSON).
func checklistClaims(ev map[string]any) []claimCheck {
	var out []claimCheck
	if b, err := json.Marshal(ev["claims"]); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

// checklistClaimsHTML: the claims, accepted and not, with each one's reason (partial eligibility, 2026-11-28).
func checklistClaimsHTML(ev map[string]any) string {
	cs := checklistClaims(ev)
	if len(cs) == 0 {
		return ""
	}
	e := html.EscapeString
	var b strings.Builder
	b.WriteString(`<h2 style="font-size:16px;margin-top:22px">Claims</h2><table><tr><td><b>Claim</b></td><td><b>Result</b></td></tr>`)
	for _, c := range cs {
		res := "Accepted for review"
		if !c.Eligible {
			res = "Not eligible — " + c.Wording
			if c.MarkedBy != "" {
				res += " (marked by " + c.MarkedBy + ")"
			}
		}
		var notes []string
		if c.FinalDetermination != "" {
			n := "final determination " + c.FinalDetermination
			if c.DateFromCase {
				n += " (date taken from the case: the claim has none of its own)"
			}
			notes = append(notes, n)
		}
		if c.ServiceDate != "" {
			notes = append(notes, "service "+c.ServiceDate)
		}
		small := ""
		if len(notes) > 0 {
			small = "<br><small>" + e(strings.Join(notes, "; ")) + "</small>"
		}
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%s%s</td></tr>", e(c.Claim), e(res), small)
	}
	b.WriteString("</table>")
	return b.String()
}

// storedEstimate: the cost estimate recorded on the case's Dispute Summary (full_review_estimate_cents and its basis).
func (s *server) storedEstimate(r *http.Request, tenant, caseID string) map[string]any {
	var raw []byte
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`SELECT coalesce(details->'dispute_summary','{}'::jsonb) FROM tenant_%s.cases WHERE id::text=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&raw)
	var ds map[string]any
	_ = json.Unmarshal(raw, &ds)
	out := map[string]any{}
	for _, k := range []string{"full_review_estimate_cents", "estimate_basis", "estimate_by", "estimate_at"} {
		if v, ok := ds[k]; ok {
			out[k] = v
		}
	}
	return out
}

// setCostEstimate: PUT /cases/{caseId}/cost-estimate {full_review_estimate_cents, estimate_basis} -- the Admin
// prepares the full review cost estimate (change log #14: "Administrator: prepare and issue cost estimates"), from the
// Estimated Cost Matrix. Kept with the Dispute Summary, where the letters and the filer's fee read it.
func (s *server) setCostEstimate(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	// The Admin's by default; the Coder's with estimate_by_coder (client feedback 2026-12-19 #3). The step's owner
	// rule (stepGuard below) says which of the two it is on this tenant.
	if !hasAnyRole(p, "CASE_MANAGER", "CODER", "FEDERAL_ADMIN", "PLATFORM_ADMIN") {
		http.Error(w, `{"error":"forbidden: the cost estimate is prepared by the Admin or the Coder"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	if !s.stepGuard(w, r, tenant, caseID, "estimate") {
		return
	}
	var in struct {
		Cents *int64 `json:"full_review_estimate_cents"`
		Basis string `json:"estimate_basis"` // the Estimated Cost Matrix row the figure came from
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	if in.Cents == nil || *in.Cents <= 0 || *in.Cents > maxDisputedAmountCents {
		http.Error(w, `{"error":"enter the full review cost estimate (an amount above $0)"}`, http.StatusBadRequest)
		return
	}
	basis := strings.TrimSpace(in.Basis)
	if len(basis) > 500 {
		http.Error(w, `{"error":"the basis is too long (500 characters at most)"}`, http.StatusBadRequest)
		return
	}
	if _, err := s.db.Exec(r.Context(), fmt.Sprintf(`UPDATE tenant_%s.cases SET details = jsonb_set(coalesce(details,'{}'::jsonb), '{dispute_summary}',
		coalesce(details->'dispute_summary','{}'::jsonb) || jsonb_build_object('full_review_estimate_cents', $2::bigint, 'estimate_basis', $3::text,
		  'estimate_by', $4::text, 'estimate_at', now()::text), true), updated_at=now() WHERE id::text=$1`, sanitizeTenant(tenant)),
		caseID, *in.Cents, basis, displayName(p)); err != nil {
		http.Error(w, `{"error":"case not found"}`, http.StatusNotFound)
		return
	}
	line := fmt.Sprintf("[%s] Full review cost estimate: $%d.%02d", time.Now().UTC().Format("01/02/2006"), *in.Cents/100, *in.Cents%100)
	if basis != "" {
		line += " (" + basis + ")"
	}
	role := "Admin"
	if hasRole(p, "CODER") && !hasRole(p, "CASE_MANAGER") {
		role = "Coder"
	}
	line += " — " + displayName(p) + " (" + role + ")"
	// "...records it in Internal Case Review notes": a dated line, leaving what others wrote in place.
	_, _ = s.db.Exec(r.Context(), fmt.Sprintf(`
		UPDATE tenant_%s.cases SET details = jsonb_set(details, '{review_notes}',
		  coalesce(details->'review_notes','{}'::jsonb) || jsonb_build_object('internal_case_review',
		    coalesce(details->'review_notes'->'internal_case_review','{}'::jsonb) || jsonb_build_object('text',
		      trim(both E'\n' from coalesce(details->'review_notes'->'internal_case_review'->>'text','') || E'\n' || $2::text))), true)
		WHERE id::text=$1 AND position($2::text in coalesce(details->'review_notes'->'internal_case_review'->>'text','')) = 0`,
		sanitizeTenant(tenant)), caseID, line)
	s.logActivity(r.Context(), tenant, caseID, "COST_ESTIMATE", strings.SplitN(line, "] ", 2)[1])
	s.logAudit(r.Context(), tenant, caseID, "COST_ESTIMATE_SET", map[string]any{"by": p.Subject, "cents": *in.Cents, "basis": basis})
	writeJSON(w, http.StatusOK, map[string]any{"full_review_estimate_cents": *in.Cents, "estimate_basis": basis})
}
