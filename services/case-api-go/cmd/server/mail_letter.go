package main

// The stage emails that are a cover note for one office letter (2026-12-29): the acceptance email's {download_link}
// is the case's Acceptance Letter, not whatever document reached the case last. Before this the link was the newest
// document -- on prod the filing record, because the Acceptance Letter had never been generated -- so providers were
// told "see the results of the preliminary review in the letter linked below" and got their own filing back.

import (
	"context"
	"fmt"
)

// mailLetterParts: the email template -> the office letter(s) its link carries, the newest of them.
var mailLetterParts = map[string][]string{
	"acceptance":   {"acceptance_letter", "partial_acceptance_letter"},
	"ineligible":   {"ineligible_letter"},
	"dismissal":    {"dismissal_letter"},
	"withdrawal":   {"withdrawal_letter"},
	"plan_opt_out": {"plan_optout_letter"},
	"rfi":          {"rfi_letter"},
}

// mailLetterNames: how the refusal names the letter to generate.
var mailLetterNames = map[string]string{
	"acceptance": "Acceptance Letter", "ineligible": "Ineligible Dispute Letter", "dismissal": "Dismissal Letter",
	"withdrawal": "Withdrawal Letter", "plan_opt_out": "Plan Opt-out Letter", "rfi": "Request for Additional Information letter",
}

// mailLetterKeys: the letters of this email the program has (its letter_templates); none -> the email carries no
// office letter here and keeps the old link.
func (s *server) mailLetterKeys(ctx context.Context, tenant, mailKey string) []string {
	parts := mailLetterParts[mailKey]
	if len(parts) == 0 {
		return nil
	}
	var out []string
	for _, k := range parts {
		var has bool
		if s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.program_rules, jsonb_array_elements(coalesce(config->'letter_templates','[]'::jsonb)) t
			WHERE tenant=$1 AND t->>'key'=$2)`, tenant, k).Scan(&has) == nil && has {
			out = append(out, k)
		}
	}
	return out
}

// mailLetterDoc: the newest of the email's letters on the case that has passed QA; applies=false when the email
// carries no office letter in this program.
func (s *server) mailLetterDoc(ctx context.Context, tenant, caseID, mailKey string) (objectKey, name string, applies bool) {
	keys := s.mailLetterKeys(ctx, tenant, mailKey)
	if len(keys) == 0 {
		return "", "", false
	}
	_ = s.db.QueryRow(ctx, fmt.Sprintf(`
		SELECT d.object_key, coalesce(d.filename, d.id::text) FROM tenant_%s.documents d, unnest($2::text[]) k
		WHERE d.case_id::text=$1 AND d.scan_status='CLEAN' AND NOT d.sealed AND d.object_key LIKE '%%/' || k || '-%%'
		  AND coalesce((SELECT q.status FROM public.qa_reviews q WHERE q.tenant=$3 AND q.case_id::text=$1
		        AND q.channel='letter' AND q.artifact=k ORDER BY q.created_at DESC LIMIT 1), 'APPROVED') IN ('APPROVED','SENT')
		ORDER BY d.created_at DESC LIMIT 1`, sanitizeTenant(tenant)), caseID, keys, tenant).Scan(&objectKey, &name)
	return objectKey, name, true
}

// mailLetterRefusal: why this email can't be drafted yet -- its letter isn't generated, or hasn't passed QA. "" when
// it can (or the email carries no office letter).
func (s *server) mailLetterRefusal(ctx context.Context, tenant, caseID, mailKey string) string {
	key, _, applies := s.mailLetterDoc(ctx, tenant, caseID, mailKey)
	if !applies || key != "" {
		return ""
	}
	letter := mailLetterNames[mailKey]
	var status string
	_ = s.db.QueryRow(ctx, `SELECT status FROM public.qa_reviews WHERE tenant=$1 AND case_id::text=$2 AND channel='letter'
		AND artifact = ANY($3::text[]) ORDER BY created_at DESC LIMIT 1`, tenant, caseID, s.mailLetterKeys(ctx, tenant, mailKey)).Scan(&status)
	switch {
	case status == "REJECTED":
		return "The " + letter + " was sent back in QA. Correct it and generate it again; this email links it, so it can be written once the letter has passed QA."
	case status != "":
		return "The " + letter + " is waiting for QA. This email links it, so it can be written once the letter has passed QA."
	}
	return "Generate the " + letter + " first (Letters and documents, then Generate). This email links it, so it can be written once the letter has passed QA."
}

// mailLetterCarries: the preview's words for what the link gives, for an email that carries an office letter.
func (s *server) mailLetterCarries(ctx context.Context, tenant, caseID, mailKey string) (string, bool) {
	key, name, applies := s.mailLetterDoc(ctx, tenant, caseID, mailKey)
	if !applies {
		return "", false
	}
	if key == "" {
		return "nothing yet — the " + mailLetterNames[mailKey] + " isn't generated, or hasn't passed QA", true
	}
	return name, true
}
