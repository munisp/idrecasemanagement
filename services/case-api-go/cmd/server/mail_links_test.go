package main

import (
	"strings"
	"testing"
)

func TestMailLinkFromSettings(t *testing.T) {
	if got := mailLinkFromSettings(nil); got != mailLinkDefault {
		t.Fatalf("no setting should keep today's links: %+v", got)
	}
	got := mailLinkFromSettings(map[string]string{"access": "identified", "can_download": "no", "watermark": "yes",
		"days": "14", "ask_approval": "yes", "recipients_only": "yes"})
	want := mailLinkOpts{Access: "identified", CanDownload: false, Watermark: true, Days: 14, AskApproval: true, RecipientsOnly: true}
	if got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
	// Junk values fall back to the default, never to something looser.
	got = mailLinkFromSettings(map[string]string{"access": "everyone", "days": "900", "watermark": "maybe"})
	if got != mailLinkDefault {
		t.Fatalf("junk should fall back to the default: %+v", got)
	}
}

func TestMailLinkSettingOK(t *testing.T) {
	for k, v := range map[string]string{"access": "identified", "can_download": "no", "days": "30", "recipients_only": "yes"} {
		if msg := mailLinkSettingOK(k, v); msg != "" {
			t.Errorf("%s=%s refused: %s", k, v, msg)
		}
	}
	for k, v := range map[string]string{"access": "restricted", "days": "0", "watermark": "true"} {
		if mailLinkSettingOK(k, v) == "" {
			t.Errorf("%s=%s should be refused", k, v)
		}
	}
}

func TestNormalizeMailLink(t *testing.T) {
	o, msg := normalizeMailLink(mailLinkOpts{Access: "public", Days: 7, AskApproval: true, RecipientsOnly: true})
	if msg != "" || o.AskApproval || o.RecipientsOnly {
		t.Fatalf("a public link cannot ask for approval or hold a recipient list: %+v %q", o, msg)
	}
	if _, msg := normalizeMailLink(mailLinkOpts{Access: "identified", Days: 7, Password: "short"}); msg == "" {
		t.Fatal("a short password should be refused")
	}
	if _, msg := normalizeMailLink(mailLinkOpts{Access: "restricted", Days: 7}); msg == "" {
		t.Fatal("restricted links need signed-in organizations and are not made from a message")
	}
}

func TestShareRecipientOK(t *testing.T) {
	g := &shareGrant{AllowedEmails: []string{"plan@example.com", "ops@example.com"}}
	if !shareRecipientOK(g, " Plan@Example.com ") {
		t.Error("a recipient's address in other case should open")
	}
	if shareRecipientOK(g, "someone.else@example.com") {
		t.Error("a forwarded copy must not open")
	}
	if !shareRecipientOK(&shareGrant{}, "anyone@example.com") {
		t.Error("a link with no list is open to anyone who confirms their e-mail")
	}
}

func TestMailLinkWords(t *testing.T) {
	w := mailLinkWords(mailLinkOpts{Access: "identified", RecipientsOnly: true, Watermark: true, Days: 14, Password: "x"})
	for _, want := range []string{"addresses this message was sent to", "password we give you separately", "watermarked", "works for 14 days"} {
		if !strings.Contains(w, want) {
			t.Errorf("%q missing %q", w, want)
		}
	}
	if strings.Contains(w, "x;") || strings.Contains(w, ": x") {
		t.Error("the password itself must never be written")
	}
}
