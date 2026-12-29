package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebhookWants(t *testing.T) {
	cases := []struct {
		events []string
		typ    string
		want   bool
	}{
		{nil, "dispute.status_changed", true},
		{[]string{"*"}, "letter.sent", true},
		{[]string{"dispute.*"}, "dispute.closed", true},
		{[]string{"dispute.*"}, "documents.requested", false},
		{[]string{"invoice.issued"}, "invoice.issued", true},
		{[]string{"invoice.issued"}, "payment.received", false},
		{[]string{"dispute.*"}, "disputes.other", false},
	}
	for _, c := range cases {
		if got := webhookWants(c.events, c.typ); got != c.want {
			t.Errorf("webhookWants(%v, %q) = %v, want %v", c.events, c.typ, got, c.want)
		}
	}
}

func TestValidWebhookEvent(t *testing.T) {
	for _, ok := range []string{"*", "dispute.*", "invoice.issued", "letter.sent", "webhook.test"} {
		if !validWebhookEvent(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "dispute", "nope.*", "invoice.paid", "DISPUTE_CLOSED"} {
		if validWebhookEvent(bad) {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestWebhookTypeFor(t *testing.T) {
	for notice, want := range map[string]string{
		"DISPUTE_AGAINST_YOU": "dispute.filed_against_you", "DOCUMENTS_REQUESTED": "documents.requested",
		"CHANGE_REQUEST_APPROVED": "change_request.updated", "PAYMENT_REFUNDED": "payment.refunded", "SOMETHING_NEW": "notice.other",
	} {
		if got := webhookTypeFor(notice); got != want {
			t.Errorf("webhookTypeFor(%q) = %q, want %q", notice, got, want)
		}
	}
	// Every type a notice maps to is in the published list.
	for _, n := range []string{"DISPUTE_AGAINST_YOU", "DISPUTE_CLOSED", "RESPONDENT_RESPONDED", "PLAN_OPT_OUT_REQUESTED", "DOCUMENTS_REQUESTED",
		"DOCUMENT_REQUEST_CANCELLED", "EXTENSION_REQUESTED", "PERMISSION_REQUESTED", "PAYMENT_RECEIVED", "PAYMENT_REFUNDED", "BATCH_FILED", "CHANGE_REQUEST_X", "OTHER"} {
		if !validWebhookEvent(webhookTypeFor(n)) {
			t.Errorf("%s maps to %s, which is not a published event", n, webhookTypeFor(n))
		}
	}
}

func TestWebhookPublicIP(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.9", "192.168.1.1", "169.254.169.254", "100.64.1.1", "0.0.0.0", "::1", "fd00::1", "fe80::1", "::ffff:10.0.0.1"} {
		if webhookPublicIP(net.ParseIP(ip)) {
			t.Errorf("%s must not be reachable", ip)
		}
	}
	for _, ip := range []string{"104.16.0.1", "8.8.8.8", "2606:4700::1111"} {
		if !webhookPublicIP(net.ParseIP(ip)) {
			t.Errorf("%s is public", ip)
		}
	}
}

func TestCheckWebhookURL(t *testing.T) {
	for _, bad := range []string{"", "http://example.com/x", "https://user:pw@example.com/x", "https://localhost/x", "https://127.0.0.1/x",
		"https://10.0.0.5/hook", "https://[::1]/x", "https://intranet/x", "ftp://example.com", "https://example.com/x#frag"} {
		if _, why := checkWebhookURL(bad); why == "" {
			t.Errorf("%q should be refused", bad)
		}
	}
	if got, why := checkWebhookURL("https://8.8.8.8/idre/events"); why != "" || got != "https://8.8.8.8/idre/events" {
		t.Errorf("a public address was refused: %q %q", got, why)
	}
}

func TestWebhookSignature(t *testing.T) {
	body := []byte(`{"id":"evt_1","type":"webhook.test"}`)
	sig := webhookSignature("whsec_abc", 1767000000, body)
	m := hmac.New(sha256.New, []byte("whsec_abc"))
	m.Write([]byte("1767000000."))
	m.Write(body)
	if want := "t=1767000000,v1=" + hex.EncodeToString(m.Sum(nil)); sig != want {
		t.Fatalf("signature %q, want %q", sig, want)
	}
}

// The sender never reaches a private address, even one a partner's name resolves to.
func TestWebhookSendRefusesPrivate(t *testing.T) {
	hit := false
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer srv.Close()
	code, why := webhookSend(context.Background(), srv.URL, "s", "webhook.test", "d1", []byte(`{}`))
	if hit || code != 0 || !strings.Contains(why, "public internet") {
		t.Fatalf("private address reached: hit=%v code=%d why=%q", hit, code, why)
	}
}

func TestWebhookBackoff(t *testing.T) {
	var total float64
	for _, d := range webhookBackoff {
		total += d.Hours()
	}
	if len(webhookBackoff) != 6 || total < 38 || total > 40 {
		t.Fatalf("retries span %.1f h over %d tries; the docs say 1 min, 5 min, 30 min, 2 h, 12 h, 24 h", total, len(webhookBackoff))
	}
}
