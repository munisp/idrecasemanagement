package main

import (
	"strings"
	"testing"
	"time"
)

// Client feedback 2026-12-19: the workflow choices a tenant can turn on (all off by default).

func fbFacts() wfFacts {
	return wfFacts{Internal: "Initial Review Pending", Dates: map[string]string{"packet_complete_at": "2026-12-01"},
		HasElig: true, EligResult: "ELIGIBLE", Act: map[string]wfAct{"PACKET_COMPLETE": {}},
		Letter: map[string]string{}, Generated: map[string]bool{}, GeneratedPassed: map[string]bool{}, AttorneyPassed: map[string]bool{}}
}

func stepOf(steps []wfStep, key string) (wfStep, bool) {
	for _, st := range steps {
		if st.Key == key {
			return st, true
		}
	}
	return wfStep{}, false
}

func order(steps []wfStep) string {
	var ks []string
	for _, st := range steps {
		ks = append(ks, st.Key)
	}
	return strings.Join(ks, ",")
}

func TestFeedbackDefaultsUnchanged(t *testing.T) {
	steps := buildWorkflowSteps(fbFacts())
	if _, ok := stepOf(steps, "elig_checklist"); ok {
		t.Error("no checklist step unless checklist_required")
	}
	if st, _ := stepOf(steps, "dispute_summary"); st.OwnerRoles[0] != "CODER" {
		t.Errorf("the Dispute Summary stays the Coder's by default, got %v", st.OwnerRoles)
	}
	if st, _ := stepOf(steps, "estimate_confirm"); st.OwnerRoles[0] != "CASE_MANAGER" {
		t.Errorf("the estimate question stays the Admin's by default, got %v", st.OwnerRoles)
	}
	if !strings.Contains(order(steps), "dispute_summary,estimate_confirm") {
		t.Errorf("default order changed: %s", order(steps))
	}
}

func TestFeedbackChecklistGate(t *testing.T) {
	f := fbFacts()
	f.Opts.ChecklistRequired, f.EligChecklistOpen = true, 2
	steps := buildWorkflowSteps(f)
	st, ok := stepOf(steps, "elig_checklist")
	if !ok || st.State != "next" {
		t.Fatalf("the open checklist is the next step: %+v", st)
	}
	if why := wfHardGate(f, steps, "summary"); why == "" {
		t.Error("the Dispute Summary must wait for the checklist")
	}
	f.EligChecklistOpen = 0
	steps = buildWorkflowSteps(f)
	if why := wfHardGate(f, steps, "summary"); why != "" {
		t.Errorf("checklist done: the summary may go on (%s)", why)
	}
	if why := wfHardGate(f, steps, "letter:acceptance"); why == "" {
		t.Error("nothing after the Dispute Summary before it is written")
	}
}

func TestFeedbackCoderWhenNeeded(t *testing.T) {
	f := fbFacts()
	f.Opts.CoderWhenNeeded = true
	if st, _ := stepOf(buildWorkflowSteps(f), "dispute_summary"); st.OwnerRoles[0] != "CASE_MANAGER" {
		t.Fatalf("the Admin writes the summary: %v", st.OwnerRoles)
	}
	// Medical only, no AOR doubt: no Coder at all.
	f.HasSummary, f.SummaryReviewType = true, "medical"
	f.Letter = map[string]string{"acceptance": "SENT", "plan_notification": "SENT"}
	f.Act["ESTIMATE_CONFIRMED"] = wfAct{Body: `{"requested":false}`}
	f.Act["PLAN_RESPONSE_RECEIVED"] = wfAct{}
	steps := buildWorkflowSteps(f)
	if _, ok := stepOf(steps, "summary_coder"); ok {
		t.Error("medical only: the Coder does not verify")
	}
	if _, ok := stepOf(steps, "coding_review"); ok {
		t.Error("medical only: no coding review")
	}
	if st, _ := stepOf(steps, "full_review"); st.OwnerRoles[0] != "NURSE_PHYSICIAN" {
		t.Errorf("medical only: the Nurse starts the review, got %v", st.OwnerRoles)
	}
	if st, ok := stepOf(steps, "clinical_review"); !ok || st.OwnerRoles[0] != "NURSE_PHYSICIAN" {
		t.Error("medical only: the clinical review is there")
	}
	// A coding review needed: the Coder verifies and reviews.
	f.SummaryReviewType, f.SummaryNeedsCoder = "both", true
	steps = buildWorkflowSteps(f)
	for _, k := range []string{"summary_coder", "coding_review", "clinical_review"} {
		if _, ok := stepOf(steps, k); !ok {
			t.Errorf("both reviews: %s is a step", k)
		}
	}
}

func TestFeedbackAORMissingGoesToTheAttorney(t *testing.T) {
	f := fbFacts()
	f.HasSummary, f.SummaryAORMissing, f.SummaryAt = true, true, time.Now().Add(-time.Hour)
	st, ok := stepOf(buildWorkflowSteps(f), "summary_aor")
	if !ok || st.OwnerRoles[0] != "ATTORNEY" || st.State != "next" {
		t.Fatalf("the Attorney rules on a missing AOR next: %+v", st)
	}
	f.AORConfirmedAt, f.AORConfirmedValid = time.Now(), false
	if st, ok := stepOf(buildWorkflowSteps(f), "summary_aor_revised"); !ok || st.State != "next" {
		t.Fatalf("an invalid AOR asks for a revised one: %+v", st)
	}
}

func TestFeedbackEstimateByCoderAndSummaryAfter(t *testing.T) {
	f := fbFacts()
	f.Opts.EstimateByCoder, f.Opts.SummaryAfterEstimate = true, true
	f.Act["ESTIMATE_CONFIRMED"] = wfAct{Body: `{"requested":true}`}
	steps := buildWorkflowSteps(f)
	for _, k := range []string{"estimate_confirm", "estimate", "letter:estimate_cost"} {
		if st, _ := stepOf(steps, k); st.OwnerRoles[0] != "CODER" {
			t.Errorf("%s is the Coder's: %v", k, st.OwnerRoles)
		}
	}
	if !strings.Contains(order(steps), "estimate_confirm,estimate,dispute_summary") {
		t.Errorf("the summary follows the estimate: %s", order(steps))
	}
	// No estimate: straight to the summary.
	f.Act["ESTIMATE_CONFIRMED"] = wfAct{Body: `{"requested":false}`}
	if !strings.Contains(order(buildWorkflowSteps(f)), "estimate_confirm,dispute_summary,letter:acceptance") {
		t.Errorf("no estimate: the summary comes next: %s", order(buildWorkflowSteps(f)))
	}
}

func TestFeedbackNurseFinalizes(t *testing.T) {
	f := fbFacts()
	f.HasSummary = true
	f.Letter = map[string]string{"acceptance": "SENT", "plan_notification": "SENT"}
	f.Act["ESTIMATE_CONFIRMED"] = wfAct{Body: `{"requested":false}`}
	f.Act["PLAN_RESPONSE_RECEIVED"] = wfAct{}
	f.Act["CODING_REVIEW_COMPLETE"] = wfAct{Body: `{"clinical_requested":true,"review_scenario":"med_nec"}`}
	if st, _ := stepOf(buildWorkflowSteps(f), "attorney_review"); st.OwnerRoles[0] != "ATTORNEY" {
		t.Fatalf("by default the Attorney approves: %v", st.OwnerRoles)
	}
	f.Opts.NurseFinalizes = true
	if st, _ := stepOf(buildWorkflowSteps(f), "attorney_review"); st.OwnerRoles[0] != "NURSE_PHYSICIAN" {
		t.Fatalf("nurse_finalizes: the Nurse Reviewer finalizes: %v", st.OwnerRoles)
	}
	// A coding-only case keeps the Attorney.
	f.Act["CODING_REVIEW_COMPLETE"] = wfAct{Body: `{"clinical_requested":false,"review_scenario":"coding"}`}
	if st, _ := stepOf(buildWorkflowSteps(f), "attorney_review"); st.OwnerRoles[0] != "ATTORNEY" {
		t.Fatalf("coding only: the Attorney still approves: %v", st.OwnerRoles)
	}
}

func TestFeedbackSummaryHelpers(t *testing.T) {
	if summaryNeedsCoder("medical", false) || !summaryNeedsCoder("medical", true) || !summaryNeedsCoder("coding", false) || !summaryNeedsCoder("both", false) {
		t.Error("the Coder joins for an AOR doubt or a coding review only")
	}
	info, bad := cleanCaseInfo(map[string]any{"health_plan": " Sunshine Health ", "amount_cents": float64(3500000), "claims": float64(3),
		"network": "out_of_network", "verified": map[string]any{"network": true, "bogus": true}})
	if bad != "" || info["health_plan"] != "Sunshine Health" || info["claims"] != 3 || info["network"] != "out_of_network" {
		t.Fatalf("cleanCaseInfo: %v %s", info, bad)
	}
	if v := info["verified"].(map[string]bool); !v["network"] || v["bogus"] {
		t.Errorf("only known fields can be verified: %v", v)
	}
	if _, bad := cleanCaseInfo(map[string]any{"network": "sideways"}); bad == "" {
		t.Error("an unknown network status is refused")
	}
}

func TestFeedbackEstimateSuggestion(t *testing.T) {
	c := feeEstimateConfig{Method: "per_claim", PerClaimCents: 10000, ReviewTypeCents: map[string]int64{"medical": 150000}}
	if fee, _, ok := c.suggest(3, 0, "medical"); !ok || fee != 150000 {
		t.Errorf("the review type's fee wins: %d", fee)
	}
	if fee, _, ok := c.suggest(3, 0, "coding"); !ok || fee != 30000 {
		t.Errorf("no figure for the type: the calculator (even when not shown at filing): %d", fee)
	}
	if p := (&feeEstimateConfig{ReviewTypeCents: map[string]int64{"dental": 1}}).problems(); len(p) == 0 {
		t.Error("an unknown review type is refused")
	}
}

func TestFeedbackDefaultAwardRecommendation(t *testing.T) {
	if !recommendableOutcomes["DEFAULT_AWARD"] || reportOutcomeFor("DEFAULT_AWARD") != "OVERTURNED" || reportOutcomeFor("UPHELD") != "UPHELD" {
		t.Error("a Default Award is recommended, and reported as overturned")
	}
	if !recommendedDefaultAward(map[string]any{"review_recommendation": map[string]any{"outcome": "DEFAULT_AWARD"}}) ||
		recommendedDefaultAward(map[string]any{}) {
		t.Error("recommendedDefaultAward reads the case's recommendation")
	}
}

func TestFeedbackLetterLinkNotice(t *testing.T) {
	n := letterLinkNotice("Acceptance letter", "FL26-1", "https://idre.example/app.html#/tpa")
	if !strings.Contains(n, "FL26-1") || !strings.Contains(n, "https://idre.example/app.html#/tpa") || strings.Contains(n, "{") {
		t.Errorf("notice: %s", n)
	}
	if linkLetterTemplates["final_order"] || !linkLetterTemplates["acceptance"] {
		t.Error("only the parties' stage letters go as links (the Final Order package goes to AHCA)")
	}
}

// A medical-only dispute has no Coder: the Nurse Reviewer must be able to record that the review has started, and the
// step must not come back once the case moves on from "Review In Progress" (found end to end on dev, 2026-12-19).
func TestFeedbackMedicalOnlyFullReview(t *testing.T) {
	f := fbFacts()
	f.Opts.CoderWhenNeeded = true
	f.HasSummary, f.SummaryReviewType = true, "medical"
	f.Letter = map[string]string{"acceptance": "SENT", "plan_notification": "SENT"}
	f.Act["ESTIMATE_CONFIRMED"] = wfAct{Body: `{"requested":false}`}
	f.Act["PLAN_RESPONSE_RECEIVED"] = wfAct{}
	st, _ := stepOf(buildWorkflowSteps(f), "full_review")
	if st.State != "next" {
		t.Fatalf("starting the review is next: %+v", st)
	}
	for _, role := range st.OwnerRoles {
		if !contains(signalRoleFloors["FULL_REVIEW_INITIATED"], role) {
			t.Errorf("%s owns the step but may not record it", role)
		}
	}
	f.Act["CLINICAL_REVIEW_COMPLETE"] = wfAct{}
	f.Internal = "QA Final Determination"
	if st, _ := stepOf(buildWorkflowSteps(f), "full_review"); st.State != "done" {
		t.Errorf("the clinical review is done, so the review had started: %+v", st)
	}
}

// Every role that owns a "signal:" step may send that signal, whatever the tenant's settings.
func TestSignalStepOwnersMaySignal(t *testing.T) {
	for _, medical := range []string{"medical", "coding", "both"} {
		for _, on := range []bool{false, true} {
			f := fbFacts()
			f.HasSummary, f.SummaryReviewType = true, medical
			f.Opts = wfOpts{CoderWhenNeeded: on, EstimateByCoder: on, NurseFinalizes: on, SummaryAfterEstimate: on}
			for _, st := range buildWorkflowSteps(f) {
				sig, ok := strings.CutPrefix(st.Action, "signal:")
				floor := signalRoleFloors[sig]
				if !ok || floor == nil {
					continue
				}
				for _, role := range st.OwnerRoles {
					if !contains(floor, role) {
						t.Errorf("%s (%s review, settings %v): %s owns the step but may not send %s", st.Key, medical, on, role, sig)
					}
				}
			}
		}
	}
}

// The case workflow waits for a coding review: on a medical-only dispute it is told there is none, and only then.
func TestFeedbackNoCodingReview(t *testing.T) {
	f := fbFacts()
	f.Opts.CoderWhenNeeded, f.SummaryReviewType = true, "medical"
	if !wfNoCodingReview(f, "CLINICAL_REVIEW_COMPLETE") {
		t.Error("medical only: the workflow must be told there is no coding review")
	}
	if wfNoCodingReview(f, "FULL_REVIEW_INITIATED") {
		t.Error("only when the clinical review is complete")
	}
	f.SummaryReviewType = "both"
	if wfNoCodingReview(f, "CLINICAL_REVIEW_COMPLETE") {
		t.Error("both reviews: the Coder's own review is waited for")
	}
	f.SummaryReviewType, f.Opts.CoderWhenNeeded = "medical", false
	if wfNoCodingReview(f, "CLINICAL_REVIEW_COMPLETE") {
		t.Error("setting off: the Coder still reviews")
	}
}

func TestFeedbackSummaryAtReview(t *testing.T) {
	f := fbFacts()
	f.Opts = wfOpts{ChecklistRequired: true, CoderWhenNeeded: true, EstimateByCoder: true, NurseFinalizes: true, SummaryAfterEstimate: true, SummaryAtReview: true}
	f.Act["ESTIMATE_CONFIRMED"] = wfAct{Body: `{"requested":true}`}
	steps := buildWorkflowSteps(f)
	if !strings.Contains(order(steps), "estimate_confirm,case_info,estimate,") {
		t.Fatalf("the review needed is recorded before the estimate: %s", order(steps))
	}
	if st, _ := stepOf(steps, "case_info"); st.State != "next" || st.OwnerRoles[0] != "CASE_MANAGER" {
		t.Fatalf("the Admin records the case information next: %+v", st)
	}
	if !strings.Contains(order(steps), "full_review,dispute_summary,coding_review") {
		t.Fatalf("the summary is written at the review: %s", order(steps))
	}
	if st, _ := stepOf(steps, "dispute_summary"); st.OwnerRoles[0] != "CODER" {
		t.Errorf("the Coder writes it: %v", st.OwnerRoles)
	}
	if wfHardGate(f, steps, "estimate") == "" {
		t.Error("the estimate waits for the case information")
	}
	// Step 12 of the client's 17-step list with a cost estimate.
	f.SummaryReviewType, f.SummaryNeedsCoder = "both", true
	for _, d := range buildDocSteps(f, buildWorkflowSteps(f)).Steps {
		if contains(d.Keys, "dispute_summary") && d.N != 12 {
			t.Errorf("the summary sits at step 12, got %d (%s)", d.N, d.Title)
		}
	}
	f.SummaryCoderVerified, f.HasEstimate = true, true
	f.Letter = map[string]string{"estimate_cost": "SENT", "acceptance": "SENT", "plan_notification": "SENT"}
	f.Act["ESTIMATE_PERMISSION"], f.Act["PLAN_RESPONSE_RECEIVED"], f.Act["FULL_REVIEW_INITIATED"] = wfAct{Body: `{"granted":true}`}, wfAct{}, wfAct{}
	steps = buildWorkflowSteps(f)
	if st, _ := stepOf(steps, "dispute_summary"); st.State != "next" {
		t.Errorf("the summary is next once the review has started: %s", order(steps))
	}
	if wfHardGate(f, steps, "signal:CODING_REVIEW_COMPLETE") == "" {
		t.Error("the coding review can't be completed without the summary")
	}
	// Medical only: no Coder, so the Nurse Reviewer writes it.
	f.SummaryReviewType, f.SummaryNeedsCoder = "medical", false
	steps = buildWorkflowSteps(f)
	for _, k := range []string{"full_review", "dispute_summary"} {
		if st, _ := stepOf(steps, k); st.OwnerRoles[0] != "NURSE_PHYSICIAN" {
			t.Errorf("medical only: %s is the Nurse Reviewer's, got %v", k, st.OwnerRoles)
		}
	}
	// A case whose summary was written before the setting was turned on is not asked again.
	f.HasSummary, f.SummaryReviewType = true, ""
	steps = buildWorkflowSteps(f)
	for _, k := range []string{"case_info", "dispute_summary"} {
		if st, _ := stepOf(steps, k); st.State != "done" {
			t.Errorf("%s stays done on an older case: %s", k, st.State)
		}
	}
	// On its own the setting changes nothing.
	f = fbFacts()
	f.Opts.SummaryAtReview = true
	if !strings.Contains(order(buildWorkflowSteps(f)), "dispute_summary,estimate_confirm") {
		t.Errorf("without coder_when_needed the order is unchanged: %s", order(buildWorkflowSteps(f)))
	}
}
