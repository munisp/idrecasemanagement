package main

import "testing"

// Client feedback 2026-12-19 #1: Legal (Attorney) and Operations (PM) approve an override; never the requester,
// never one person for both.
func TestOverrideSignerOK(t *testing.T) {
	att := principal{Subject: "att", Roles: []string{"ATTORNEY"}}
	pm := principal{Subject: "pm", Roles: []string{"PM"}}
	both := principal{Subject: "both", Roles: []string{"ATTORNEY", "PM"}}
	admin := principal{Subject: "adm", Roles: []string{"CASE_MANAGER"}}
	cases := []struct {
		name          string
		p             principal
		as, req, other string
		ok            bool
	}{
		{"attorney signs legal", att, "legal", "adm", "", true},
		{"pm signs operations", pm, "operations", "adm", "", true},
		{"pm cannot sign legal", pm, "legal", "adm", "", false},
		{"attorney cannot sign operations", att, "operations", "adm", "", false},
		{"admin cannot sign", admin, "legal", "x", "", false},
		{"requester cannot sign", att, "legal", "att", "", false},
		{"one person not both", both, "operations", "adm", "both", false},
		{"unknown part", att, "finance", "adm", "", false},
	}
	for _, c := range cases {
		if got := overrideSignerOK(c.p, c.as, c.req, c.other) == ""; got != c.ok {
			t.Errorf("%s: ok=%v, want %v", c.name, got, c.ok)
		}
	}
}
