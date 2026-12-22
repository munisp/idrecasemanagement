package main

import (
	"strings"
	"testing"
)

func TestDecisionGapWords(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	cases := []struct {
		name                string
		found               bool
		outcome, rtype      string
		awarded, paid, owed *int64
		want                string
	}{
		{"no report", false, "", "", nil, nil, nil, "no outcome"},
		{"no outcome", true, "", "CLAIM_DISPUTE", nil, nil, nil, "no outcome"},
		{"overturned, no amount (FL26-001299)", true, "OVERTURNED", "CLAIM_DISPUTE", nil, nil, nil, "no amount awarded"},
		{"overturned, amount", true, "OVERTURNED", "CLAIM_DISPUTE", n(286200), nil, nil, ""},
		{"overturned, part paid, no owed", true, "OVERTURNED", "CLAIM_DISPUTE", n(286200), n(1000), nil, "amount owed"},
		{"partial needs owed", true, "PARTIALLY_OVERTURNED", "CLAIM_DISPUTE", n(100), nil, nil, "amount owed"},
		{"upheld, zero award", true, "UPHELD", "CLAIM_DISPUTE", n(0), n(500), nil, ""},
		{"IRO needs no amount", true, "OVERTURNED", "IRO", nil, nil, nil, ""},
	}
	for _, c := range cases {
		got := decisionGapWords(c.found, c.outcome, c.rtype, c.awarded, c.paid, c.owed)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
