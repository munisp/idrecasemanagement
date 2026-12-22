package main

// Fraud, waste and abuse: the parts of the program's escalation workflow around fwaAction (sopdeadlines.go).
//
//   1. Any staff member reports a suspicion (or a dispute of $1,000,000 or more raises one): every PM is alerted in
//      the app AND by e-mail, with the reason (the write-up the SOP keeps in the CRM).
//   2. The PM picks the independent reviewer from the tenant's medical staff (Nurse Reviewer / Physician) who are not
//      already on the case and did not report it; the reviewer is alerted in the app and by e-mail.
//   3. The reviewer records whether they concur, with their findings; the PM is told.
//   4. If the reviewer concurs, the PM refers the case: idre e-mails the agency (Letter settings -> agency e-mails)
//      the reason, the reviewer's findings and the PM's summary, with a secure link to the case documents.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// fwaMedicalRole: who counts as "a member of the review team with medical expertise".
const fwaMedicalRole = "NURSE_PHYSICIAN"

// fwaIndependence says whether candidate may be the independent reviewer: not the person who reported it, not the
// case's assignee, and not already working the case as one of its specialists.
func fwaIndependence(candidate, reporterID, assignedTo string, helpers map[string]string) (bool, string) {
	switch {
	case candidate == "":
		return false, "no one named"
	case candidate == reporterID:
		return false, "reported the suspicion"
	case candidate == assignedTo:
		return false, "is assigned to the case"
	}
	for role, who := range helpers {
		if who == candidate {
			return false, "already works the case (" + strings.ToLower(strings.ReplaceAll(role, "_", " ")) + ")"
		}
	}
	return true, ""
}

type fwaCandidate struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	Independent bool   `json:"independent"`
	Why         string `json:"why,omitempty"`
}

// fwaCandidates: the tenant's medical staff, each marked independent of this case or not.
func (s *server) fwaCandidates(ctx context.Context, tenant, caseID string, cur map[string]any) ([]fwaCandidate, error) {
	staff, err := s.staffWithRole(ctx, tenant, fwaMedicalRole)
	if err != nil {
		return nil, err
	}
	var assignedTo string
	_ = s.db.QueryRow(ctx, fmt.Sprintf(`SELECT coalesce(assigned_to,'') FROM tenant_%s.cases WHERE id::text=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&assignedTo)
	helpers := s.caseHelpers(ctx, tenant, caseID)
	reporter, _ := cur["reported_by_id"].(string)
	out := make([]fwaCandidate, 0, len(staff))
	for _, m := range staff {
		ok, why := fwaIndependence(m.ID, reporter, assignedTo, helpers)
		out = append(out, fwaCandidate{ID: m.ID, Username: m.Username, Independent: ok, Why: why})
	}
	return out, nil
}

// fwaReviewers: GET /cases/{caseId}/fwa/reviewers -- the PM's pick list.
func (s *server) fwaReviewers(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	tenant := r.Context().Value(ctxTenant{}).(string)
	if !s.featureGate(w, r, tenant, "fwa_review") {
		return
	}
	if !hasAnyRole(p, "PM", "FEDERAL_ADMIN", "PLATFORM_ADMIN") {
		http.Error(w, `{"error":"forbidden: the PM assigns the independent reviewer"}`, http.StatusForbidden)
		return
	}
	caseID := chi.URLParam(r, "caseId")
	cur, err := s.fwaState(r.Context(), tenant, caseID)
	if err != nil {
		http.Error(w, `{"error":"case not found"}`, http.StatusNotFound)
		return
	}
	list, err := s.fwaCandidates(r.Context(), tenant, caseID, cur)
	if err != nil {
		http.Error(w, `{"error":"could not list the medical staff"}`, http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reviewers": list})
}

func (s *server) fwaState(ctx context.Context, tenant, caseID string) (map[string]any, error) {
	var cur map[string]any
	err := s.db.QueryRow(ctx, fmt.Sprintf(
		`SELECT coalesce(details->'fwa','{}'::jsonb) FROM tenant_%s.cases WHERE id::text=$1`, sanitizeTenant(tenant)), caseID).Scan(&cur)
	return cur, err
}

// fwaMailUsers e-mails each user (Keycloak ids) in the background; a missing address is skipped.
func (s *server) fwaMailUsers(tenant string, ids []string, subject, body string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		seen := map[string]bool{}
		for _, id := range ids {
			if to := s.kcUserEmail(ctx, id); to != "" && !seen[to] {
				seen[to] = true
				_ = s.sendMail(tenant, []string{to}, nil, subject, body)
			}
		}
	}()
}

// fwaMailPMs e-mails every PM of the tenant (step 3 of the SOP: "the staff member will email the PM").
func (s *server) fwaMailPMs(tenant, subject, body string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		pms, err := s.staffWithRole(ctx, tenant, "PM")
		if err != nil {
			return
		}
		ids := make([]string, 0, len(pms))
		for _, m := range pms {
			ids = append(ids, m.ID)
		}
		s.fwaMailUsers(tenant, ids, subject, body)
	}()
}

func (s *server) fwaCaseURL(caseID string) string {
	return strings.TrimRight(s.cfg.PortalBaseURL, "/") + "/app.html#/cases/" + caseID
}

// fwaReportMail: the e-mail the PMs get when a suspicion is raised.
func (s *server) fwaReportMail(tenant, caseID, caseNumber, who, reason string) {
	s.fwaMailPMs(tenant, "Suspected fraud, waste or abuse: case "+caseNumber,
		fmt.Sprintf("%s reported suspected fraud, waste or abuse on case %s.\n\nWhy:\n%s\n\nPlease assign an independent reviewer with medical expertise on the case page:\n%s\n",
			who, caseNumber, reason, s.fwaCaseURL(caseID)))
}

// fwaAgencyEmails: where referrals go (Letter settings -> agency e-mails).
func (s *server) fwaAgencyEmails(ctx context.Context, tenant string) []string {
	var raw string
	_ = s.db.QueryRow(ctx, `SELECT coalesce(settings->'agency'->>'emails','') FROM public.letter_settings WHERE tenant=$1`, tenant).Scan(&raw)
	return splitEmails(raw)
}

// fwaReferralBody: the referral e-mail to the agency. Pure, so it is tested.
func fwaReferralBody(caseNumber string, f map[string]any, pm, link string, until time.Time) string {
	str := func(k string) string { v, _ := f[k].(string); return strings.TrimSpace(v) }
	var b strings.Builder
	fmt.Fprintf(&b, "Referral: suspected fraud, waste or abuse, case %s\n\n", caseNumber)
	fmt.Fprintf(&b, "The program refers this dispute to the Agency for review of suspected fraud, waste or abuse.\n\n")
	fmt.Fprintf(&b, "Reported by %s on %s:\n%s\n\n", orWord(str("reported_by"), "staff"), dayOf(str("reported_at")), str("reason"))
	if str("reviewer") != "" {
		fmt.Fprintf(&b, "Independent review (medical) by %s, who concurs:\n%s\n\n", str("reviewer"), str("reviewer_findings"))
	}
	fmt.Fprintf(&b, "Program Manager's summary (%s):\n%s\n\n", pm, str("summary"))
	if link != "" {
		fmt.Fprintf(&b, "The case documents: %s\nThe link asks for your name and e-mail and sends a one-time code; every copy is watermarked. It works until %s.\n",
			link, until.Format("January 2, 2006"))
	}
	return b.String()
}

func dayOf(rfc string) string {
	if t, err := time.Parse(time.RFC3339, rfc); err == nil {
		return t.Format("January 2, 2006")
	}
	return rfc
}

// fwaReferralLink: a 30-day name-and-e-mail link (one-time code) to the case documents, watermarked.
func (s *server) fwaReferralLink(r *http.Request, tenant, caseID, by string) (string, time.Time, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, err
	}
	token := hex.EncodeToString(buf)
	until := time.Now().UTC().Add(30 * 24 * time.Hour)
	if _, err := s.db.Exec(r.Context(), `
		INSERT INTO public.share_links (token, tenant, case_id, kind, object_key, expires_at, max_uses, max_files, created_by,
		                                access, can_view, can_download, watermark, label)
		VALUES ($1,$2,$3,'download','zip:case-documents',$4,25,25,$5,'identified',true,true,true,'Agency referral: fraud, waste or abuse')`,
		token, tenant, caseID, until, by); err != nil {
		return "", time.Time{}, err
	}
	return strings.TrimRight(s.cfg.PortalBaseURL, "/") + "/s/" + token, until, nil
}
