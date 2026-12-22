// large_volume.go — the office's Large Volume Claim Disputes Policy. A provider whose dispute reaches 100 claims is
// sent the policy (client email 2026-12-21: "shared with providers when they submit a dispute containing more than
// 100 claims"), once per case, by a link to the PDF rather than an attachment.
package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

//go:embed assets/large_volume_policy.pdf
var largeVolumePolicyPDF []byte

const (
	largeVolumeThreshold  = 100 // "Requirements for claim disputes with 100 claims or more"
	largeVolumePolicyFile = "Large Volume Claim Disputes Policy.pdf"
	largeVolumePolicyPath = "/api/share/large-volume-policy"
	largeVolumeSentType   = "LARGE_VOLUME_POLICY_SENT"
)

// largeVolumePolicy: GET /api/share/large-volume-policy -- the policy PDF, public like the share help page.
func (s *server) largeVolumePolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", largeVolumePolicyFile))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(largeVolumePolicyPDF)
}

// largeVolumeDefaultSubject/Body: the email when the program has no "large_volume_policy" template of its own.
const largeVolumeDefaultSubject = "Large Volume Claim Disputes Policy {case_number}"
const largeVolumeDefaultBody = `Case Number: {case_number}

Thank you for your dispute submission. This dispute contains {num_claims} claims, so it falls under the {org_short} Large Volume Claim Disputes Policy. The policy adds requirements to the Florida AHCA Claims Dispute Filing Instructions for disputes with 100 claims or more. Disputes that do not follow it will be found ineligible for review.

Please read the policy here:
{policy_link}

If you have any questions regarding this correspondence, please email {contact_email} or call {contact_phone}.`

// sendLargeVolumePolicy emails the filing party the policy link once the case has 100 claims or more. Once per case:
// a sent email is recorded as LARGE_VOLUME_POLICY_SENT; a failed one is not, so the next claims update tries again.
func (s *server) sendLargeVolumePolicy(r *http.Request, tenant, caseID string) {
	ctx := r.Context()
	if !s.featureEnabled(r, tenant, "large_volume_policy") {
		return
	}
	var n int64
	var caseNumber string
	if s.db.QueryRow(ctx, fmt.Sprintf(`SELECT coalesce(num_claims,0), coalesce(case_number,'') FROM tenant_%s.cases WHERE id::text=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&n, &caseNumber) != nil || n < largeVolumeThreshold {
		return
	}
	if s.largeVolumePolicySent(ctx, tenant, caseID) {
		return
	}
	to := s.resolveRecipients(r, tenant, caseID, []string{"filing_party"})
	if len(to) == 0 {
		s.logActivity(ctx, tenant, caseID, "LARGE_VOLUME_POLICY_NO_CONTACT", fmt.Sprintf(
			"Case %s has %d claims, but the filing party has no email on file: send them the Large Volume Claim Disputes Policy by hand", caseNumber, n))
		return
	}
	subject, body := largeVolumeDefaultSubject, largeVolumeDefaultBody
	if tpl := s.effectiveTemplate(r, tenant, caseID, "large_volume_policy"); tpl != nil {
		subject, body = tpl.Subject, tpl.Body
	}
	link := strings.TrimRight(s.cfg.PortalBaseURL, "/") + largeVolumePolicyPath
	body = strings.NewReplacer("{policy_link}", link, "{num_claims}", strconv.FormatInt(n, 10)).Replace(body)
	if !strings.Contains(body, link) {
		body += "\n\nLarge Volume Claim Disputes Policy: " + link
	}
	subject, body = s.renderTemplate(r, tenant, caseID, subject), s.renderTemplate(r, tenant, caseID, body)
	const actor = "system:large-volume-policy"
	if err := s.sendMail(tenant, to, nil, subject, body); err != nil {
		s.logCorrespondence(r, tenant, caseID, "OUT", "large_volume_policy", subject, body, to, nil, actor, err.Error())
		typ := "EMAIL_DELIVERY_FAILED"
		if errors.Is(err, errMailQueued) {
			typ = "EMAIL_QUEUED"
		}
		s.logActivity(ctx, tenant, caseID, typ, fmt.Sprintf("Large Volume Claim Disputes Policy email: %s", err))
		return
	}
	s.logCorrespondence(r, tenant, caseID, "OUT", "large_volume_policy", subject, body, to, nil, actor)
	s.logActivity(ctx, tenant, caseID, largeVolumeSentType, fmt.Sprintf(
		"Case has %d claims: the Large Volume Claim Disputes Policy was emailed to %s", n, strings.Join(to, ", ")))
}

func (s *server) largeVolumePolicySent(ctx context.Context, tenant, caseID string) bool {
	var sent bool
	_ = s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.case_activities WHERE tenant=$1 AND case_id::text=$2 AND type=$3)`,
		tenant, caseID, largeVolumeSentType).Scan(&sent)
	return sent
}
