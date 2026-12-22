package main

import (
	"strings"
	"testing"
	"time"
)

func TestFwaIndependence(t *testing.T) {
	helpers := map[string]string{"NURSE_PHYSICIAN": "nurse-on-case", "CODER": "coder-1"}
	cases := []struct {
		who  string
		ok   bool
		want string
	}{
		{"", false, "no one"},
		{"reporter", false, "reported"},
		{"assignee", false, "assigned"},
		{"nurse-on-case", false, "nurse physician"},
		{"nurse-free", true, ""},
	}
	for _, c := range cases {
		ok, why := fwaIndependence(c.who, "reporter", "assignee", helpers)
		if ok != c.ok || !strings.Contains(why, c.want) {
			t.Errorf("%q: got %v %q, want %v %q", c.who, ok, why, c.ok, c.want)
		}
	}
}

func TestFwaReferralBody(t *testing.T) {
	f := map[string]any{"reason": "Same CPT billed 40 times in one day", "reported_by": "manual.coder", "reported_at": "2026-12-22T10:00:00Z",
		"reviewer": "manual.nurse_physician", "reviewer_findings": "Records do not support the volume", "summary": "Refer to AHCA"}
	b := fwaReferralBody("FL26-1025691", f, "manual.pm", "https://idre.newfire.app/s/abc", time.Date(2027, 1, 21, 0, 0, 0, 0, time.UTC))
	for _, want := range []string{"case FL26-1025691", "manual.coder on December 22, 2026", "Same CPT billed 40 times",
		"manual.nurse_physician, who concurs", "Records do not support", "Program Manager's summary (manual.pm)", "Refer to AHCA",
		"https://idre.newfire.app/s/abc", "January 21, 2027", "one-time code"} {
		if !strings.Contains(b, want) {
			t.Errorf("referral body lacks %q:\n%s", want, b)
		}
	}
}
