package main

import (
	"testing"
	"time"
)

// 2026-11-30 end-to-end finding: the Dismissal's template names the PM for the first check and the Attorney for the
// approval. Since change log #14 the PM's QA checks are QA's, so QA checks it first; then it waits for the Attorney --
// but the Attorney's queue only ever listed the decision letter, so the Dismissal was in nobody's queue but the PM's.
func TestQAStepRole(t *testing.T) {
	for _, c := range []struct {
		qa, pre string
		preDone bool
		want    string
	}{
		{"ATTORNEY", "PM", false, "QA"},       // Dismissal, before its first check: QA's (the template's PM)
		{"ATTORNEY", "PM", true, "ATTORNEY"},  // Dismissal, checked: the Attorney approves
		{"QA", "ATTORNEY", false, "ATTORNEY"}, // decision letter: the Attorney checks first
		{"QA", "ATTORNEY", true, "QA"},        // then QA's final review
		{"PM", "", false, "QA"},               // an ordinary letter: QA (change log #14)
		{"", "", false, ""},
	} {
		if got := qaStepRole(c.qa, c.pre, c.preDone); got != c.want {
			t.Fatalf("qaStepRole(%q,%q,%v) = %q, want %q", c.qa, c.pre, c.preDone, got, c.want)
		}
	}
	if qaStepLabel("PM") != "QA" || qaStepLabel("ATTORNEY") != "the Attorney" {
		t.Fatalf("labels: %q %q", qaStepLabel("PM"), qaStepLabel("ATTORNEY"))
	}
}

func TestQAQueueShowsWhoseTurnItIs(t *testing.T) {
	att, qa := principal{Roles: []string{"ATTORNEY"}}, principal{Roles: []string{"QA"}}
	pm, both := principal{Roles: []string{"PM"}}, principal{Roles: []string{"ATTORNEY", "QA"}}
	if !qaQueueShows(att, "ATTORNEY") || qaQueueShows(att, "QA") {
		t.Fatal("the Attorney's queue holds exactly the drafts waiting for the Attorney (the checked Dismissal included)")
	}
	if qaQueueShows(qa, "ATTORNEY") || !qaQueueShows(qa, "QA") {
		t.Fatal("QA's queue leaves out what waits for the Attorney")
	}
	if !qaQueueShows(pm, "ATTORNEY") || !qaQueueShows(pm, "QA") || !qaQueueShows(both, "ATTORNEY") {
		t.Fatal("the PM (and a login with both roles) sees every pending draft")
	}
}

func TestDismissalQAStepOwnerFollowsTheFirstCheck(t *testing.T) {
	now := time.Now()
	f := wfBase()
	f.Act["PACKET_COMPLETE"] = wfAct{Body: `{"estimate_requested":true}`, At: now}
	f.HasSummary, f.HasElig, f.EligResult, f.HasEstimate = true, true, "ELIGIBLE", true
	f.Letter["acceptance"], f.Letter["estimate_cost"] = "SENT", "SENT"
	f.Act["ESTIMATE_PERMISSION"] = wfAct{Body: `{"granted":false}`, At: now}
	f.ReviewerSends = true
	f.LetterPreDone, f.QAPreRole = map[string]bool{}, map[string]string{"dismissal": "PM"}
	f.Letter["dismissal"] = "PENDING"
	if n := wfNext(buildWorkflowSteps(f)); n == nil || n.Key != "qa:dismissal" || n.Owner != "QA" {
		t.Fatalf("drafted, not yet checked: QA the Dismissal is QA's step, got %+v", n)
	}
	f.LetterPreDone["dismissal"] = true
	if n := wfNext(buildWorkflowSteps(f)); n == nil || n.Key != "qa:dismissal" || n.Owner != "Attorney" {
		t.Fatalf("checked by QA: the Attorney's approval is next, got %+v", n)
	}
}
