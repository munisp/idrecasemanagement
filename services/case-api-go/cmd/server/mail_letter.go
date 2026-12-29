package main

// The stage emails that are a cover note for one office letter (2026-12-29): the acceptance email's {download_link}
// is the case's Acceptance Letter, not whatever document reached the case last. Before this the link was the newest
// document -- on prod the filing record, because the Acceptance Letter had never been generated -- so providers were
// told "see the results of the preliminary review in the letter linked below" and got their own filing back.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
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
	"plan_notification": "Health Plan Notification letter", "final_order": "Cover Letter",
}

// mailLetterAlso: letters an email's package needs besides the one it reads as -- made with it when missing.
var mailLetterAlso = map[string][]string{"plan_notification": {"fl_plan_packet"}}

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
// it can (or the email carries no office letter). A letter not made yet is asked for here (2026-12-29: the Admin at
// "Draft the Acceptance letter" was sent to find a Generate button first): it goes to QA, and the email follows.
func (s *server) mailLetterRefusal(r *http.Request, tenant, caseID, mailKey string) string {
	ctx := r.Context()
	var keys []string
	if _, ok := mailLetterParts[mailKey]; ok {
		key, _, applies := s.mailLetterDoc(ctx, tenant, caseID, mailKey)
		if !applies || key != "" {
			return ""
		}
		keys = s.mailLetterKeys(ctx, tenant, mailKey)
	} else if parts, ok := letterTextParts[mailKey]; ok {
		// An email that only reads as its letter (the plan notification, the Final Order cover email).
		for _, k := range parts {
			if s.programHasLetter(ctx, tenant, k) {
				keys = append(keys, k)
			}
		}
		if len(keys) == 0 || s.letterText(ctx, tenant, caseID, mailKey) != "" {
			return ""
		}
	} else {
		return ""
	}
	letter := mailLetterNames[mailKey]
	var status string
	_ = s.db.QueryRow(ctx, `SELECT status FROM public.qa_reviews WHERE tenant=$1 AND case_id::text=$2 AND channel='letter'
		AND artifact = ANY($3::text[]) ORDER BY created_at DESC LIMIT 1`, tenant, caseID, keys).Scan(&status)
	after := " The email can be written as soon as QA approves the letter (it reads as the letter and links it)."
	switch {
	case status == "REJECTED":
		return "The " + letter + " was sent back in QA: correct it (see the QA note) and generate it again from the Mail tab, Generate a letter." + after
	case status != "":
		return "The " + letter + " is waiting for QA (QA queue)." + after
	}
	want := s.mailLetterToMake(ctx, tenant, caseID, mailKey, keys)
	if want == "" {
		return "Generate the " + letter + " first: the Mail tab, Generate a letter." + after
	}
	var caseNumber string
	_ = s.db.QueryRow(ctx, fmt.Sprintf(`SELECT case_number FROM tenant_%s.cases WHERE id::text=$1`, sanitizeTenant(tenant)), caseID).Scan(&caseNumber)
	by := "system"
	if p, ok := ctx.Value(ctxPrincipal{}).(principal); ok {
		by = displayName(p)
	}
	toMake := []string{want}
	for _, k := range mailLetterAlso[mailKey] {
		var has bool
		_ = s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.qa_reviews WHERE tenant=$1 AND case_id::text=$2 AND channel='letter'
			AND artifact=$3 AND status <> 'REJECTED')`, tenant, caseID, k).Scan(&has)
		if !has && s.programHasLetter(ctx, tenant, k) {
			toMake = append(toMake, k)
		}
	}
	for _, k := range toMake {
		if s.letterRepeat(ctx, tenant, caseID, k) != "" {
			continue
		}
		if err := s.enqueueLetter(r, tenant, caseID, caseNumber, k, by); err != nil {
			return "Generate the " + letter + " first: the Mail tab, Generate a letter." + after
		}
	}
	return "The " + letter + " is being made now and goes to the QA queue in a few seconds." + after
}

// programHasLetter: the program has this letter template (letter_templates).
func (s *server) programHasLetter(ctx context.Context, tenant, key string) bool {
	var has bool
	_ = s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.program_rules, jsonb_array_elements(coalesce(config->'letter_templates','[]'::jsonb)) t
		WHERE tenant=$1 AND t->>'key'=$2)`, tenant, key).Scan(&has)
	return has
}

// mailLetterToMake: which of the email's letters this case needs -- the partial acceptance when some claims were
// found ineligible, otherwise the email's own letter.
func (s *server) mailLetterToMake(ctx context.Context, tenant, caseID, mailKey string, keys []string) string {
	has := func(k string) bool {
		for _, x := range keys {
			if x == k {
				return true
			}
		}
		return false
	}
	if mailKey == "acceptance" {
		var partial bool
		_ = s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.case_claims WHERE tenant=$1 AND case_id::text=$2 AND status='INELIGIBLE')`,
			tenant, caseID).Scan(&partial)
		if partial && has("partial_acceptance_letter") {
			return "partial_acceptance_letter"
		}
		if has("acceptance_letter") {
			return "acceptance_letter"
		}
		return ""
	}
	if len(keys) > 0 {
		return keys[0]
	}
	return ""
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

// {letter_text} (2026-12-29, "why can't the emails say the same thing"): the email reads as its letter does -- the
// letter's own words, as lettergen filled them in (its QA item's text), from the RE: line on. The dates of service
// and member names stay in the linked letter only: an email is no place for a patient's details.
const letterTextToken = "{letter_text}"

// letterTextParts: the letters an email may quote, newest first among them.
var letterTextParts = map[string][]string{
	"plan_notification": {"plan_notification_letter"},
	"final_order":       {"cover_letter_final_notice"},
}

func letterTextKeys(mailKey string) []string {
	if k, ok := letterTextParts[mailKey]; ok {
		return k
	}
	return mailLetterParts[mailKey]
}

// letterText: the newest released letter's text for this email, PHI lines out; "" when there is none.
func (s *server) letterText(ctx context.Context, tenant, caseID, mailKey string) string {
	keys := letterTextKeys(mailKey)
	if len(keys) == 0 {
		return ""
	}
	var body string
	_ = s.db.QueryRow(ctx, `SELECT coalesce(body,'') FROM public.qa_reviews WHERE tenant=$1 AND case_id::text=$2
		AND channel='letter' AND artifact = ANY($3::text[]) AND status IN ('APPROVED','SENT') ORDER BY created_at DESC LIMIT 1`,
		tenant, caseID, keys).Scan(&body)
	return letterEmailText(body)
}

// letterEmailText: a letter's text as an email body -- from its RE: line (the letterhead, date and address block are
// the email's own header), without the Date(s) of Service and Member Name(s) lines.
func letterEmailText(body string) string {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	start := 0
	for i, ln := range lines {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(ln)), "RE:") {
			start = i
			break
		}
	}
	var out []string
	for _, ln := range lines[start:] {
		t := strings.ToLower(strings.TrimSpace(ln))
		if strings.HasPrefix(t, "date(s) of service") || strings.HasPrefix(t, "dates of service") ||
			strings.HasPrefix(t, "date of service") || strings.HasPrefix(t, "member name") {
			continue
		}
		out = append(out, strings.TrimRight(ln, " \t"))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// withLetterText fills {letter_text}; ok=false when the email quotes a letter the case doesn't have (released) yet.
func (s *server) withLetterText(ctx context.Context, tenant, caseID, mailKey, body string) (string, bool) {
	if !strings.Contains(body, letterTextToken) {
		return body, true
	}
	t := s.letterText(ctx, tenant, caseID, mailKey)
	if t == "" {
		return body, false
	}
	// What the template adds after the letter (its links) goes above the letter's sign-off, as a letter would say it.
	before, after, _ := strings.Cut(body, letterTextToken)
	if i := signOffAt(t); i > 0 && strings.TrimSpace(after) != "" {
		return before + strings.TrimSpace(t[:i]) + "\n\n" + strings.TrimSpace(after) + "\n\n" + t[i:], true
	}
	return before + t + after, true
}

// signOffAt: where the letter's closing ("Sincerely,") starts, or -1.
func signOffAt(t string) int {
	for _, w := range []string{"\nSincerely", "\nRespectfully", "\nRegards"} {
		if i := strings.LastIndex(t, w); i >= 0 {
			return i + 1
		}
	}
	return -1
}
