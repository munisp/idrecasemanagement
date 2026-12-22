package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// Document links in letters and e-mails. A letter or e-mail that shares documents carries a secure link, never
// an attachment. Its protection comes from the office's default (Letter settings > "Document links in letters
// and e-mails", group mail_links), which one message may tighten or loosen through the send form. With
// "recipients only", a link that asks for a name and e-mail sends its one-time code only to the addresses the
// message went to, so a forwarded copy does not open. A link password is never written into a message.

// mailLinkOpts: how a link in a letter or e-mail is protected.
type mailLinkOpts struct {
	Access         string `json:"access"`          // public | identified
	CanDownload    bool   `json:"can_download"`    // else view only in the browser
	Watermark      bool   `json:"watermark"`       // every copy marked with who it was shared with
	Days           int    `json:"days"`            // how long it works
	AskApproval    bool   `json:"ask_approval"`    // the recipient approves or asks for changes (identified only)
	RecipientsOnly bool   `json:"recipients_only"` // the code goes only to the message's own addresses (identified only)
	Password       string `json:"password,omitempty"`
}

// The defaults when the office has set none: what every link in a letter carried before the setting existed.
var mailLinkDefault = mailLinkOpts{Access: shareAccessPublic, CanDownload: true, Watermark: true, Days: 7}

// mailLinkUses: opens allowed on a link in a message (each recipient may open it a few times).
const mailLinkUses = 10

// lsMailLinks: the Letter settings fields and the values each takes.
var lsMailLinks = map[string][]string{
	"access":          {shareAccessPublic, shareAccessIdentified},
	"can_download":    {"yes", "no"},
	"watermark":       {"yes", "no"},
	"ask_approval":    {"yes", "no"},
	"recipients_only": {"yes", "no"},
}

// mailLinkSettingOK checks one Letter settings value of the mail_links group.
func mailLinkSettingOK(k, v string) string {
	if k == "days" {
		if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 90 {
			return "mail_links.days: a link works for 1 to 90 days"
		}
		return ""
	}
	if !contains(lsMailLinks[k], v) {
		return "mail_links." + k + ": choose one of " + strings.Join(lsMailLinks[k], ", ")
	}
	return ""
}

// mailLinkFromSettings reads the office default over the built-in one.
func mailLinkFromSettings(set map[string]string) mailLinkOpts {
	o := mailLinkDefault
	if set == nil {
		return o
	}
	if v := set["access"]; v == shareAccessPublic || v == shareAccessIdentified {
		o.Access = v
	}
	yes := func(k string, cur bool) bool {
		switch set[k] {
		case "yes":
			return true
		case "no":
			return false
		}
		return cur
	}
	o.CanDownload, o.Watermark = yes("can_download", o.CanDownload), yes("watermark", o.Watermark)
	o.AskApproval, o.RecipientsOnly = yes("ask_approval", o.AskApproval), yes("recipients_only", o.RecipientsOnly)
	if n, err := strconv.Atoi(set["days"]); err == nil && n >= 1 && n <= 90 {
		o.Days = n
	}
	return o
}

// normalizeMailLink makes a message's choice consistent and safe: approval and recipients-only need a
// recipient who says who they are; a link is always viewable.
func normalizeMailLink(o mailLinkOpts) (mailLinkOpts, string) {
	if o.Access != shareAccessPublic && o.Access != shareAccessIdentified {
		return o, "link access must be public or identified"
	}
	if o.Days < 1 || o.Days > 90 {
		return o, "a link works for 1 to 90 days"
	}
	if o.Password != "" && (len(o.Password) < 8 || len(o.Password) > 128) {
		return o, "a link password is 8 to 128 characters"
	}
	if o.Access == shareAccessPublic {
		o.AskApproval, o.RecipientsOnly = false, false
	}
	return o, ""
}

// mailLinkWords: one line for the message and the activity log on how the link is protected.
func mailLinkWords(o mailLinkOpts) string {
	var w []string
	if o.Access == shareAccessIdentified {
		if o.RecipientsOnly {
			w = append(w, "opens only for the addresses this message was sent to, with a one-time code")
		} else {
			w = append(w, "asks for your name and e-mail and sends a one-time code")
		}
	}
	if o.Password != "" {
		w = append(w, "needs the password we give you separately")
	}
	if !o.CanDownload {
		w = append(w, "view only")
	}
	if o.Watermark {
		w = append(w, "watermarked")
	}
	w = append(w, fmt.Sprintf("works for %d days", o.Days))
	return strings.Join(w, "; ")
}

// officeMailLink: the office's default for links in letters and e-mails.
func (s *server) officeMailLink(r *http.Request, tenant string) mailLinkOpts {
	return mailLinkFromSettings(s.letterSettings(r, tenant)["mail_links"])
}

// mintMailLink creates one download link for a letter or e-mail. objectKey is a document's key, a case set
// ("zip:case-documents", a letter bundle) or ""; recipients are the message's To and Cc addresses.
func (s *server) mintMailLink(r *http.Request, tenant, caseID, objectKey string, o mailLinkOpts, recipients []string) (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf)
	p, _ := r.Context().Value(ctxPrincipal{}).(principal) // none in background work
	by := p.Subject
	if by == "" {
		by = "system"
	}
	pwHash := ""
	if o.Password != "" {
		h, err := hashSharePassword(o.Password)
		if err != nil {
			return "", err
		}
		pwHash = h
	}
	var allowed []string
	if o.Access == shareAccessIdentified && o.RecipientsOnly {
		for _, e := range recipients {
			if e = strings.ToLower(strings.TrimSpace(e)); e != "" && !contains(allowed, e) {
				allowed = append(allowed, e)
			}
		}
	}
	if _, err := s.db.Exec(r.Context(), `
		INSERT INTO public.share_links (token, tenant, case_id, kind, object_key, expires_at, max_uses, max_files, created_by,
		                                access, can_view, can_download, watermark, label, password_hash, ask_approval, allowed_emails)
		VALUES ($1,$2,$3,'download', nullif($4,''), now() + make_interval(days => $5), $6, $6, $7,
		        $8, true, $9, $10, 'Sent in a letter or e-mail', nullif($11,''), $12, $13)`,
		token, tenant, caseID, objectKey, o.Days, mailLinkUses, by,
		o.Access, o.CanDownload, o.Watermark, pwHash, o.AskApproval, allowed); err != nil {
		return "", err
	}
	s.logActivity(r.Context(), tenant, caseID, "SHARE_LINK",
		fmt.Sprintf("Secure download link created for a letter or e-mail by %s: %s", by, mailLinkWords(o)))
	return strings.TrimRight(s.cfg.PortalBaseURL, "/") + "/s/" + token, nil
}

// shareRecipientOK: a link limited to its message's recipients opens only for those addresses.
func shareRecipientOK(g *shareGrant, email string) bool {
	if len(g.AllowedEmails) == 0 {
		return true
	}
	return contains(g.AllowedEmails, strings.ToLower(strings.TrimSpace(email)))
}
