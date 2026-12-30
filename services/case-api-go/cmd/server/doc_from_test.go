package main

import "testing"

func TestDocFromSide(t *testing.T) {
	// A TPA files for a provider against a health plan.
	tpaCase := sidesOf("PROVIDER", "billing@meridian.test", "t1", "Meridian Revenue Partners LLC", "admin@meridian.test",
		"", "", "", "HEALTH_PLAN", "Coastal Shield Health Plan, Inc.", "claims@coastal.test", "p1", "")
	// A health plan files against a provider.
	planCase := sidesOf("HEALTH_PLAN", "", "", "", "", "p1", "Coastal Shield Health Plan, Inc.", "claims@coastal.test",
		"PROVIDER", "Westshore Urgent Care LLC", "front@westshore.test", "", "")
	cases := []struct {
		cs           caseSides
		by, filename string
		want         string
	}{
		{tpaCase, "tpa:t1", "eob.pdf", "TPA"},
		{tpaCase, "filer:billing@meridian.test", "packet.pdf", "TPA"},
		{tpaCase, "respondent:Coastal Shield", "Response — x.pdf", "HEALTH_PLAN"},
		{tpaCase, "plan:p1", "a.pdf", "HEALTH_PLAN"},
		{tpaCase, "health-plan:Coastal Shield Health Plan, Inc.", "a.pdf", "HEALTH_PLAN"},
		{tpaCase, "requested:Coastal Shield Health Plan, Inc.", "Requested — a.pdf", "HEALTH_PLAN"},
		{tpaCase, "requested:Meridian Revenue Partners LLC", "Requested — a.pdf", "TPA"},
		{tpaCase, "email:CLAIMS@coastal.test", "Email — a.pdf", "HEALTH_PLAN"},
		{tpaCase, "email:someone@else.test", "Email — a.pdf", ""},
		{tpaCase, "sharebox:abcd1234", "a.pdf", ""},
		{tpaCase, "lettergen:NOTICE", "Filing packet as filed 2026-12-30.pdf", "TPA"},
		{tpaCase, "lettergen:NOTICE", "Responding party rebuttal as submitted 2026-12-30.pdf", "HEALTH_PLAN"},
		{tpaCase, "lettergen:ELIGIBILITY", "Eligibility letter.pdf", "OFFICE"},
		{tpaCase, "6f1c2d3e-0000-4000-8000-000000000001", "Review Rationale.pdf", "OFFICE"},
		{tpaCase, "e2e.case_manager", "notes.pdf", "OFFICE"},
		{tpaCase, "system", "letter.txt", "OFFICE"},
		{planCase, "filer:x", "packet.pdf", "HEALTH_PLAN"},
		{planCase, "respondent:Westshore", "Response — x.pdf", "PROVIDER"},
		{planCase, "email:front@westshore.test", "Email — a.pdf", "PROVIDER"},
	}
	for _, c := range cases {
		if got := docFromSide(c.by, c.filename, c.cs); got != c.want {
			t.Errorf("docFromSide(%q, %q) = %q, want %q", c.by, c.filename, got, c.want)
		}
	}
	// Provider-filed with no linked plan: the other side is the health plan.
	if cs := sidesOf("PROVIDER", "", "", "", "", "", "", "", "", "", "", "", ""); cs.filer != "PROVIDER" || cs.respondent != "HEALTH_PLAN" {
		t.Errorf("provider case sides = %+v", cs)
	}
}
