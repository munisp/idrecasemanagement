package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// The Dispute Summary at the review (client feedback 2026-12-19 #2 and #5; tenant setting summary_at_review, which
// works with coder_when_needed). Two people write it, each at their own step:
//   - part "info", early: the Admin records the case information carried from the filing, the review needed and
//     whether the AOR may be missing. The Coder is asked to check it only when needed.
//   - part "summary", SOP step 12: the Coder (the Nurse Reviewer on a medical-only dispute) writes the summary.
// Both are kept in details.dispute_summary. "by"/"at" stay the information's, since the Attorney's ruling on a
// missing AOR is compared with "at"; the summary has its own summary_by/summary_at.

var summaryInfoWriters = []string{"CASE_MANAGER", "FEDERAL_ADMIN", "PLATFORM_ADMIN"}

// summaryTextWriters: who writes the summary itself, by the review the dispute needs.
func summaryTextWriters(reviewType string) ([]string, string) {
	if reviewType == "medical" {
		return []string{"NURSE_PHYSICIAN", "DOCTOR", "NURSE", "FEDERAL_ADMIN", "PLATFORM_ADMIN"}, "the Nurse Reviewer"
	}
	return []string{"CODER", "FEDERAL_ADMIN", "PLATFORM_ADMIN"}, "the Coder"
}

func (s *server) setDisputeSummaryAtReview(w http.ResponseWriter, r *http.Request, p principal, tenant, caseID string) {
	fail := func(code int, msg string) { writeJSON(w, code, map[string]string{"error": msg}) }
	var in struct {
		Part               string          `json:"part"` // info | summary
		PlanType           string          `json:"plan_type"`
		VerifiedFromLetter bool            `json:"plan_type_verified_from_letterhead"`
		Summary            string          `json:"summary"`
		PacketVerified     map[string]bool `json:"packet_verified"`
		CaseInfo           map[string]any  `json:"case_info"`
		ReviewType         string          `json:"review_type"`
		AORDoubt           bool            `json:"aor_doubt"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&in); err != nil {
		fail(http.StatusBadRequest, "invalid JSON")
		return
	}
	stored := s.storedSummaryKeys(r, tenant, caseID, "plan_type", "plan_type_verified_from_letterhead", "summary", "summary_by", "summary_at",
		"packet_verified", "case_info", "review_type", "coding_review_required", "aor_doubt", "aor_missing", "needs_coder", "coder_verified",
		"by", "at", "full_review_estimate_cents", "estimate_basis", "estimate_by", "estimate_at")
	for k, v := range s.storedEstimate(r, tenant, caseID) {
		stored[k] = v
	}
	now := time.Now().UTC().Format(time.RFC3339)
	var msg string
	switch in.Part {
	case "info":
		if !hasAnyRole(p, summaryInfoWriters...) {
			fail(http.StatusForbidden, "forbidden: the case information is recorded by the Admin")
			return
		}
		if !s.stepGuard(w, r, tenant, caseID, "summary_info") {
			return
		}
		if strings.TrimSpace(in.PlanType) == "" {
			fail(http.StatusBadRequest, "enter the health plan type")
			return
		}
		if !summaryReviewTypes[in.ReviewType] {
			fail(http.StatusBadRequest, "say which review the dispute needs: coding, medical or both")
			return
		}
		info, bad := cleanCaseInfo(in.CaseInfo)
		if bad != "" {
			fail(http.StatusBadRequest, bad)
			return
		}
		stored["plan_type"], stored["plan_type_verified_from_letterhead"] = strings.TrimSpace(in.PlanType), in.VerifiedFromLetter
		stored["review_type"], stored["coding_review_required"] = in.ReviewType, in.ReviewType != "medical"
		stored["aor_doubt"], stored["needs_coder"] = in.AORDoubt, summaryNeedsCoder(in.ReviewType, in.AORDoubt)
		stored["by"], stored["at"] = displayName(p), now
		if len(in.PacketVerified) > 0 && len(in.PacketVerified) <= 40 {
			stored["packet_verified"] = in.PacketVerified
		}
		if len(info) > 0 {
			stored["case_info"] = info
		}
		msg = "Case information and the review needed (" + in.ReviewType + ") recorded by " + displayName(p)
	case "summary":
		reviewType, _ := stored["review_type"].(string)
		writers, who := summaryTextWriters(reviewType)
		if !hasAnyRole(p, writers...) {
			fail(http.StatusForbidden, "forbidden: the Dispute Summary is completed by "+who)
			return
		}
		if !s.stepGuard(w, r, tenant, caseID, "summary") {
			return
		}
		if reviewType == "" {
			fail(http.StatusConflict, "the Admin has not recorded the case information and the review needed yet")
			return
		}
		if strings.TrimSpace(in.Summary) == "" {
			fail(http.StatusBadRequest, "write the summary of the dispute")
			return
		}
		if len(in.Summary) > 20000 {
			fail(http.StatusBadRequest, "summary is too long (20,000 characters at most)")
			return
		}
		stored["summary"], stored["summary_by"], stored["summary_at"] = strings.TrimSpace(in.Summary), displayName(p), now
		msg = "Dispute Summary completed by " + displayName(p)
	default:
		fail(http.StatusBadRequest, "part must be info or summary")
		return
	}
	if err := s.setDetailsPath(r, tenant, caseID, "dispute_summary", "", stored); err != nil {
		fail(http.StatusNotFound, "case not found")
		return
	}
	if needs, _ := stored["needs_coder"].(bool); needs && in.Part == "info" {
		msg += " — the Coder is asked to verify it"
		s.caseAlert(r, tenant, caseID, "DISPUTE_SUMMARY_CODER",
			fmt.Sprintf("Case %s: the case information needs the Coder's check (%s)", s.caseNumberOf(r.Context(), tenant, caseID),
				summaryCoderWhy(in.ReviewType, in.AORDoubt)), "", "CODER")
	}
	s.logActivity(r.Context(), tenant, caseID, "DISPUTE_SUMMARY", msg)
	s.logAudit(r.Context(), tenant, caseID, "DISPUTE_SUMMARY_UPDATED", map[string]any{"by": p.Subject, "part": in.Part, "summary": stored})
	writeJSON(w, http.StatusOK, map[string]any{"dispute_summary": stored})
}
