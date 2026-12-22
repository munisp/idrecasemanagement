package main

import (
	"strings"
	"testing"
)

var flItems = []string{
	"requester email + organization on file", "initial review fee paid (the amount in Configuration > Fees)",
	"case number assigned (FL{yy}-{seq})",
	"disputed amount meets threshold for provider type/contracted status",
	"proof of timely filing attached (last EOB date, service date, or appeal documents)",
	"filing window not expired (12 months from final determination)", "AOR valid",
	"no ineligibility reason present (late payment/interest only, Medicare grievance, non-FL-regulated plan, etc.)",
	"Coder plan-type verification complete", "health plan notified of the dispute", "cost estimate sent to filing party",
}

func flCheckCfg() *ProgramConfig {
	c := &ProgramConfig{}
	c.Eligibility.FilingWindowMonths = 12
	c.Eligibility.Thresholds = []ThresholdRule{{ProviderType: "physician", MinCents: 50000}}
	return c
}

func flFacts(cfg *ProgramConfig, in eligibilityInput) progCheckFacts {
	e := &eligibilityFacts{in: in, missing: missingEligibilityInputs(cfg, in), invalid: invalidEligibilityInput(in), proofDoc: true}
	_, e.reasons, e.evidence = evalEligibilityAll(cfg, in)
	return progCheckFacts{elig: e, requesterEmail: true, requesterOrg: true, caseNumber: true, feePaid: true, planNotified: true}
}

func TestProgCheckDecideEligible(t *testing.T) {
	cfg := flCheckCfg()
	in := eligibilityInput{ProviderType: "physician", DisputedAmountCents: 286200, FinalDeterminationAt: "2026-11-30", FiledOn: "2026-12-22"}
	got := progCheckDecide(flItems, flFacts(cfg, in))
	for _, it := range flItems {
		d, seen := got[it]
		switch it {
		case "Coder plan-type verification complete":
			if seen {
				t.Errorf("%q has no rule and must stay with its owner", it)
			}
		case "cost estimate sent to filing party":
			if !seen || d.ok {
				t.Errorf("%q: no estimate e-mail sent, must stay open (%v)", it, d)
			}
		default:
			if !seen || !d.ok || d.why == "" {
				t.Errorf("%q should tick with a reason, got %+v", it, d)
			}
		}
	}
	if w := got[flItems[3]].why; !strings.Contains(w, "$2,862.00") || !strings.Contains(w, "$500.00") {
		t.Errorf("threshold reason should name both amounts: %q", w)
	}
}

func TestProgCheckDecideHolds(t *testing.T) {
	cfg := flCheckCfg()
	thr, win, aor, none := flItems[3], flItems[5], flItems[6], flItems[7]
	// Below threshold and late: neither ticks, nor "no ineligibility reason".
	f := flFacts(cfg, eligibilityInput{ProviderType: "physician", DisputedAmountCents: 100, FinalDeterminationAt: "2024-01-02", FiledOn: "2026-12-22"})
	got := progCheckDecide(flItems, f)
	for _, it := range []string{thr, win, none} {
		if got[it].ok {
			t.Errorf("%q must not tick on an ineligible dispute", it)
		}
	}
	// A TPA filing: the AOR is a person's call until it is ruled on.
	f = flFacts(cfg, eligibilityInput{ProviderType: "physician", DisputedAmountCents: 286200, FinalDeterminationAt: "2026-11-30"})
	f.elig.filedByRep = true
	if progCheckDecide(flItems, f)[aor].ok {
		t.Error("AOR must stay open on a representative's filing")
	}
	yes := true
	f.elig.in.AORValid = &yes
	if !progCheckDecide(flItems, f)[aor].ok {
		t.Error("AOR ruled valid should tick")
	}
	// Documents disagree: the engine's items wait for a person.
	f = flFacts(cfg, eligibilityInput{ProviderType: "physician", DisputedAmountCents: 286200, FinalDeterminationAt: "2026-11-30"})
	// An EOB read as one claim's amount ($1,684) on a $2,862 dispute: both clear $500, so nothing waits.
	f.elig.conflicts = map[string][]any{"disputed_amount_cents": {float64(168400)}}
	got = progCheckDecide(flItems, f)
	for _, it := range []string{thr, win, none} {
		if !got[it].ok {
			t.Errorf("%q should tick when the disputed amount in doubt still clears the threshold", it)
		}
	}
	// One that does not clear it: the threshold (and so "no reason") wait; the window is not in doubt.
	f.elig.conflicts = map[string][]any{"disputed_amount_cents": {float64(100)}}
	got = progCheckDecide(flItems, f)
	if got[thr].ok || got[none].ok || !got[win].ok {
		t.Errorf("amount doubt below threshold: threshold %v, no-reason %v, window %v", got[thr].ok, got[none].ok, got[win].ok)
	}
	// The determination date in doubt: the window waits.
	f.elig.conflicts = map[string][]any{"final_determination_at": {"2024-01-01"}}
	if progCheckDecide(flItems, f)[win].ok {
		t.Error("window must wait when a document disagrees on the determination date")
	}
	// An inferred provider type: the threshold waits.
	f.elig.conflicts, f.elig.inferred = nil, true
	if progCheckDecide(flItems, f)[thr].ok {
		t.Error("threshold must wait on an inferred provider type")
	}
	// Missing provider type: same.
	f = flFacts(cfg, eligibilityInput{DisputedAmountCents: 286200, FinalDeterminationAt: "2026-11-30"})
	if progCheckDecide(flItems, f)[thr].ok {
		t.Error("threshold must wait without a provider type")
	}
}

func TestCentsUSD(t *testing.T) {
	for c, want := range map[int64]string{0: "$0.00", 286200: "$2,862.00", 100000000: "$1,000,000.00", -5: "-$0.05"} {
		if got := centsUSD(c); got != want {
			t.Errorf("centsUSD(%d) = %s, want %s", c, got, want)
		}
	}
}
