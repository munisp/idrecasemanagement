// Author: Patrick Munis at newwave
package main

// Correspondence engine — program-template driven outbound email with a
// mandatory QA gate for attorney/PM-flagged templates, a full correspondence
// log (OUT + IN), and tokenized ShareFile-style upload/download links.
//
// Gaps closed: G3 (correspondence engine + CC matrix), G4 (QA gate),
// G9 (ShareFile replacement), G15 (template hygiene: templates live in
// program_rules config with explicit to/cc policy — one source of truth).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// templateDateKeys: sending one of these templates marks a date the source
// narrative names explicitly (e.g. "Date Case Accepted") -- previously
// nothing recorded it automatically, so it was a separate step staff had
// to remember on top of actually sending the letter. final_order is
// deliberately excluded: that date (date_recommendation_sent_to_agency)
// is set by the workflow at the same "Determination sent to FL" status
// transition, which is the single source of truth for it.
var templateDateKeys = map[string][]string{
	"acceptance":        {"date_case_accepted", "date_acknowledgment_letter_sent_to_provider"},
	"ineligible":        {"date_acknowledgment_letter_sent_to_provider", "date_ineligibility_letter_sent"},
	"dismissal":         {"date_acknowledgment_letter_sent_to_provider", "date_dismissal_letter_sent"},
	"plan_notification": {"date_acknowledgment_letter_sent_to_health_plan"},
	// The closing letters: each stops the clock that timed it.
	"plan_opt_out": {"date_opt_out_letter_sent"},
	"withdrawal":   {"date_withdrawal_letter_sent"},
	// Clock bases: each clock starts when its email actually goes out.
	"estimate_cost": {"estimate_sent_at"},
	"rfi":           {"rfi_sent_at"},
}

type CorrTemplate struct {
	Key     string   `json:"key"`
	Subject string   `json:"subject"`
	To      []string `json:"to"`      // party roles: provider|health_plan|filing_party|requester|agency…
	CC      []string `json:"cc"`      // copied parties per program CC matrix
	QARole  string   `json:"qa_role"` // "" = send immediately; else gated on that role
	// QAPreRole: a role that must check the draft BEFORE the QA role's
	// approval sends it (FL dismissal: the PM, then the Attorney).
	QAPreRole string `json:"qa_pre_role"`
	Thread    bool   `json:"thread"` // reply-all on the existing thread
	// Body is the program's standard message text (FL: verbatim from the
	// "Email Templates FL AHCA" source document) with {case_number},
	// {share_link} and {download_link} placeholders. The compose screen
	// pre-fills it; staff edit before sending, exactly as they used to fill
	// the Word templates. The caller's body still wins on send.
	Body string `json:"body"`

	// Set for what the Templates screen manages (templates_admin.go); a
	// program's own config carries none of these.
	Name        string `json:"name,omitempty"`     // the name people see; the key when empty
	Inactive    bool   `json:"inactive,omitempty"` // retired: kept, no longer offered
	Custom      bool   `json:"custom,omitempty"`   // added from the dashboard, not a standard template
	Edited      bool   `json:"edited,omitempty"`   // a standard template whose wording was changed
	UpdatedBy   string `json:"updated_by,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
	ContentFrom string `json:"content_from,omitempty"` // the template whose content a usage rule put here
}

// corrTemplates is every template of the tenant: the program's standard
// ones with any dashboard edits applied, then the ones people added.
func (s *server) corrTemplates(r *http.Request, tenant string) []CorrTemplate {
	base := s.baseCorrTemplates(r, tenant)
	if base == nil {
		return nil
	}
	return overlayTemplates(base, s.templateRows(r, tenant))
}

// resolveRecipients turns correspondence-template role labels (provider,
// health_plan, agency, requester, filing_party) into real contact emails,
// via the same account-id match account360 uses (case.provider_id/payer_id
// are accounts.id, confirmed directly against live data -- 158 real case
// matches on id; the legal-name match this comment used to describe never
// matched anything, a wrong assumption that had gone unverified since).
// Partial by design: "pm" would need a Keycloak user-by-role lookup this
// codebase has no API for anywhere yet, and "billed_party"/"all_parties"/
// "provider_or_plan" need invoice/template context resolveRecipients
// doesn't have — those roles resolve to no addresses here rather than a
// guess, so draftCorrespondence's caller-supplied to/cc (today's only
// path) still works as the fallback.
func (s *server) resolveRecipients(r *http.Request, tenant, caseID string, roles []string) []string {
	var providerAccountID, payerAccountID string
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT coalesce(provider_id,''), coalesce(payer_id,'') FROM tenant_%s.cases WHERE id=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&providerAccountID, &payerAccountID)

	lookup := func(accountID string) []string {
		if accountID == "" {
			return nil
		}
		rows, err := s.queryRows(r, `
			SELECT c.email FROM public.contacts c JOIN public.accounts a ON a.id = c.account_id
			WHERE a.tenant=$1 AND a.id::text=$2 AND coalesce(c.email,'') <> ''`, tenant, accountID)
		if err != nil {
			return nil
		}
		out := make([]string, 0, len(rows))
		for _, row := range rows {
			if e, ok := row["email"].(string); ok {
				out = append(out, e)
			}
		}
		return out
	}

	var agencyRecipients []string
	if cfg := s.loadProgram(r, tenant); cfg != nil {
		var raw []byte
		if err := s.db.QueryRow(r.Context(),
			`SELECT config->'correspondence'->'agency_recipients' FROM public.program_rules WHERE tenant=$1`, tenant).
			Scan(&raw); err == nil {
			_ = json.Unmarshal(raw, &agencyRecipients)
		}
	}
	// The AHCA members' addresses the office keeps in Letter settings (change log 2026-11-25 #18).
	var agencyEmails string
	_ = s.db.QueryRow(r.Context(), `SELECT coalesce(settings->'agency'->>'emails','') FROM public.letter_settings WHERE tenant=$1`, tenant).Scan(&agencyEmails)
	agencyRecipients = append(agencyRecipients, splitEmails(agencyEmails)...)

	seen := map[string]bool{}
	var out []string
	add := func(emails []string) {
		for _, e := range emails {
			if !seen[e] {
				seen[e] = true
				out = append(out, e)
			}
		}
	}
	// The address that asked to file stands in for a provider with no
	// contacts on its account (and for a dispute with no account linked).
	var requester, partyBilled string
	var planFiled bool
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT coalesce(details->>'requester_email',''), coalesce(details->>'party_billed',''),
		        upper(coalesce(details->>'filing_party_type','')) = 'HEALTH_PLAN' FROM tenant_%s.cases WHERE id=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&requester, &partyBilled, &planFiled)
	// A side with no CRM contacts is reached where its filing says: the TPA or filer that filed it, or the health
	// plan's email for notices given when it was filed (sideContact) -- so a letter's To is filled in, not typed.
	filed := func(side string) []string {
		if e := strings.TrimSpace(s.sideContact(r.Context(), tenant, caseID, side).email); e != "" {
			return []string{e}
		}
		return nil
	}
	// The address the filing gave for THIS dispute comes first; an organization's CRM contacts (every one of
	// them) only when the filing gave none -- a large plan's account holds many contacts, and a letter is for
	// the one that handles the dispute.
	provider := func() []string {
		if got := filed("PROVIDER"); len(got) > 0 {
			return got
		}
		if requester != "" {
			return []string{requester}
		}
		return lookup(providerAccountID)
	}
	plan := func() []string {
		if got := filed("HEALTH_PLAN"); len(got) > 0 {
			return got
		}
		return lookup(payerAccountID)
	}
	var pmRecipients []string
	var praw []byte
	if err := s.db.QueryRow(r.Context(),
		`SELECT config->'correspondence'->'pm_recipients' FROM public.program_rules WHERE tenant=$1`, tenant).Scan(&praw); err == nil {
		_ = json.Unmarshal(praw, &pmRecipients)
	}
	for _, role := range roles {
		switch role {
		case "filing_party":
			if planFiled { // a health plan filed this dispute itself
				add(plan())
			} else {
				add(provider())
			}
		case "provider", "requester":
			add(provider())
		case "health_plan":
			add(plan())
		case "agency":
			add(agencyRecipients)
		case "pm":
			add(pmRecipients)
		case "all_parties":
			add(provider())
			add(plan())
		case "billed_party":
			// who the Admin recorded as billed
			if partyBilled == "Provider" || partyBilled == "Both" {
				add(provider())
			}
			if partyBilled == "Health Plan" || partyBilled == "Both" {
				add(plan())
			}
		}
	}
	return out
}

// renderTemplate substitutes the case's placeholders ({case_number}, {provider_name}, {payer_name}, ...), the
// office's own names ({org_name}, {contact_email}, {agency_salutation}, ... -- letterVars) and the bracketed
// fill-ins the case can answer ([Plan name], [Provider Contact Name], ...).
func (s *server) renderTemplate(r *http.Request, tenant, caseID, text string) string {
	var caseNumber, providerID, payerID string
	var qpa int64
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`
		SELECT case_number, coalesce(provider_id,''), coalesce(payer_id,''), coalesce(qpa_cents,0)
		FROM tenant_%s.cases WHERE id=$1`, sanitizeTenant(tenant)), caseID).
		Scan(&caseNumber, &providerID, &payerID, &qpa)
	// Names as people know them: what was read from the documents or given
	// at intake. The internal ids these placeholders used to print mean
	// nothing in a letter.
	var provider, plan, filer, filerType, contact, providerContact, planContact, due string
	var disputed int64
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`
		SELECT coalesce(details->>'provider_org',''), coalesce(details->>'health_plan',''),
		       coalesce(details->>'requester_org',''), coalesce(details->>'filing_party_type',''),
		       coalesce(disputed_amount_cents,0), coalesce(details->>'requester_contact_name',''),
		       coalesce(nullif(details->>'provider_contact',''), ''), coalesce(nullif(details->>'health_plan_contact',''), '')
		FROM tenant_%s.cases WHERE id=$1`, sanitizeTenant(tenant)), caseID).Scan(&provider, &plan, &filer, &filerType, &disputed, &contact,
		&providerContact, &planContact)
	// The open invoice's due date, for "[due date]" in a payment reminder.
	_ = s.db.QueryRow(r.Context(), `
		SELECT coalesce(to_char(min(due_date), 'FMMonth FMDD, YYYY'), '') FROM public.invoices
		WHERE tenant=$1 AND case_id::text=$2 AND status='OPEN' AND due_date IS NOT NULL`, tenant, caseID).Scan(&due)
	if provider == "" {
		provider = s.accountName(r, tenant, providerID)
	}
	if plan == "" {
		plan = s.accountName(r, tenant, payerID)
	}
	provider, plan = letterPartyNames(provider, plan, filer, filerType)
	amount := "(amount not yet recorded)"
	if disputed > 0 {
		amount = fmt.Sprintf("$%s.%02d", groupThousands(disputed/100), disputed%100)
	}
	repl := map[string]string{
		"{case_number}":     caseNumber,
		"{provider_name}":   orWord(provider, "the provider"),
		"{payer_name}":      orWord(plan, "the health plan"),
		"{filing_party}":    orWord(filer, "the filing party"),
		"{disputed_amount}": amount,
		"{today}":           templateToday(),
		"{qpa}":             fmt.Sprintf("$%d.%02d", qpa/100, qpa%100),
		"{case_url_suffix}": "#/cases/" + caseID,
	}
	for k, v := range s.letterVars(r, tenant) {
		repl[k] = v
	}
	// Twice: an office value may itself use a variable ("Dear {agency_contacts},").
	for pass := 0; pass < 2; pass++ {
		for k, v := range repl {
			text = strings.ReplaceAll(text, k, v)
		}
	}
	// The filer's contact is its own side's contact: the provider's when a provider filed, the plan's when a plan did.
	if strings.EqualFold(filerType, "HEALTH_PLAN") {
		if planContact == "" {
			planContact = contact
		}
	} else if contact != "" {
		providerContact = contact
	}
	// The filer, as the letter greets it; and the Full Review estimate the Admin recorded in the Dispute Summary.
	filerName := orWord(contact, map[bool]string{true: plan, false: provider}[strings.EqualFold(filerType, "HEALTH_PLAN")])
	var estimateCents int64
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`SELECT coalesce((details->'dispute_summary'->>'full_review_estimate_cents')::bigint, 0)
		FROM tenant_%s.cases WHERE id=$1`, sanitizeTenant(tenant)), caseID).Scan(&estimateCents)
	estimate := ""
	if estimateCents > 0 {
		estimate = usd(estimateCents)
	}
	return fillInNames(text, letterNames{Provider: provider, Plan: plan, ProviderContact: providerContact, PlanContact: planContact, DueDate: due,
		Filer: filerName, Estimate: estimate})
}

// draftCorrespondence renders a program template for a case. If the template
// carries qa_role, the draft enters the QA queue (PENDING) and is NOT sent;
// otherwise it sends immediately.
func (s *server) draftCorrespondence(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, "CASE_MANAGER", "PM", "QA", "CODER", "NURSE_PHYSICIAN", "ATTORNEY", "FEDERAL_ADMIN", "PLATFORM_ADMIN", serviceRole) {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	var in struct {
		Template     string            `json:"template"` // template key from program config
		Body         string            `json:"body"`     // staff-composed body (subject comes from config)
		To           []string          `json:"to"`       // resolved recipient emails
		CC           []string          `json:"cc"`
		Vars         map[string]string `json:"vars"`          // extra placeholders
		ShareTokens  []string          `json:"share_tokens"`  // attach pre-created share links
		RfiTo        string            `json:"rfi_to"`        // "provider"|"plan" -- only used when template=="rfi"
		AutoShare    bool              `json:"auto_share"`    // mint an upload link and embed it (G9, no copy-paste)
		AutoDownload bool              `json:"auto_download"` // mint a download link for case documents and embed it
		// Documents picked on the send form: each goes out as a secure link (never an attachment), protected by
		// LinkSettings, or by the office's default for links in letters and e-mails when it is not given.
		DocIDs       []string      `json:"doc_ids"`
		LinkSettings *mailLinkOpts `json:"link_settings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Template == "" {
		http.Error(w, `{"error":"template required"}`, http.StatusBadRequest)
		return
	}
	// The template for this point on THIS case: the usage rules may put
	// another template's wording and recipients in its place.
	tpl := s.effectiveTemplate(r, tenant, caseID, in.Template)
	if tpl == nil {
		http.Error(w, `{"error":"unknown or retired template for this program"}`, http.StatusBadRequest)
		return
	}
	// The stage letters (acceptance, plan notification, Final Order...) are
	// steps: each can be drafted only when it is the case's next step.
	if !s.stepGuard(w, r, tenant, caseID, "letter:"+tpl.Key) {
		return
	}
	if msg := bundleRefusal(s.bundleWaiting(r.Context(), tenant, caseID, tpl.Key)); msg != "" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": msg})
		return
	}
	// An email that links its office letter (acceptance, ineligible...) waits for that letter (mail_letter.go).
	if msg := s.mailLetterRefusal(r.Context(), tenant, caseID, tpl.Key); msg != "" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": msg})
		return
	}
	// Resolve the template's role-keyed to/cc policy to real addresses when
	// the caller didn't already supply them -- previously the template's
	// own to/cc config was never actually used for anything, only its
	// subject/qa_role; address resolution was silently left to the caller
	// every time, with no fallback for roles that have no account contact.
	if len(in.To) == 0 {
		in.To = s.resolveRecipients(r, tenant, caseID, toRolesFor(tpl.Key, tpl.To, in.RfiTo))
		if len(in.To) == 0 && tpl.Key != "rfi" { // the template's own parties have no address: the side chosen on the form
			in.To = s.resolveRecipients(r, tenant, caseID, toRolesFor("rfi", nil, in.RfiTo))
		}
	}
	if len(in.CC) == 0 {
		in.CC = s.resolveRecipients(r, tenant, caseID, tpl.CC)
	}
	subject := s.renderTemplate(r, tenant, caseID, tpl.Subject)
	bodyText := in.Body
	if strings.TrimSpace(bodyText) == "" {
		bodyText = tpl.Body // program standard text (FL: verbatim source templates)
	}
	// {letter_text}: the email reads as its letter (mail_letter.go) -- so it waits for the letter.
	if t, ok := s.withLetterText(r.Context(), tenant, caseID, tpl.Key, bodyText); ok {
		bodyText = t
	} else {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "This email reads as its letter: generate the letter first and let it pass QA, then write the email."})
		return
	}
	// No cost estimate requested: the acceptance email carries no estimate language (the paragraphs about one go).
	if tpl.Key == "acceptance" && s.estimateDeclined(r, tenant, caseID) {
		bodyText = dropEstimateParagraphs(bodyText)
	}
	// "[contact name]" is the contact of the side the letter goes to.
	side := "[Provider Contact Name]"
	if (tpl.Key == "rfi" && in.RfiTo == "plan") || (tpl.Key != "rfi" && len(tpl.To) > 0 && (tpl.To[0] == "health_plan" || tpl.To[0] == "plan")) {
		side = "[Health Plan Contact Name]"
	}
	bodyText = strings.ReplaceAll(bodyText, "[contact name]", side)
	body := s.renderTemplate(r, tenant, caseID, bodyText)
	for k, v := range in.Vars {
		subject = strings.ReplaceAll(subject, "{"+k+"}", v)
		body = strings.ReplaceAll(body, "{"+k+"}", v)
	}
	// Auto-share (G9): the template or the sender wants a secure upload link in
	// the message. Mint one inline and substitute the {share_link} placeholder —
	// the case manager never leaves the compose screen to copy-paste a URL.
	// Fire when explicitly requested OR when the body still carries the
	// placeholder after variable substitution.
	if tpl.Key == "rfi" && s.portalRFI(r.Context(), tenant, caseID, in.RfiTo) {
		// That side answers in its portal (document_requests.go): the letter
		// tells it where, instead of carrying an upload link.
		portal := strings.TrimRight(s.cfg.PortalBaseURL, "/") + "/app.html#/document-requests"
		if strings.Contains(body, "{share_link}") {
			body = strings.ReplaceAll(body, "{share_link}", portal)
		} else {
			body += "\n\nPlease sign in to the portal and upload the documents under Document requests: " + portal
		}
		in.AutoShare = false
	}
	if in.AutoShare || strings.Contains(body, "{share_link}") {
		link := s.autoShareLink(r, tenant, caseID, "upload", "")
		if strings.Contains(body, "{share_link}") {
			body = strings.ReplaceAll(body, "{share_link}", link)
		} else {
			body += "\n\nSecure upload link: " + link
		}
	}
	// How any document link in this message is protected: the sender's choice, else the office's default.
	linkOpts := s.officeMailLink(r, tenant)
	if in.LinkSettings != nil {
		o, msg := normalizeMailLink(*in.LinkSettings)
		if msg != "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": msg})
			return
		}
		linkOpts = o
	}
	recipients := append(append([]string{}, in.To...), in.CC...)
	if len(in.DocIDs) > 20 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "share at most 20 documents in one message"})
		return
	}
	var docLinks []string
	for _, id := range in.DocIDs {
		var key, fn string
		var sealed, internal bool
		if err := s.db.QueryRow(r.Context(), fmt.Sprintf(`
			SELECT d.object_key, coalesce(d.filename,'document'), d.sealed, `+internalDocSQL+`
			FROM tenant_%s.documents d WHERE d.id::text=$1 AND d.case_id::text=$2 AND d.scan_status<>'BLOCKED'`,
			sanitizeTenant(tenant)), id, caseID).Scan(&key, &fn, &sealed, &internal); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "a picked document is not on this case"})
			return
		}
		if sealed || internal {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": fn + " is sealed or internal and is never shared outside the review team"})
			return
		}
		l, err := s.mintMailLink(r, tenant, caseID, key, linkOpts, recipients)
		if err != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return
		}
		docLinks = append(docLinks, "- "+fn+": "+l)
	}
	// The "how to submit" email's download link is the program's filing forms, not a case document (2026-12-22).
	if tpl.Key == filingFormsTemplate && strings.Contains(body, "{download_link}") {
		body = strings.ReplaceAll(body, "{download_link}", s.filingFormsURL())
	}
	// Auto-download (G9): {download_link} pins a download link to the case's
	// latest generated document (determination letter, notice) — the sender
	// never hunts the document panel for a URL.
	if in.AutoDownload || strings.Contains(body, "{download_link}") {
		var objectKey string
		_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`
			SELECT d.object_key FROM tenant_%s.documents d
			WHERE d.case_id=$1 AND NOT d.sealed AND d.scan_status<>'BLOCKED' AND NOT `+internalDocSQL+`
			ORDER BY d.created_at DESC LIMIT 1`, sanitizeTenant(tenant)), caseID).Scan(&objectKey)
		// The plan notification, the Final Order package and the rationale copy carry their own set of documents
		// (letterBundles), resolved when the link is used: the plan's set is its notice, the response form, the
		// preliminary review letter and the filing party's documentation.
		if _, ok := letterBundles[tpl.Key]; ok {
			objectKey = caseSetPrefix + tpl.Key
		}
		if k, _, ok := s.mailLetterDoc(r.Context(), tenant, caseID, tpl.Key); ok {
			objectKey = k // the case's own letter, never another document ("" = none: the refusal above stops it first)
		}
		link := ""
		if objectKey != "" {
			if l, err := s.mintMailLink(r, tenant, caseID, objectKey, linkOpts, recipients); err == nil {
				link = l
			}
		}
		if strings.Contains(body, "{download_link}") {
			if link != "" {
				body = strings.ReplaceAll(body, "{download_link}", link)
			} else {
				body = strings.ReplaceAll(body, "{download_link}",
					"(document pending — link will follow)")
			}
		} else if link != "" {
			body += "\n\nSecure document download link: " + link
		}
	}
	if len(docLinks) > 0 {
		body += "\n\nDocuments shared with you by secure link (no attachment):\n" + strings.Join(docLinks, "\n") +
			"\nEach link " + mailLinkWords(linkOpts) + "."
	}
	// append share links (G9) when requested
	if len(in.ShareTokens) > 0 {
		var links []string
		for _, tok := range in.ShareTokens {
			var kind string
			var expires time.Time
			if err := s.db.QueryRow(r.Context(),
				`SELECT kind, expires_at FROM public.share_links WHERE token=$1 AND tenant=$2 AND uses < max_uses`,
				tok, tenant).Scan(&kind, &expires); err != nil {
				continue
			}
			links = append(links, fmt.Sprintf("%s link (expires %s): /api/share/%s", kind, expires.Format("2006-01-02"), tok))
		}
		if len(links) > 0 {
			body += "\n\nSecure document links:\n" + strings.Join(links, "\n")
		}
	}

	toJ, _ := json.Marshal(in.To)
	ccJ, _ := json.Marshal(in.CC)
	status := "SENT"
	// QA gate (G4): the template's QA role must approve before send. The
	// worker is exempt -- what the workflow sends at a lapsed deadline is a
	// fixed notice with nobody at a compose screen to wait for.
	if tpl.QARole != "" && !contains(p.Roles, serviceRole) {
		status = "PENDING"
	}
	var qid string
	// artifact stores the template key (schema comment: "template key, e.g.
	// acceptance_provider") -- previously hardcoded to the literal 'EMAIL',
	// which made it impossible for qaDecision to ever look up which role's
	// approval a pending draft actually needed.
	_ = s.db.QueryRow(r.Context(), `
		INSERT INTO public.qa_reviews (tenant, case_id, artifact, channel, subject, body, to_recipients, cc_recipients, status, drafted_by, requested_by_sub, rfi_to)
		VALUES ($1,$2,$3,'email',$4,$5,$6,$7,$8,$9,$10,nullif($11,'')) RETURNING id`,
		tenant, caseID, tpl.Key, subject, body, toJ, ccJ, status, displayName(p), p.Subject, in.RfiTo).Scan(&qid)

	if status == "PENDING" {
		// Held for QA: nothing is sent yet, but the mail log shows it as
		// PENDING so "where is that email?" has an answer before approval.
		s.logCorrespondenceHeld(r, tenant, caseID, in.Template, subject, body, in.To, in.CC, p.Subject, qid)
		// The case shows it is waiting on QA, and the approver is told.
		if prev, changed := s.markCaseInQA(r, tenant, caseID, tpl.Key); changed {
			_, _ = s.db.Exec(r.Context(),
				`UPDATE public.qa_reviews SET prev_internal_status=$3 WHERE tenant=$1 AND id=$2`, tenant, qid, prev)
		}
		s.notifyQA(r, tenant, caseID, tpl.QARole, "QA_REVIEW",
			fmt.Sprintf("%s draft on case %s awaiting %s QA approval", tpl.Key, caseID, wfOwnerLabels[tpl.QARole]), "#/qa")
		s.notifyOnDraft(r, tenant, caseID, tpl.Key, tpl.QARole) // the PM sees it too (change log #24a)
	} else {
		// No QA gate on this template — deliver immediately via SMTP. Mail the provider queued for later
		// (mailqueue.go) is sent: it goes out automatically, so the letter counts as sent.
		body = s.withReplyCode(r.Context(), tenant, caseID, body) // how to answer, and the dispute's reply code (mail_trust.go)
		msgID, err := s.sendMailID(tenant, in.To, in.CC, subject, body)
		if err != nil && !errors.Is(err, errMailQueued) {
			s.logCorrespondence(r, tenant, caseID, "OUT", in.Template, subject, body, in.To, in.CC, p.Subject, err.Error())
			s.logActivity(r.Context(), tenant, caseID, "EMAIL_DELIVERY_FAILED",
				fmt.Sprintf("SMTP delivery failed for %q: %s", subject, err))
			http.Error(w, `{"error":"smtp delivery failed — draft retained as APPROVED for retry"}`, http.StatusBadGateway)
			return
		}
		_, _ = s.db.Exec(r.Context(), `UPDATE public.qa_reviews SET sent_at=now() WHERE tenant=$1 AND id=$2`, tenant, qid)
		s.logCorrespondence(r, tenant, caseID, "OUT", in.Template, subject, body, in.To, in.CC, p.Subject)
		s.noteMailMessageID(r.Context(), tenant, caseID, subject, msgID)
		if len(in.To) > 0 {
			s.logCorrespondenceInquiry(r, tenant, caseID, in.To[0], fmt.Sprintf("%s: %s", in.Template, subject), p.Subject)
		}
		s.logActivity(r.Context(), tenant, caseID, "EMAIL_SENT",
			fmt.Sprintf("%s sent to %d recipient(s) (cc %d) — template %s", subject, len(in.To), len(in.CC), in.Template))
		s.afterLetterSent(r, tenant, caseID, in.Template, in.RfiTo)
		s.recordPartyDocs(r, tenant, caseID, in.Template, in.RfiTo, subject, body, qid, in.To, in.CC, time.Time{})
		// "parties notified" and friends tick themselves on delivery.
		s.autoChecklist(r, tenant, caseID)
	}
	corrAction := "CORRESPONDENCE_SENT"
	if status == "PENDING" {
		corrAction = "CORRESPONDENCE_DRAFTED" // held at the QA gate, not yet sent
	}
	s.logAudit(r.Context(), tenant, caseID, corrAction, map[string]any{
		"by": p.Subject, "qa_id": qid, "template": in.Template, "status": status,
		"to": in.To, "cc": in.CC,
	})
	writeJSON(w, http.StatusOK, map[string]any{"qa_id": qid, "status": status, "subject": subject})
}

// qaQueue lists pending QA reviews; qaDecision approves/rejects. Approving a
// PENDING review marks it SENT and writes the correspondence log — nothing
// reaches a party without passing the gate.
// withCaseNumbers adds each row's case_number (from its case_id), so the QA gate shows the case people know.
func (s *server) withCaseNumbers(r *http.Request, tenant string, lists ...[]map[string]any) {
	var ids []string
	for _, l := range lists {
		for _, row := range l {
			if id := fmt.Sprint(row["case_id"]); id != "" && id != "<nil>" && !contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return
	}
	nums := map[string]string{}
	rows, err := s.db.Query(r.Context(), fmt.Sprintf(`SELECT id::text, case_number FROM tenant_%s.cases WHERE id::text = ANY($1)`, sanitizeTenant(tenant)), ids)
	if err != nil {
		return
	}
	for rows.Next() {
		var id, n string
		if rows.Scan(&id, &n) == nil {
			nums[id] = n
		}
	}
	rows.Close()
	// Who approved or reviewed it: stored as the account id; shown by name.
	var subs []string
	for _, l := range lists {
		for _, row := range l {
			row["case_number"] = nums[fmt.Sprint(row["case_id"])]
			if v, ok := row["reviewed_by"].(string); ok && len(v) == 36 && strings.Count(v, "-") == 4 && !contains(subs, v) {
				subs = append(subs, v)
			}
		}
	}
	if len(subs) > 0 {
		names := s.resolveSubjectNames(r.Context(), subs)
		for _, l := range lists {
			for _, row := range l {
				if v, ok := row["reviewed_by"].(string); ok && names[v] != "" {
					row["reviewed_by"] = names[v]
				}
			}
		}
	}
}

func (s *server) qaQueue(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, qaReadRoles...) {
		if hasAnyRole(p, qaDraftOnlyRoles...) {
			s.qaQueueOwn(w, r, p)
			return
		}
		http.Error(w, `{"error":"forbidden: requires a case-staff or QA role"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	// Optional ?case_id= filter — the conversational QA gate (Assistant thread)
	// renders the gate for ONE case inline, while the QA screen keeps the
	// full queue. Same query otherwise; the filter never changes semantics.
	if cid := r.URL.Query().Get("case_id"); cid != "" {
		rows, err := s.queryRows(r, `
			SELECT id, case_id, artifact, channel, subject, status, drafted_by, created_at
			FROM public.qa_reviews WHERE tenant=$1 AND status='PENDING' AND case_id=$2
			ORDER BY created_at DESC`, tenant, cid)
		if err != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"queue": rows})
		return
	}
	// The latest draft on top, like every list in the portal. The case's statutory dates still come with each
	// draft (shown as its "due" badge), so an urgent one is visible without reordering the queue.
	rows, err := s.queryRows(r, fmt.Sprintf(`
		SELECT q.id, q.case_id, q.artifact, q.channel, q.subject, q.status, q.drafted_by, q.created_at,
		       c.open_negotiation_end, c.offer_window_ends_at,
		       CASE WHEN q.artifact='final_order_rationale' AND coalesce(q.pre_approved_by,'')='' THEN 'ATTORNEY' ELSE '' END AS awaiting,
		       coalesce(q.pre_approved_by,'') AS pre_approved_by
		FROM public.qa_reviews q
		LEFT JOIN tenant_%s.cases c ON c.id::text = q.case_id
		WHERE q.tenant=$1 AND q.status='PENDING'
		ORDER BY q.created_at DESC -- the latest on top; each draft shows its case's statutory date
		`,
		sanitizeTenant(tenant)), tenant)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	// Each draft goes to whoever's turn it is (step_role): the Attorney's queue holds the drafts waiting for the
	// Attorney -- the decision letter's first check, and the Dismissal once QA has checked it -- and QA's leaves them
	// out. The scope used to name the decision letter alone, so a Dismissal waiting for the Attorney was in nobody's
	// queue but the PM's.
	roles := s.qaTemplateRoles(r, tenant)
	kept := rows[:0]
	for _, row := range rows {
		artifact, _ := row["artifact"].(string)
		pre, _ := row["pre_approved_by"].(string)
		tr := roles[artifact]
		step := qaStepRole(tr[0], tr[1], pre != "")
		row["step_role"] = step
		if qaQueueShows(p, step) {
			kept = append(kept, row)
		}
	}
	rows = kept
	// Aging: a PENDING draft older than qaAgingHours is stuck, not queued —
	// flag it so the queue screen (and the dashboard rollup) can tell a
	// 3-day-old draft from a 3-hour-old one. Same escalation pattern as
	// doc-findings aging; statutory ordering stays the primary sort.
	now := time.Now().UTC()
	for _, row := range rows {
		if ts, ok := row["created_at"].(time.Time); ok && now.Sub(ts) > qaAgingHours*time.Hour {
			row["aging"] = true
		}
	}
	// Recent decisions keep the page useful when the pending queue is empty —
	// reviewers see what the gate has been doing, not a blank screen.
	recent, _ := s.queryRows(r, `
		SELECT id, case_id, subject, status, drafted_by, reviewed_by, reviewed_at
		FROM public.qa_reviews WHERE tenant=$1 AND status<>'PENDING'
		ORDER BY reviewed_at DESC NULLS LAST LIMIT 20`, tenant)
	// Approved and handed back: waiting for the drafter to send.
	toSend, _ := s.queryRows(r, `
		SELECT id, case_id, artifact, subject, drafted_by, reviewed_by, reviewed_at, coalesce(requested_by_sub,'') AS requested_by_sub,
		       to_recipients, cc_recipients
		FROM public.qa_reviews WHERE tenant=$1 AND status='APPROVED' AND sent_at IS NULL AND coalesce(channel,'email')='email'
		ORDER BY reviewed_at DESC`, tenant)
	// Approved-but-unsent past qaSendOverdueHours: flag so the ready-to-send
	// list can tell "approved an hour ago" from "approved three days ago".
	for _, row := range toSend {
		if ts, ok := row["reviewed_at"].(time.Time); ok && now.Sub(ts) > qaSendOverdueHours*time.Hour {
			row["send_overdue"] = true
		}
	}
	s.markEstimatePairs(r, tenant, toSend)
	s.withCaseNumbers(r, tenant, rows, recent, toSend)
	writeJSON(w, http.StatusOK, map[string]any{"queue": rows, "recent": recent, "to_send": toSend})
}

// qaDraftOnlyRoles draft a gated letter without reviewing any: the Coder
// drafts the Full Review Estimated Cost email, the PM approves it, and the
// Coder sends it. They see only their own drafts in the QA gate.
var qaDraftOnlyRoles = []string{"CODER", "NURSE_PHYSICIAN", "DOCTOR", "NURSE"}

// qaQueueShows (change log #14): an Attorney's queue is the drafts whose turn is the Attorney's; QA's leaves those out.
// The PM, the Admin and the admins see every pending draft.
func qaQueueShows(p principal, stepRole string) bool {
	if hasAnyRole(p, "PM", "CASE_MANAGER", "FEDERAL_ADMIN", "PLATFORM_ADMIN") || contains(p.Roles, "TENANT_ADMIN") {
		return true
	}
	attorney, qa := contains(p.Roles, "ATTORNEY"), contains(p.Roles, "QA")
	switch {
	case attorney && qa:
		return true
	case attorney:
		return stepRole == "ATTORNEY"
	case qa:
		return stepRole != "ATTORNEY"
	}
	return true
}

// nurseFinalizesCase: nurse_finalizes is on and this case's review includes a medical review (client feedback
// 2026-12-19 #4).
func (s *server) nurseFinalizesCase(r *http.Request, tenant, caseID string) bool {
	if !s.featureEnabled(r, tenant, "nurse_finalizes") {
		return false
	}
	f, err := s.workflowFacts(r.Context(), tenant, caseID)
	return err == nil && wfClinical(f)
}

// qaTemplateRoles: artifact -> {qa_role, qa_pre_role} from the program's templates, plus the decision letter
// (final_order_rationale: the Attorney checks it, then QA reviews it -- change log #14).
func (s *server) qaTemplateRoles(r *http.Request, tenant string) map[string][2]string {
	out := map[string][2]string{"final_order_rationale": {"QA", "ATTORNEY"}}
	for _, t := range s.corrTemplates(r, tenant) {
		if t.QARole != "" || t.QAPreRole != "" {
			out[t.Key] = [2]string{t.QARole, t.QAPreRole}
		}
	}
	return out
}

// qaQueueOwn: the QA gate for a drafter -- their own drafts awaiting review, the approved ones waiting for them to
// send, and their recent decisions; and the same for every case they are now the specialist on, so a draft made
// before they were assigned is theirs to follow and send.
func (s *server) qaQueueOwn(w http.ResponseWriter, r *http.Request, p principal) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	rows, err := s.queryRows(r, `
		SELECT id, case_id, artifact, channel, subject, status, drafted_by, created_at
		FROM public.qa_reviews WHERE tenant=$1 AND status='PENDING' AND (requested_by_sub=$2 OR case_id IN (SELECT h.case_id FROM public.case_helpers h WHERE h.tenant=$1 AND h.user_id=$2)) ORDER BY created_at DESC`, tenant, p.Subject)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	recent, _ := s.queryRows(r, `
		SELECT id, case_id, subject, status, drafted_by, reviewed_by, reviewed_at
		FROM public.qa_reviews WHERE tenant=$1 AND status<>'PENDING' AND (requested_by_sub=$2 OR case_id IN (SELECT h.case_id FROM public.case_helpers h WHERE h.tenant=$1 AND h.user_id=$2))
		ORDER BY reviewed_at DESC NULLS LAST LIMIT 20`, tenant, p.Subject)
	toSend, _ := s.queryRows(r, `
		SELECT id, case_id, artifact, subject, drafted_by, reviewed_by, reviewed_at, coalesce(requested_by_sub,'') AS requested_by_sub,
		       to_recipients, cc_recipients
		FROM public.qa_reviews WHERE tenant=$1 AND status='APPROVED' AND sent_at IS NULL AND coalesce(channel,'email')='email'
		  AND (requested_by_sub=$2 OR case_id IN (SELECT h.case_id FROM public.case_helpers h WHERE h.tenant=$1 AND h.user_id=$2))
		ORDER BY reviewed_at DESC`, tenant, p.Subject)
	s.markEstimatePairs(r, tenant, toSend)
	s.withCaseNumbers(r, tenant, rows, recent, toSend)
	writeJSON(w, http.StatusOK, map[string]any{"queue": rows, "recent": recent, "to_send": toSend, "own_only": true})
}

func (s *server) qaGet(w http.ResponseWriter, r *http.Request) {
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, qaReadRoles...) {
		http.Error(w, `{"error":"forbidden: requires a case-staff or QA role"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	qid := chi.URLParam(r, "qaId")
	rows, err := s.queryRows(r, `
		SELECT id, case_id, artifact, channel, subject, body, to_recipients, cc_recipients, status, drafted_by, created_at,
		       coalesce(reviewed_by,'') AS reviewed_by, reviewed_at, sent_at, coalesce(review_note,'') AS review_note,
		       coalesce(requested_by_sub,'') AS requested_by_sub,
		       CASE WHEN artifact='final_order_rationale' AND status='PENDING' AND coalesce(pre_approved_by,'')='' THEN 'ATTORNEY' ELSE '' END AS awaiting,
		       coalesce(pre_approved_by,'') AS pre_approved_by
		FROM public.qa_reviews WHERE tenant=$1 AND id=$2`, tenant, qid)
	if err != nil || len(rows) == 0 {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	// What the reviewer previews besides the text: a letter's own PDF, and the documents an email's links carry.
	q := rows[0]
	if st, _ := q["status"].(string); st == "PENDING" {
		a, _ := q["artifact"].(string)
		pre, _ := q["pre_approved_by"].(string)
		tr := s.qaTemplateRoles(r, tenant)[a]
		q["step_role"] = qaStepRole(tr[0], tr[1], pre != "")
	}
	caseID, _ := q["case_id"].(string)
	artifact, _ := q["artifact"].(string)
	docs := []map[string]any{}
	if caseID != "" {
		t := sanitizeTenant(tenant)
		if q["channel"] == "letter" {
			var id, name string
			if s.db.QueryRow(r.Context(), fmt.Sprintf(`
				SELECT d.id::text, coalesce(d.filename,'') FROM tenant_%s.documents d, public.qa_reviews q
				WHERE q.tenant=$1 AND q.id::text=$2 AND d.case_id::text=$3
				  AND (d.object_key LIKE '%%/' || $4 || '-%%' OR ($4 = 'final_order_rationale' AND d.filename ILIKE 'Review Rationale and Letter%%'))
				  AND d.created_at <= q.created_at + interval '2 minutes'
				ORDER BY d.created_at DESC LIMIT 1`, t), tenant, qid, caseID, artifact).Scan(&id, &name) == nil {
				docs = append(docs, map[string]any{"doc_id": id, "filename": name})
			}
		} else if body, _ := q["body"].(string); body != "" {
			for _, id := range s.linkedDocs(r.Context(), tenant, caseID, body) {
				var name string
				_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`SELECT coalesce(filename,'') FROM tenant_%s.documents WHERE id::text=$1`, t), id).Scan(&name)
				docs = append(docs, map[string]any{"doc_id": id, "filename": name})
			}
		}
	}
	q["documents"] = docs
	// Admin context: how this template's drafts have fared at this gate
	// historically (Phase 3-lite observations). Evidence-citing — the
	// reviewer sees "this template is usually sent untouched" or "expect to
	// rewrite ~20%", not a recommendation to approve or reject.
	if artifact != "" {
		q["template_stats"] = s.qaTemplateStats(r, tenant, artifact)
	}
	writeJSON(w, http.StatusOK, q)
}

func (s *server) qaDecision(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	qid := chi.URLParam(r, "qaId")
	var in struct {
		Decision string `json:"decision"` // APPROVE|REJECT
		Note     string `json:"note"`
		// EditedBody implements the EDIT prong of accept/edit/reject: when
		// present on a PENDING row, the reviewer's text replaces the draft
		// body before the decision lands. The edit itself is recorded so the
		// audit trail always distinguishes model text from human text.
		EditedBody string `json:"edited_body"`
		// To/CC let the reviewer fix recipients before sending -- confirmed
		// live: a case with no provider/payer account linked resolves to
		// ZERO recipients at draft time (resolveRecipients has nothing to
		// look up), nothing caught that before the draft reached QA, and
		// approving it reached sendMail with an empty address list, which
		// SMTP rejects as a raw "503 need RCPT command" -- the exact error
		// the OLD response text promised a retry could fix, with no actual
		// way to supply one. nil (omitted) means "don't touch the stored
		// recipients"; present (even []) means "replace them with this".
		To *[]string `json:"to"`
		CC *[]string `json:"cc"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil ||
		(in.Decision != "APPROVE" && in.Decision != "REJECT") {
		http.Error(w, `{"error":"decision must be APPROVE or REJECT"}`, http.StatusBadRequest)
		return
	}
	p := r.Context().Value(ctxPrincipal{}).(principal)
	// One decision at a time per draft, across replicas: two people approving the same draft at the same moment
	// both read it as PENDING and both recorded a decision (and an approval that sends could have sent twice).
	if conn, err := s.db.Acquire(r.Context()); err == nil {
		defer conn.Release()
		var mine bool
		if conn.QueryRow(r.Context(), `SELECT pg_try_advisory_lock(hashtext('qa-decision:' || $1))`, qid).Scan(&mine) == nil && !mine {
			http.Error(w, `{"error":"someone else is deciding this draft right now — refresh to see their decision"}`, http.StatusConflict)
			return
		}
		defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtext('qa-decision:' || $1))`, qid) //nolint:errcheck
	}
	var caseID, subject, body, status, artifact, channel, draftedBy, requestedBySub, rfiTo string
	var toJ, ccJ []byte
	err := s.db.QueryRow(r.Context(),
		`SELECT case_id, subject, body, status, to_recipients, cc_recipients, artifact, coalesce(channel,'email'), coalesce(drafted_by,''), coalesce(requested_by_sub,''), coalesce(rfi_to,'') FROM public.qa_reviews WHERE tenant=$1 AND id=$2`,
		tenant, qid).Scan(&caseID, &subject, &body, &status, &toJ, &ccJ, &artifact, &channel, &draftedBy, &requestedBySub, &rfiTo)
	originalBody := body // the EDIT prong below may replace body; the draft-quality capture needs the pre-edit text
	// APPROVED (not yet SENT) + a fresh APPROVE decision is a retry of a
	// previously failed send -- status only reaches APPROVED-without-SENT
	// when sendMail below failed last time, and the response used to claim
	// "stays APPROVED so the reviewer can retry" with no actual way to do
	// that (calling this again always 409'd). REJECT still requires PENDING
	// -- rejecting something already approved isn't a retry, it's reversing
	// a decision, which this endpoint doesn't support.
	// Retry only applies to mail rows — channel 'note' rows (copilot
	// determination rationales) are terminal at APPROVED, nothing is sent.
	isRetry := status == "APPROVED" && in.Decision == "APPROVE" && channel != "note" && channel != "letter"
	if err != nil || (status != "PENDING" && !isRetry) {
		http.Error(w, `{"error":"not pending"}`, http.StatusConflict)
		return
	}
	// A draft the system made (the invoice email once its letter passes QA) has no person to hand it back to:
	// the approval sends it, as "Approve & send" says.
	systemDrafted := systemDraft(draftedBy)
	if isRetry && s.reviewerSends(r, tenant) && !systemDrafted {
		// Approving again what has already passed (a second click, or a stale page) changes nothing: say where the
		// draft is instead of refusing -- the decision the person wanted is already on record.
		writeJSON(w, http.StatusOK, map[string]any{"status": "APPROVED", "unchanged": true, "next": "with the Admin to send"})
		return
	}
	// Self-approval guard: the drafter and the reviewer must be different
	// people, or a "QA gate" isn't actually one. Skipped for action-batch-
	// originated drafts ("batch approved by X") -- those already passed an
	// independent human decision at the batch-approval step (approving a
	// draft_followup_correspondence action IS that decision); this row is
	// that decision's paperwork, not a second judgment call needing a
	// different reviewer. displayName(p) != "" guards strings.Contains(x,
	// "") always being true -- an empty name must never match everything.
	//
	// Also skipped when the draft is copilot-originated AND the approver is
	// the exact person who asked for it (requested_by_sub, not a
	// drafted_by name-match): a human composing their own correspondence
	// still needs a genuinely independent second reviewer before it reaches
	// a real external party, but an AI-drafted item never had a second
	// human in the loop at creation time either -- requiring one now adds
	// no check that wasn't already missing, and the usual review (does this
	// say what it should, is it grounded in the facts) still happens, same
	// reviewer, same read of the draft, just without a second account.
	// Deliberate product decision, not a workaround: this does NOT relax
	// the guard for human-composed (template-based) correspondence, which
	// is exactly the case the guard exists to cover.
	name := displayName(p)
	nameMatch := name != "" && !strings.Contains(draftedBy, "batch approved by") && strings.Contains(draftedBy, name)
	requesterMatch := requestedBySub != "" && requestedBySub == p.Subject
	selfApproval := nameMatch || requesterMatch
	// A program with a QA gate (every template names the role that approves
	// it -- the PM in FL) applies that gate to an assistant-written draft
	// too. Without this, an Admin could have the assistant write a letter
	// and approve it personally: no template matched, so no approving role
	// was required, and the exemption below waived the second person.
	programQARole := ""
	if strings.HasPrefix(artifact, "copilot_") {
		programQARole = defaultQARole(s.corrTemplates(r, tenant))
	}
	copilotRequesterExempt := strings.HasPrefix(artifact, "copilot_") && requesterMatch && programQARole == ""
	// A tenant admin (or a platform/federal admin) may decide their own drafts: the office's admin is the last word
	// on its own queue. It is recorded on the case so the missing second person is visible, not silent.
	adminSelf := selfApproval && wfIsAdmin(p)
	// Client feedback 2026-12-19 #4 (nurse_finalizes): after a medical review the Nurse Reviewer finalizes the
	// decision letter they wrote -- that approval is their own sign-off, taken in the Attorney's place as the first
	// check; QA (a different person) still reviews it before release.
	nurseFinal := artifact == "final_order_rationale" && status == "PENDING" && s.nurseFinalizesCase(r, tenant, caseID)
	nurseSignOff := false
	if nurseFinal && in.Decision == "APPROVE" && hasAnyRole(p, "NURSE_PHYSICIAN", "DOCTOR", "NURSE") {
		var pre string
		_ = s.db.QueryRow(r.Context(), `SELECT coalesce(pre_approved_by,'') FROM public.qa_reviews WHERE tenant=$1 AND id=$2`, tenant, qid).Scan(&pre)
		nurseSignOff = pre == ""
	}
	if selfApproval && !copilotRequesterExempt && !adminSelf && !nurseSignOff {
		http.Error(w, `{"error":"forbidden: cannot approve or reject your own draft -- needs a second reviewer"}`, http.StatusForbidden)
		return
	}
	if adminSelf {
		s.logActivity(r.Context(), tenant, caseID, "QA_SELF_DECIDED",
			fmt.Sprintf("%s: %s decided their own draft as an admin (%s)", subject, name, strings.ToLower(in.Decision)))
	}
	// Generic QA-role gate: the approver must hold the role the template
	// configured as qa_role (e.g. "ATTORNEY" on FL AHCA's dismissal
	// template), read straight from program_rules config -- no per-program
	// branching in Go. Falls back to a broad staff check when the artifact
	// doesn't match a known correspondence template (e.g. a lettergen-py
	// DOCX letter review, which opens a qa_reviews row with no qa_role
	// concept at all).
	qaRole, qaPreRole := "", ""
	for _, t := range s.corrTemplates(r, tenant) {
		if t.Key == artifact {
			qaRole, qaPreRole = t.QARole, t.QAPreRole
			break
		}
	}
	if qaRole == "" {
		qaRole = programQARole
	}
	// The uploaded decision report (decision_report.go) has no template. Decided 2026-11-13: the PM, the Attorney or
	// the Arbitrator approves it -- named here instead of falling through to "any case staff" -- and every decision is
	// audited with the role it was made in.
	var extraQARoles []string
	// Change log #14: the decision letter is checked by the Attorney (approve, or back to its drafter for revisions),
	// then reviewed by QA before release.
	if qaRole == "" && artifact == "final_order_rationale" {
		qaRole, qaPreRole = "QA", "ATTORNEY"
	}
	if nurseFinal {
		qaPreRole = "NURSE_PHYSICIAN"
	}
	// What every QA audit entry carries: which draft, of what kind, whose, the role the step needed and the role the
	// decider acted in.
	decidedAs := ""
	for _, rl := range append(append([]string{qaPreRole, qaRole}, extraQARoles...), "QA", "FEDERAL_ADMIN", "PLATFORM_ADMIN", "TENANT_ADMIN", "PM", "ATTORNEY", "ARBITRATOR", "CASE_MANAGER") {
		if rl != "" && hasAnyRole(p, rl) {
			decidedAs = rl
			break
		}
	}
	withQA := func(m map[string]any) map[string]any {
		m["qa_id"], m["artifact"], m["drafted_by"], m["required_role"], m["decided_as"], m["roles"] = qid, artifact, draftedBy, qaRole, decidedAs, p.Roles
		return m
	}
	if adminSelf {
		s.logAudit(r.Context(), tenant, caseID, "QA_SELF_DECIDED", withQA(map[string]any{"by": p.Subject, "decision": in.Decision}))
	}
	preDone := ""
	if qaPreRole != "" {
		_ = s.db.QueryRow(r.Context(),
			`SELECT coalesce(pre_approved_by,'') FROM public.qa_reviews WHERE tenant=$1 AND id=$2`, tenant, qid).Scan(&preDone)
	}
	// Until the first check is done, only the first role decides: it approves (below) or sends the draft back to its
	// drafter; the second role waits for it.
	firstCheck := qaPreRole != "" && status == "PENDING" && preDone == ""
	if firstCheck && !hasAnyRole(p, append(qaAcceptRoles(qaPreRole), "FEDERAL_ADMIN", "PLATFORM_ADMIN")...) {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("forbidden: %s checks this draft first, then %s approves it", qaStepLabel(qaPreRole), qaStepLabel(qaRole))})
		return
	}
	// Two-stage QA: until the first role has checked the draft, an APPROVE
	// from that role records the check and leaves the draft pending for the
	// second role; nothing is sent yet.
	if qaPreRole != "" && in.Decision == "APPROVE" && status == "PENDING" {
		var pre string
		_ = s.db.QueryRow(r.Context(),
			`SELECT coalesce(pre_approved_by,'') FROM public.qa_reviews WHERE tenant=$1 AND id=$2`, tenant, qid).Scan(&pre)
		if pre == "" {
			if !hasAnyRole(p, append(qaAcceptRoles(qaPreRole), "FEDERAL_ADMIN", "PLATFORM_ADMIN")...) {
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error": fmt.Sprintf("forbidden: %s checks this draft first, then %s approves and sends it", qaStepLabel(qaPreRole), qaStepLabel(qaRole))})
				return
			}
			_, _ = s.db.Exec(r.Context(),
				`UPDATE public.qa_reviews SET pre_approved_by=$3, pre_approved_at=now() WHERE tenant=$1 AND id=$2`, tenant, qid, displayName(p))
			s.logActivity(r.Context(), tenant, caseID, "QA_FIRST_CHECK",
				fmt.Sprintf("%s checked by %s — now with %s for approval", subject, displayName(p), qaStepLabel(qaRole)))
			s.logAudit(r.Context(), tenant, caseID, "QA_FIRST_CHECK", withQA(map[string]any{"by": p.Subject, "decided_as": qaPreRole}))
			if artifact == "final_order_rationale" {
				// The Attorney approved the decision letter: QA is told, and the workflow hears the Attorney's review
				// is complete (it waits for this signal to move the case to its determination).
				cn := s.caseNumberOf(r.Context(), tenant, caseID)
				who := "the Attorney"
				if nurseFinal {
					who = "the Nurse Reviewer"
				}
				s.notifyQA(r, tenant, caseID, qaRole, "DECISION_LETTER_APPROVED",
					fmt.Sprintf("Case %s: %s approved the decision letter — ready for your final review", cn, who), "#/qa")
				// The case workflow waits for this signal whoever finalized the letter.
				_ = s.sigCase(r.Context(), tenant, caseID, fmt.Sprintf("AHCA-%s-%s", strings.ToUpper(tenant), cn),
					"ATTORNEY_REVIEW_COMPLETE", map[string]any{"note": "Decision letter approved by " + displayName(p), "qa_id": qid, "finalized_by": who})
				s.logActivity(r.Context(), tenant, caseID, "ATTORNEY_REVIEW_COMPLETE", "Decision letter approved by "+who+" ("+displayName(p)+")")
				kind := "attorney"
				if nurseFinal {
					kind = "nurse"
				}
				s.addReportReviewer(r.Context(), tenant, caseID, kind)
			} else {
				s.notifyQA(r, tenant, caseID, qaRole, "QA_REVIEW",
					fmt.Sprintf("Case %s: the %s draft has passed %s's check and awaits your approval", s.caseNumberOf(r.Context(), tenant, caseID),
						templateWords(artifact), qaStepLabel(qaPreRole)), "#/qa")
			}
			writeJSON(w, http.StatusOK, map[string]any{"status": "PENDING", "first_check": "recorded",
				"next": "awaiting " + strings.TrimPrefix(qaStepLabel(qaRole), "the ") + " approval"})
			return
		}
		if pre == displayName(p) && !wfIsAdmin(p) {
			http.Error(w, `{"error":"forbidden: the second approval must come from a different person than the first check"}`, http.StatusForbidden)
			return
		}
	}
	if qaRole != "" && !(firstCheck && in.Decision == "REJECT") { // the first role's send-back was allowed above
		if !hasAnyRole(p, append(append(qaAcceptRoles(qaRole), "FEDERAL_ADMIN", "PLATFORM_ADMIN"), extraQARoles...)...) {
			who := strings.Join(append([]string{qaRole}, extraQARoles...), ", ")
			http.Error(w, fmt.Sprintf(`{"error":"forbidden: requires %s, FEDERAL_ADMIN, or PLATFORM_ADMIN"}`, who), http.StatusForbidden)
			return
		}
		// ARBITRATOR added: the portal's own QA Gate nav link already shows
		// to ARBITRATOR (has("CASE_MANAGER", "ARBITRATOR", "PM", "ATTORNEY",
		// ...)), and a federal determination letter's QA review -- which
		// lands here, not in the qa_role branch above -- is exactly the kind
		// of review an arbitrator needs to approve before it goes out.
	} else if !hasAnyRole(p, "CASE_MANAGER", "ARBITRATOR", "PM", "QA", "ATTORNEY", "FEDERAL_ADMIN", "PLATFORM_ADMIN") {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return
	}
	newStatus := "APPROVED"
	if in.Decision == "REJECT" {
		newStatus = "REJECTED"
	}
	// EDIT prong: a PENDING draft the reviewer rewrote lands with the human
	// text, and the review note records that an edit happened (model text is
	// never silently replaced — the QA row keeps drafted_by attribution and
	// the note flags the human revision).
	if in.EditedBody != "" && status == "PENDING" {
		body = in.EditedBody
		editMark := "[human-edited before " + in.Decision + "]"
		if in.Note != "" {
			in.Note = editMark + " " + in.Note
		} else {
			in.Note = editMark
		}
		_, _ = s.db.Exec(r.Context(),
			`UPDATE public.qa_reviews SET body=$3 WHERE tenant=$1 AND id=$2`, tenant, qid, body)
	}
	// displayName(p), not p.Subject -- drafted_by (same table) already uses
	// it; reviewed_by was the one field here still showing a bare UUID.
	// Only from the status read above: a decision taken meanwhile (another replica without the lock, a retry)
	// is not overwritten, and this one is refused instead of recorded twice.
	if tag, err := s.db.Exec(r.Context(), `
		UPDATE public.qa_reviews SET status=$3, reviewed_by=$4, reviewed_at=now(), review_note=$5
		WHERE tenant=$1 AND id=$2 AND status=$6`, tenant, qid, newStatus, displayName(p), in.Note, status); err != nil || tag.RowsAffected() == 0 {
		http.Error(w, `{"error":"this draft was decided by someone else just now — refresh to see their decision"}`, http.StatusConflict)
		return
	}
	// Phase 3-lite: every decision is a draft-quality observation (decision +
	// token edit distance when the reviewer rewrote the body). Synchronous on
	// purpose: losing observations to a queue outage would silently bias the
	// dataset that later decides which templates actually work.
	if status == "PENDING" { // not on send-retry re-approvals — one observation per draft
		s.captureQAEdit(r, tenant, qid, caseID, artifact, channel, draftedBy, in.Decision, originalBody, body, p.Subject)
	}

	var to, cc []string
	_ = json.Unmarshal(toJ, &to)
	_ = json.Unmarshal(ccJ, &cc)
	// Admin-supplied recipients replace whatever was stored (or never
	// resolved) at draft time -- persisted immediately so a retry after a
	// delivery failure doesn't need the address re-entered twice, and so
	// the qa_reviews row stays the source of truth for what actually sent.
	if in.To != nil {
		to = *in.To
		if toJ2, err := json.Marshal(to); err == nil {
			_, _ = s.db.Exec(r.Context(), `UPDATE public.qa_reviews SET to_recipients=$3 WHERE tenant=$1 AND id=$2`, tenant, qid, toJ2)
		}
	}
	if in.CC != nil {
		cc = *in.CC
		if ccJ2, err := json.Marshal(cc); err == nil {
			_, _ = s.db.Exec(r.Context(), `UPDATE public.qa_reviews SET cc_recipients=$3 WHERE tenant=$1 AND id=$2`, tenant, qid, ccJ2)
		}
	}
	deliveryError := ""
	// channel 'letter' (a generated PDF letter: decision report, cover letter, invoice, stage letters): approval
	// clears the document itself. Nothing is emailed here -- the letter goes out attached to the email that
	// carries it (the Final Order package, the acceptance email...), so there is no recipient to ask for.
	if in.Decision == "APPROVE" && channel == "letter" {
		s.logActivity(r.Context(), tenant, caseID, "LETTER_APPROVED",
			fmt.Sprintf("%s passed QA (%s) — ready to go out with its email", subject, displayName(p)))
		// An invoice that passed QA is mailed to the party billed: its email is drafted for the PM.
		if party := map[string]string{"invoice_health_plan": "HEALTH_PLAN", "invoice_provider": "PROVIDER"}[artifact]; party != "" {
			s.draftInvoiceEmail(r, tenant, caseID, party, qid)
		}
		s.logAudit(r.Context(), tenant, caseID, "QA_DECISION", withQA(map[string]any{
			"by": p.Subject, "decision": in.Decision, "subject": subject, "note": in.Note, "channel": channel,
		}))
		if requestedBySub != "" {
			s.notify(r, tenant, requestedBySub, "DRAFT_APPROVED",
				fmt.Sprintf("The letter %q passed QA.", subject), "#/cases/"+caseID)
		}
		if firstCheck && in.Decision == "REJECT" { // the Attorney's send-back: the PM hears of it (its drafter was told above)
			s.notifyRoles(r, tenant, caseID, "REVISIONS_REQUESTED", fmt.Sprintf("Case %s: %s sent the %s back to its drafter%s",
				s.caseNumberOf(r.Context(), tenant, caseID), qaStepLabel(qaPreRole), templateWords(artifact), orDash(" — "+in.Note)))
		} else {
			s.notifyOnQA(r, tenant, caseID, artifact, in.Decision, in.Note) // change log #24d
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": newStatus, "letter": true})
		return
	}
	if in.Decision == "APPROVE" && channel == "note" {
		// channel 'note' (copilot determination rationale): approval files the
		// rationale on the case timeline — nothing is emailed, ever.
		s.logActivity(r.Context(), tenant, caseID, "DETERMINATION_RATIONALE_FILED",
			fmt.Sprintf("Rationale approved in QA by %s:\n%s", p.Subject, truncate(body, 6000)))
		s.logAudit(r.Context(), tenant, caseID, "QA_DECISION", withQA(map[string]any{
			"by": p.Subject, "decision": in.Decision, "subject": subject, "note": in.Note, "channel": channel,
		}))
		if requestedBySub != "" {
			s.notify(r, tenant, requestedBySub,
				"DRAFT_APPROVED", fmt.Sprintf("Your draft %q was approved and filed on the case.", subject), "#/cases/"+caseID)
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": newStatus})
		return
	}
	if in.Decision == "APPROVE" {
		// The narrative's send-safety rule (drafts saved without addresses) ends
		// here: addresses enter only at QA-approved send time, and delivery goes
		// through the configured SMTP relay. Failure keeps status APPROVED (not
		// SENT) so the reviewer can retry — nothing is marked sent that wasn't.
		//
		// A failed send used to hard-502 the whole request here (an early
		// return before the QA_DECISION audit line below) -- confirmed live:
		// the approval itself WAS saved (the UPDATE above already ran), but
		// the reviewer saw an opaque Cloudflare 502 with no indication their
		// decision had actually gone through, and no audit trail existed for
		// that approval at all -- exactly the record a 502-looking "did this
		// even work?" moment most needs. Approval and delivery are now two
		// separate facts: the decision always succeeds and is always
		// audited; delivery failure is reported back in the 200 response
		// instead of standing in for the whole request's status.
		// Fails loud and clear instead of handing an empty recipient list to
		// SMTP -- confirmed live: that produced a raw "503 need RCPT command"
		// protocol error with no indication of WHY (the case had no
		// provider/payer account linked, so resolveRecipients had nothing to
		// resolve at draft time, and nothing caught it before now).
		// Hand-back (SOP stage 0): where the program has the drafter send,
		// approval does not deliver. The draft is APPROVED and goes back to
		// the Admin, who enters the addresses and sends it (qaSend).
		if s.reviewerSends(r, tenant) && !isRetry && !systemDrafted {
			who := requestedBySub
			if who == "" {
				who = "role:CASE_MANAGER"
			}
			s.notify(r, tenant, who, "DRAFT_APPROVED",
				fmt.Sprintf("%q passed QA — check the addresses and send it", subject), "#/qa")
			s.logActivity(r.Context(), tenant, caseID, "QA_APPROVED",
				fmt.Sprintf("QA-approved by %s: %s — back with the Admin to send", displayName(p), subject))
			s.logAudit(r.Context(), tenant, caseID, "QA_DECISION", withQA(map[string]any{
				"by": p.Subject, "decision": in.Decision, "subject": subject, "note": in.Note, "sent": false,
			}))
			s.notifyOnQA(r, tenant, caseID, artifact, in.Decision, in.Note) // approved: who hears it (role_notify.go)
			writeJSON(w, http.StatusOK, map[string]any{"status": "APPROVED", "next": "with the Admin to send"})
			return
		}
		if msg := bundleRefusal(s.bundleWaiting(r.Context(), tenant, caseID, artifact)); msg != "" {
			// Approved, but it goes only once the documents it carries have passed QA too.
			s.notifyOnQA(r, tenant, caseID, artifact, in.Decision, in.Note)
			writeJSON(w, http.StatusOK, map[string]any{"status": "APPROVED", "email_delivery_error": msg})
			return
		}
		// Change log 2026-11-25 #13: with a cost estimate requested, the Cost Estimate and the acceptance go out
		// together, the estimate first, once both have passed QA. The first approved waits for the second.
		if partner, ok := s.estimatePartner(r, tenant, caseID, artifact); ok && partner.status != "SENT" {
			if partner.status != "APPROVED" {
				s.logActivity(r.Context(), tenant, caseID, "QA_APPROVED_HELD",
					fmt.Sprintf("QA-approved by %s: %s — held until the %s passes QA; both go out together", displayName(p), subject, partner.label))
				s.logAudit(r.Context(), tenant, caseID, "QA_DECISION", withQA(map[string]any{
					"by": p.Subject, "decision": in.Decision, "subject": subject, "note": in.Note, "sent": false, "held_for": partner.artifact}))
				s.notifyOnQA(r, tenant, caseID, artifact, in.Decision, in.Note)
				writeJSON(w, http.StatusOK, map[string]any{"status": "APPROVED", "held": true,
					"next": "held until the " + partner.label + " passes QA; both go out together"})
				return
			}
			first, second := partner, qaPairItem{qid: qid, artifact: artifact, subject: subject, body: body, rfiTo: rfiTo, requestedBySub: requestedBySub, to: to, cc: cc}
			if artifact == "estimate_cost" {
				first, second = second, first
			}
			deliveryError = s.deliverApproved(r, p, tenant, first.qid, caseID, first.artifact, first.subject, first.body, first.rfiTo, first.requestedBySub, first.to, first.cc)
			if deliveryError == "" {
				deliveryError = s.deliverApproved(r, p, tenant, second.qid, caseID, second.artifact, second.subject, second.body, second.rfiTo, second.requestedBySub, second.to, second.cc)
			} else {
				deliveryError = "the Cost Estimate could not be sent, so the acceptance was held too: " + deliveryError
			}
		} else {
			deliveryError = s.deliverApproved(r, p, tenant, qid, caseID, artifact, subject, body, rfiTo, requestedBySub, to, cc)
		}
	} else {
		s.releaseCaseFromQA(r, tenant, caseID, qid)
		s.settleHeldMail(r, tenant, qid, "REJECTED", "rejected in QA"+orDash(": "+in.Note), body, to, cc)
		by := "QA"
		if firstCheck { // the first role (the Attorney, on a decision letter) sent it back before QA saw it
			by = "the " + wfOwnerLabels[qaPreRole]
		}
		s.logActivity(r.Context(), tenant, caseID, "QA_REJECTED",
			fmt.Sprintf("Draft sent back for revisions by %s (%s): %s%s", displayName(p), by, subject, orDash(" — "+in.Note)))
		if requestedBySub != "" { // the document's owner: its drafter
			s.notify(r, tenant, requestedBySub, "DRAFT_REJECTED",
				fmt.Sprintf("%s sent your draft %q back for revisions%s", by, subject, orDash(" — "+in.Note)), "#/cases/"+caseID)
		}
	}
	s.logAudit(r.Context(), tenant, caseID, "QA_DECISION", withQA(map[string]any{
		"by": p.Subject, "decision": in.Decision, "subject": subject, "note": in.Note,
		"email_delivery_error": deliveryError,
	}))
	s.notifyOnQA(r, tenant, caseID, artifact, in.Decision, in.Note) // change log #24d
	out := map[string]any{"status": newStatus}
	if deliveryError != "" {
		out["email_delivery_error"] = deliveryError
	}
	writeJSON(w, http.StatusOK, out)
}

// logCorrespondence is the platform's mail journal: EVERY inbound and
// outbound mail is recorded here — including failed deliveries, so "did that
// letter actually go out?" is answerable from the record, not from memory.
// case_id may be "" for pre-case mail (payment demands, intake links).
func (s *server) logCorrespondence(r *http.Request, tenant, caseID, direction, template, subject, body string, to, cc []string, actor string, deliveryErr ...string) {
	rcpts, _ := json.Marshal(map[string]any{"to": to, "cc": cc})
	status, derr := "SENT", ""
	if len(deliveryErr) > 0 && deliveryErr[0] != "" {
		status, derr = "FAILED", truncate(deliveryErr[0], 500)
	}
	_, _ = s.db.Exec(r.Context(), `
		INSERT INTO public.correspondence_log (tenant, case_id, direction, template, subject, body, recipients, sent_by, delivery_status, delivery_error)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		tenant, caseID, direction, template, subject, body, rcpts, actor, status, derr)
	// Mail that reached a party on the platform is kept under the dispute in its portal (party_documents.go).
	if direction == "OUT" && status == "SENT" && caseID != "" && template != "sharebox_download" {
		s.recordPartyDocs(r, tenant, caseID, template, "", subject, body, "", to, cc, time.Time{})
	}
}

// listMailJournal: GET /correspondence?direction=IN|OUT&q=... — the
// tenant-wide mail log. Every inbound and outbound mail lands here,
// including pre-case mail (intake links, payment demands, time reports) and
// inbound mail that matched no case — the "can we refer to it?" view.
// Staff-only: bodies carry party PII.
// mailJournalRoles may read the tenant-wide mail log (and what came attached to its inbound mail).
var mailJournalRoles = []string{"CASE_MANAGER", "PM", "FINANCE", "ARBITRATOR", "ATTORNEY", "TENANT_ADMIN", "FEDERAL_ADMIN", "PLATFORM_ADMIN", "STATE_AUDITOR"}

func (s *server) listMailJournal(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, mailJournalRoles...) {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	q := `SELECT c.id, c.case_id, COALESCE(k.case_number,'') AS case_number, c.direction, c.template,
	             c.subject, c.body, c.recipients, c.sent_by, c.created_at,
	             c.delivery_status, coalesce(c.delivery_error,'') AS delivery_error,
	             c.status_updated_at, coalesce(c.match_reason,'') AS match_reason, coalesce(c.hold_status,'') AS hold_status,
	             coalesce(hk.case_number,'') AS held_case_number, count(*) OVER() AS total_count
	      FROM public.correspondence_log c
	      LEFT JOIN tenant_` + sanitizeTenant(tenant) + `.cases k ON k.id::text = c.case_id
	      LEFT JOIN tenant_` + sanitizeTenant(tenant) + `.cases hk ON hk.id::text = nullif(c.held_case_id,'')
	      WHERE c.tenant=$1`
	args := []any{tenant}
	if d := r.URL.Query().Get("direction"); d == "IN" || d == "OUT" {
		q += ` AND c.direction=$2`
		args = append(args, d)
	}
	// The general inbound section: received mail that names no dispute, waiting to be filed by hand (mailfiling.go).
	if r.URL.Query().Get("unmatched") == "1" {
		q += ` AND c.direction='IN' AND c.case_id='' AND coalesce(c.hold_status,'') = ''`
	}
	// Held: mail that names a dispute but isn't from a sender trusted for it (mail_trust.go), waiting for a person.
	if r.URL.Query().Get("held") == "1" {
		q += ` AND c.direction='IN' AND c.hold_status='HELD'`
	}
	if term := strings.TrimSpace(r.URL.Query().Get("q")); term != "" {
		q += fmt.Sprintf(` AND (c.subject ILIKE $%d OR c.body ILIKE $%d OR k.case_number ILIKE $%d)`, len(args)+1, len(args)+1, len(args)+1)
		args = append(args, "%"+term+"%")
	}
	if st := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("status"))); st != "" {
		args = append(args, st)
		q += fmt.Sprintf(` AND c.delivery_status = $%d`, len(args))
	}
	if from := r.URL.Query().Get("from"); from != "" {
		args = append(args, from)
		q += fmt.Sprintf(` AND c.created_at >= $%d::date`, len(args))
	}
	if to := r.URL.Query().Get("to"); to != "" {
		args = append(args, to)
		q += fmt.Sprintf(` AND c.created_at < ($%d::date + interval '1 day')`, len(args))
	}
	limit, offset := pageParams(r, 100, 500)
	q += fmt.Sprintf(` ORDER BY c.created_at DESC, c.id DESC LIMIT %d OFFSET %d`, limit, offset)
	rows, err := s.queryRows(r, q, args...)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	// The window count rides on every row; a page past the end has no rows
	// and so reports only what it skipped.
	total := offset
	if len(rows) > 0 {
		total = int(toInt64(rows[0]["total_count"]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"mail": rows,
		"total": total, "next_offset": nextOffset(offset, limit, total)})
}

// listCorrespondence: full OUT/IN trail for a case.
func (s *server) listCorrespondence(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	limit, offset := pageParams(r, 50, 500)
	var total int
	if err := s.db.QueryRow(r.Context(),
		`SELECT count(*) FROM public.correspondence_log WHERE tenant=$1 AND case_id=$2`,
		tenant, caseID).Scan(&total); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	rows, err := s.queryRows(r, fmt.Sprintf(`
		SELECT id, direction, template, subject, recipients, sent_by, created_at,
		       delivery_status, coalesce(delivery_error,'') AS delivery_error
		FROM public.correspondence_log WHERE tenant=$1 AND case_id=$2
		ORDER BY created_at DESC, id DESC LIMIT %d OFFSET %d`, limit, offset),
		tenant, caseID)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"correspondence": rows,
		"total": total, "next_offset": nextOffset(offset, limit, total)})
}

// ---- Share links (G9: ShareFile replacement) --------------------------------

// createShareLink lives in share_access.go (access modes, per-org rights, expiry, watermark).

// autoShareLink mints a 7-day link (uploads: uploadLinkFiles files; downloads: 10 uses) for a case and returns the
// absolute portal URL. Used by draftCorrespondence's auto-share path so the
// sender never has to pre-create and paste a link. Failure is soft: the
// placeholder degrades to the relative path rather than failing the draft.
func (s *server) autoShareLink(r *http.Request, tenant, caseID, kind, objectKey string) string {
	if kind == "download" { // protected as the office set links in letters and e-mails
		if l, err := s.mintMailLink(r, tenant, caseID, objectKey, s.officeMailLink(r, tenant), nil); err == nil {
			return l
		}
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "/s/"
	}
	token := hex.EncodeToString(buf)
	p, _ := r.Context().Value(ctxPrincipal{}).(principal) // none in background work (a payment settled by the reconcile pass)
	if p.Subject == "" {
		p.Subject = "system"
	}
	if _, err := s.db.Exec(r.Context(), `
		INSERT INTO public.share_links (token, tenant, case_id, kind, object_key, expires_at, max_uses, max_files, created_by, watermark)
		VALUES ($1,$2,$3,$4, nullif($5,''), now() + interval '7 days', $7, $7, $6, $4 = 'download')`,
		token, tenant, caseID, kind, objectKey, p.Subject, shareLinkUses(kind, 10)); err != nil {
		return "/s/" + token
	}
	s.logActivity(r.Context(), tenant, caseID, "SHARE_LINK",
		fmt.Sprintf("Secure %s link auto-created for correspondence by %s", kind, p.Subject))
	return strings.TrimRight(s.cfg.PortalBaseURL, "/") + "/s/" + token
}

// resolveShareLink is the unauthenticated landing for a token (upload/download
// portal page consumes this; expiry and use-count enforced).
func (s *server) resolveShareLink(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	g, err := s.peekShare(r, token) // turned-off, expired and used-up links all answer 410
	if err != nil {
		http.Error(w, `{"error":"link expired or invalid"}`, http.StatusGone)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tenant": g.Tenant, "case_id": g.CaseID, "kind": g.Kind, "access": g.Access,
		"can_view": g.CanView, "can_download": g.CanDownload, "watermark": g.Watermark,
		"expires_at": g.ExpiresAt.Format(time.RFC3339), "remaining_uses": g.MaxUses - g.Uses,
	})
}

// reviewerSends reports whether this program hands an approved draft back to
// its drafter to send (config correspondence.reviewer_sends), as the FL SOP
// does, instead of sending on approval.
func (s *server) reviewerSends(r *http.Request, tenant string) bool {
	var on bool
	_ = s.db.QueryRow(r.Context(),
		`SELECT coalesce((config->'correspondence'->>'reviewer_sends')::boolean, false) FROM public.program_rules WHERE tenant=$1`,
		tenant).Scan(&on)
	return on
}

// deliverApproved sends an approved draft and applies everything that
// follows a letter going out. It returns the delivery error text, "" on
// success; a failure leaves the draft APPROVED so the send can be retried.
func (s *server) deliverApproved(r *http.Request, p principal, tenant, qid, caseID, artifact, subject, body, rfiTo, requestedBySub string, to, cc []string) (deliveryError string) {
	// De-identification gate: nothing with direct identifiers leaves the
	// building by mail. Fail-closed when deid is down (DEID_FAIL_OPEN=1
	// downgrades to a logged release). The decision is always persisted to
	// public.deid_reports.
	if block := s.deidGateOutbound(r, tenant, caseID, artifact, qid, subject+"\n"+body); block != "" {
		s.logActivity(r.Context(), tenant, caseID, "EMAIL_HELD_DEID",
			fmt.Sprintf("Outbound %q held at send time: %s", subject, block))
		return block
	}
	var sendErr error
	var msgID string
	if len(to) == 0 && len(cc) == 0 {
		sendErr = fmt.Errorf("no recipient email address on this draft — enter one and send again")
	} else {
		body = s.withReplyCode(r.Context(), tenant, caseID, body) // how to answer, and the dispute's reply code (mail_trust.go)
		mailBody := body
		// Client feedback 2026-12-19 #7 (letters_as_links): a stage letter to parties who all have a portal account
		// goes as a notice with a sign-in link; the letter itself is in their portal (recordPartyDocs keeps it).
		// A party without an account still gets the letter in full, or it could not read it at all.
		if link := s.letterLinkFor(r, tenant, caseID, artifact, rfiTo, to, cc); link != "" {
			mailBody = letterLinkNotice(subject, s.caseNumberOf(r.Context(), tenant, caseID), link)
			s.logActivity(r.Context(), tenant, caseID, "LETTER_AS_LINK",
				fmt.Sprintf("%q sent as a sign-in link to the parties' portal (the letter is kept there)", subject))
		}
		msgID, sendErr = s.sendMailID(tenant, to, cc, subject, mailBody)
	}
	queued := errors.Is(sendErr, errMailQueued)
	if err := sendErr; err != nil && !queued {
		deliveryError = err.Error()
		if !s.settleHeldMail(r, tenant, qid, "FAILED", err.Error(), body, to, cc) {
			s.logCorrespondence(r, tenant, caseID, "OUT", "qa_approved", subject, body, to, cc, p.Subject, err.Error())
		}
		s.logActivity(r.Context(), tenant, caseID, "EMAIL_DELIVERY_FAILED",
			fmt.Sprintf("SMTP delivery failed for %q: %s", subject, err))
		// The reviewer who clicked Approve already sees this in the
		// response; the person who ASKED for the draft in the first
		// place (often a different person, often not watching this
		// screen at all -- that's the whole point of a QA gate) had no
		// way to learn their mail never actually went out.
		if requestedBySub != "" {
			s.notify(r, tenant, requestedBySub, "DRAFT_SEND_FAILED",
				fmt.Sprintf("Your correspondence draft %q was approved but failed to send: %s", subject, deliveryError), "#/qa")
		}
	} else {
		_, _ = s.db.Exec(r.Context(),
			`UPDATE public.qa_reviews SET status='SENT', sent_at=now() WHERE tenant=$1 AND id=$2`, tenant, qid)
		if !s.settleHeldMail(r, tenant, qid, "SENT", "", body, to, cc) {
			s.logCorrespondence(r, tenant, caseID, "OUT", "qa_approved", subject, body, to, cc, p.Subject)
			s.noteMailMessageID(r.Context(), tenant, caseID, subject, msgID)
		} else if msgID != "" { // the held row is the record: it carries the Message-ID a reply will quote
			_, _ = s.db.Exec(r.Context(), `UPDATE public.correspondence_log SET internet_message_id=$3 WHERE tenant=$1 AND qa_review_id=$2`, tenant, qid, msgID)
		}
		if len(to) > 0 {
			s.logCorrespondenceInquiry(r, tenant, caseID, to[0], fmt.Sprintf("%s: %s", artifact, subject), p.Subject)
		}
		how := "sent"
		if queued {
			how = "accepted for sending — the mail provider's limit was reached, so it goes out automatically shortly"
		}
		s.logActivity(r.Context(), tenant, caseID, "EMAIL_SENT",
			fmt.Sprintf("QA-approved by %s: %s %s to %d recipient(s)", p.Subject, subject, how, len(to)))
		if requestedBySub != "" {
			s.notify(r, tenant, requestedBySub, "DRAFT_SENT",
				fmt.Sprintf("Your correspondence draft %q was approved and sent to %d recipient(s).", subject, len(to)), "#/cases/"+caseID)
		}
		// The letter is out: the case leaves its QA status, the dates the
		// SOP ties to this letter are set, and the workflow hears of it.
		s.releaseCaseFromQA(r, tenant, caseID, qid)
		s.afterLetterSent(r, tenant, caseID, artifact, rfiTo)
		s.recordPartyDocs(r, tenant, caseID, artifact, rfiTo, subject, body, qid, to, cc, time.Time{})
		// Notification is a fact now — the checklist follows.
		s.autoChecklist(r, tenant, caseID)
	}
	return deliveryError
}

// qaSend: POST /qa/{qaId}/send {to, cc} — the drafter sends a draft that has
// passed QA. The addresses can be corrected here; the text cannot (it is
// what was approved).
func (s *server) qaSend(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	qid := chi.URLParam(r, "qaId")
	p := r.Context().Value(ctxPrincipal{}).(principal)
	var in struct {
		To *[]string `json:"to"`
		CC *[]string `json:"cc"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	var caseID, subject, body, status, artifact, channel, requestedBySub, rfiTo string
	var toJ, ccJ []byte
	if err := s.db.QueryRow(r.Context(), `
		SELECT case_id, subject, body, status, to_recipients, cc_recipients, artifact, coalesce(channel,'email'),
		       coalesce(requested_by_sub,''), coalesce(rfi_to,'')
		FROM public.qa_reviews WHERE tenant=$1 AND id=$2`, tenant, qid).
		Scan(&caseID, &subject, &body, &status, &toJ, &ccJ, &artifact, &channel, &requestedBySub, &rfiTo); err != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	if status != "APPROVED" || channel != "email" {
		http.Error(w, `{"error":"only a draft that has passed QA and not yet been sent can be sent"}`, http.StatusConflict)
		return
	}
	// The drafter sends; Admins and admins may send any approved draft
	// (reminders the system drafted have no person behind them).
	// The specialist named on the case now sends it too: a draft outlives a reassignment.
	if requestedBySub != p.Subject && !hasAnyRole(p, "CASE_MANAGER", "FEDERAL_ADMIN", "PLATFORM_ADMIN") && !s.namedOnCase(r, tenant, caseID, p.Subject) {
		http.Error(w, `{"error":"forbidden: an approved draft is sent by the person who drafted it, the specialist now on the case, or an Admin"}`, http.StatusForbidden)
		return
	}
	var to, cc []string
	_ = json.Unmarshal(toJ, &to)
	_ = json.Unmarshal(ccJ, &cc)
	if in.To != nil {
		to = *in.To
		if j, err := json.Marshal(to); err == nil {
			_, _ = s.db.Exec(r.Context(), `UPDATE public.qa_reviews SET to_recipients=$3 WHERE tenant=$1 AND id=$2`, tenant, qid, j)
		}
	}
	if in.CC != nil {
		cc = *in.CC
		if j, err := json.Marshal(cc); err == nil {
			_, _ = s.db.Exec(r.Context(), `UPDATE public.qa_reviews SET cc_recipients=$3 WHERE tenant=$1 AND id=$2`, tenant, qid, j)
		}
	}
	if msg := bundleRefusal(s.bundleWaiting(r.Context(), tenant, caseID, artifact)); msg != "" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": msg})
		return
	}
	// Change log 2026-11-25 #13 (2026-11-26): with a cost estimate requested, the Cost Estimate and the acceptance go
	// out together from the QA gate once both have passed QA -- one Send, the estimate first, each to its own
	// recipients. Neither goes alone.
	var deliveryError string
	if partner, ok := s.estimatePartner(r, tenant, caseID, artifact); ok && partner.status != "SENT" {
		if partner.status != "APPROVED" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "The Cost Estimate and the acceptance go out together: the " +
				partner.label + " has not passed QA yet. Send them both once it has."})
			return
		}
		this := qaPairItem{qid: qid, artifact: artifact, subject: subject, body: body, rfiTo: rfiTo, to: to, cc: cc}
		first, second := this, partner
		if artifact == "acceptance" {
			first, second = partner, this
		}
		deliveryError = s.deliverApproved(r, p, tenant, first.qid, caseID, first.artifact, first.subject, first.body, first.rfiTo, "", first.to, first.cc)
		if deliveryError == "" {
			deliveryError = s.deliverApproved(r, p, tenant, second.qid, caseID, second.artifact, second.subject, second.body, second.rfiTo, "", second.to, second.cc)
		} else {
			deliveryError = "the Cost Estimate could not be sent, so the acceptance was held too: " + deliveryError
		}
		s.logAudit(r.Context(), tenant, caseID, "QA_SENT", map[string]any{"by": p.Subject, "qa_id": partner.qid, "subject": partner.subject,
			"to": partner.to, "cc": partner.cc, "sent_with": qid, "email_delivery_error": deliveryError})
	} else {
		deliveryError = s.deliverApproved(r, p, tenant, qid, caseID, artifact, subject, body, rfiTo, "", to, cc)
	}
	s.logAudit(r.Context(), tenant, caseID, "QA_SENT", map[string]any{
		"by": p.Subject, "qa_id": qid, "subject": subject, "to": to, "cc": cc, "email_delivery_error": deliveryError,
	})
	out := map[string]any{"status": "SENT"}
	if deliveryError != "" {
		out = map[string]any{"status": "APPROVED", "email_delivery_error": deliveryError}
	}
	writeJSON(w, http.StatusOK, out)
}

// defaultQARole is the role a program's QA gate belongs to: the one most of
// its templates name. "" for a tenant whose templates name none (no gate).
func defaultQARole(templates []CorrTemplate) string {
	n := map[string]int{}
	for _, t := range templates {
		if t.QARole != "" {
			n[t.QARole]++
		}
	}
	best, most := "", 0
	for role, c := range n {
		if c > most || (c == most && role < best) {
			best, most = role, c
		}
	}
	return best
}

func orWord(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

// groupThousands writes 1234567 as 1,234,567.
func groupThousands(n int64) string {
	s := fmt.Sprintf("%d", n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// accountName is the legal name of a linked CRM account, "" when there is
// none (the id is not a name and is never printed in its place).
func (s *server) accountName(r *http.Request, tenant, accountID string) string {
	if accountID == "" {
		return ""
	}
	var name string
	_ = s.db.QueryRow(r.Context(),
		`SELECT coalesce(legal_name,'') FROM public.accounts WHERE tenant=$1 AND id::text=$2`, tenant, accountID).Scan(&name)
	return name
}

// letterPartyNames fills a missing provider or plan name from the filer: the
// organization that filed IS the provider (or, when a health plan filed, the
// plan), and a letter should name it rather than say "the provider". A name
// already known is never replaced. Pure, so it is tested.
func letterPartyNames(provider, plan, filer, filingPartyType string) (string, string) {
	if strings.EqualFold(filingPartyType, "HEALTH_PLAN") {
		if plan == "" {
			plan = filer
		}
	} else if provider == "" {
		provider = filer
	}
	return provider, plan
}

// namedOnCase: sub is one of the specialists named on the case (case_helpers).
func (s *server) namedOnCase(r *http.Request, tenant, caseID, sub string) bool {
	var n int
	_ = s.db.QueryRow(r.Context(), `SELECT count(*) FROM public.case_helpers WHERE tenant=$1 AND case_id=$2 AND user_id=$3`,
		tenant, caseID, sub).Scan(&n)
	return n > 0
}

// estimateDeclined: the filing said no cost estimate is wanted (unknown counts as not declined).
func (s *server) estimateDeclined(r *http.Request, tenant, caseID string) bool {
	var v string
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`SELECT lower(coalesce(details->>'fee_estimate_requested','')) FROM tenant_%s.cases WHERE id::text=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&v)
	return v == "false" || v == "no"
}

// estimateRequested: the filer asked for a cost estimate (the packet's box, or the Admin's confirmation).
func (s *server) estimateRequested(r *http.Request, tenant, caseID string) bool {
	var v string
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`SELECT lower(coalesce(details->>'fee_estimate_requested','')) FROM tenant_%s.cases WHERE id::text=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&v)
	return v == "true" || v == "yes"
}

// dropEstimateParagraphs removes the paragraphs of a message that speak of a cost estimate.
func dropEstimateParagraphs(body string) string {
	paras := strings.Split(body, "\n\n")
	kept := paras[:0]
	for _, p := range paras {
		if l := strings.ToLower(p); strings.Contains(l, "estimated cost") || strings.Contains(l, "cost estimate") {
			continue
		}
		kept = append(kept, p)
	}
	return strings.Join(kept, "\n\n")
}

// systemDraft: a QA draft the system made itself ("system: invoice email for letter …"), not a person.
func systemDraft(draftedBy string) bool {
	return strings.HasPrefix(draftedBy, "system:") || draftedBy == "system"
}

// splitEmails: a typed list of addresses ("a@x.gov, b@x.gov; c@x.gov") as its addresses.
func splitEmails(v string) []string {
	var out []string
	for _, e := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\n' }) {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}

// toRolesFor: who a letter goes to. An RFI goes to the side picked on the form -- the Agency (the form's default since
// change log 2026-11-25 #18), the provider or the health plan; any other template to its own parties.
func toRolesFor(key string, tplTo []string, goesTo string) []string {
	// The "Goes to" choice (Agency by default on the form) picks the recipient of an RFI and, since 2026-11-26, of
	// the Final Order Rationale copy: the provider, the health plan or the Agency.
	if key != "rfi" && key != "final_order_rationale_copy" {
		return tplTo
	}
	switch goesTo {
	case "plan":
		return []string{"health_plan"}
	case "agency":
		return []string{"agency"}
	case "provider":
		return []string{"provider"}
	}
	if key == "final_order_rationale_copy" {
		return tplTo // no choice: the template's own recipients
	}
	return []string{"provider"} // blank: the provider, as before (older RFIs on file carry no choice)
}

// qaPairItem: one email of the Cost Estimate / acceptance pair, as its QA row holds it.
type qaPairItem struct {
	qid, artifact, label, status, subject, body, rfiTo, requestedBySub string
	to, cc                                                             []string
}

// estimatePartner (change log 2026-11-25 #13): for the Cost Estimate or the acceptance on a case whose filer asked
// for a cost estimate, the other one's latest QA row. ok is false for anything else (or when the other has no draft).
func (s *server) estimatePartner(r *http.Request, tenant, caseID, artifact string) (qaPairItem, bool) {
	other := map[string]string{"estimate_cost": "acceptance", "acceptance": "estimate_cost"}[artifact]
	if other == "" || !s.estimateRequested(r, tenant, caseID) {
		return qaPairItem{}, false
	}
	it := qaPairItem{artifact: other, label: map[string]string{"estimate_cost": "Cost Estimate", "acceptance": "acceptance"}[other]}
	var toJ, ccJ []byte
	if s.db.QueryRow(r.Context(), `
		SELECT id::text, status, coalesce(subject,''), coalesce(body,''), coalesce(rfi_to,''), coalesce(requested_by_sub,''),
		       coalesce(to_recipients,'[]'::jsonb), coalesce(cc_recipients,'[]'::jsonb)
		FROM public.qa_reviews WHERE tenant=$1 AND case_id::text=$2 AND artifact=$3 AND coalesce(channel,'email') = 'email'
		ORDER BY created_at DESC LIMIT 1`, tenant, caseID, other).
		Scan(&it.qid, &it.status, &it.subject, &it.body, &it.rfiTo, &it.requestedBySub, &toJ, &ccJ) != nil {
		it.status = "" // not drafted yet: this one waits for it
		return it, true
	}
	_ = json.Unmarshal(toJ, &it.to)
	_ = json.Unmarshal(ccJ, &it.cc)
	return it, true
}

// markEstimatePairs (2026-11-26): on the QA gate's "to send" list, the Cost Estimate and the acceptance of a case whose
// filer asked for an estimate say that they go out together, and whether the other one has passed QA yet.
func (s *server) markEstimatePairs(r *http.Request, tenant string, toSend []map[string]any) {
	for _, row := range toSend {
		art, _ := row["artifact"].(string)
		cid := fmt.Sprint(row["case_id"])
		if art != "estimate_cost" && art != "acceptance" {
			continue
		}
		if partner, ok := s.estimatePartner(r, tenant, cid, art); ok && partner.status != "SENT" {
			row["sends_with"] = map[string]any{"label": partner.label, "ready": partner.status == "APPROVED", "first": art == "estimate_cost"}
		}
	}
}

// linkLetterTemplates: the stage letters that may go as a sign-in link (letters_as_links).
var linkLetterTemplates = map[string]bool{"acceptance": true, "plan_notification": true, "ineligible": true, "dismissal": true,
	"estimate_cost": true, "withdrawal": true, "plan_opt_out": true, "final_order_rationale_copy": true}

// letterLinkFor: the portal link a stage letter goes as, or "" to send it in full (letters_as_links off, not a stage
// letter, or a party with no portal account to sign in to).
func (s *server) letterLinkFor(r *http.Request, tenant, caseID, artifact, rfiTo string, to, cc []string) string {
	if !linkLetterTemplates[artifact] || !s.featureEnabled(r, tenant, "letters_as_links") {
		return ""
	}
	page := ""
	sides := s.letterSides(r, tenant, caseID, artifact, rfiTo, to, cc)
	// Every side first: the letter goes as a link only if all of them can open it, and no account is made for a
	// letter that will go in full anyway.
	for side := range sides {
		// The other side has the dispute in its portal only once it is found eligible: until then (an ineligible or
		// dismissal letter) a link would lead it to a dispute it cannot open, so the letter goes in full.
		if !s.sideJoined(r.Context(), tenant, caseID, side) || !s.sideAccountPossible(r, tenant, caseID, side) {
			return ""
		}
	}
	for side := range sides {
		// A party with no portal account is given one (party_accounts_auto.go, client decision 2026-12-22).
		org := s.ensureSideAccount(r, tenant, caseID, side)
		switch {
		case strings.HasPrefix(org, "tpa:"):
			page = "#/tpa"
		case strings.HasPrefix(org, "plan:"):
			page = "#/healthplan"
		default:
			return "" // this party has no account: the letter goes in full
		}
	}
	if page == "" {
		return ""
	}
	return strings.TrimRight(s.cfg.PortalBaseURL, "/") + "/app.html" + page
}

// letterLinkNotice: the email a linked letter goes as -- no letter text, only where to read it.
func letterLinkNotice(subject, caseNumber, link string) string {
	return fmt.Sprintf("A letter about dispute %s has been issued: %s.\n\n"+
		"To protect the information in it, the letter is not attached to this email. Please sign in to the portal to "+
		"read and download it (open the dispute, then Letters and documents):\n\n%s\n\n"+
		"If you cannot sign in, reply to this email and we will help.", caseNumber, subject, link)
}
