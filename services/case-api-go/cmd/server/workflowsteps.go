// Author: Patrick Munis at newwave
// workflowsteps.go — the SOP as an ordered list of steps on a case.
//
// A programmed case moves through the stages of the program's SOP one step
// at a time. This file answers two questions from the case's own record:
//
//   - What are the steps, which are done, and which ONE is next?
//   - May this person take this action now? Only the next step can be acted
//     on, and only by the role that owns it (or an admin).
//
// The steps are derived, not stored: every fact used here is something the
// case already records (status, dates, eligibility reviews, the signals on
// its timeline, letters sent, invoices). So the list is right for cases that
// were already in flight, and nothing can drift out of step with the case.
//
// Not everything is a step. Things that can happen at any point -- an RFI, a
// withdrawal request, a plan opt-out, a reminder, a dismissal, a correction
// to an eligibility finding before its letter goes out -- stay available
// throughout, under their own role gates.
package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

type wfStep struct {
	Key        string   `json:"key"`
	Label      string   `json:"label"`
	Owner      string   `json:"owner"`       // who does it, in words
	OwnerRoles []string `json:"owner_roles"` // the roles behind that
	Action     string   `json:"action"`      // signal:X | letter:X | qa:X | eligibility | summary | aor_confirm | invoice | settle | ""
	State      string   `json:"state"`       // done | skipped | next | upcoming
	Hint       string   `json:"hint,omitempty"`
	CanAct     bool     `json:"can_act"` // the caller owns this step (or is an admin) AND it is next
}

type wfAct struct {
	Body string
	At   time.Time
}

// wfFacts is everything buildWorkflowSteps needs, read once from the case.
type wfFacts struct {
	Status, Internal string
	Dates            map[string]string
	HasSummary       bool
	HasEstimate      bool
	BilledParties    map[string]bool // parties with a review invoice (not the initial fee or a late fee)
	HasElig          bool
	EligResult       string
	EligAt           time.Time
	AORConfirmedAt   time.Time
	Act              map[string]wfAct  // latest timeline entry per type (signals)
	Letter           map[string]string // template -> status of its latest draft
	LetterPreDone    map[string]bool   // template -> its latest draft's first check (qa_pre_role) is done
	QAPreRole        map[string]string // template -> the role that checks it before its QA role approves (program config)
	HasOutcome       bool              // the Admin recorded the outcome and party billed
	ReviewerSends    bool              // an approved draft goes back to its drafter to send
	ReviewInvoice    bool              // an invoice other than the initial fee exists
	OpenInvoices     int
	ReportSaved      bool            // the decision report has been saved
	ReportGap        string          // what the decision letter still needs from the saved report ("" = ready)
	Generated        map[string]bool // generated letter (lettergen template) -> a draft not rejected in QA
	GeneratedPassed  map[string]bool // generated letter -> its latest draft passed QA (approved or sent)
	AttorneyPassed   map[string]bool // generated letter -> its latest draft passed the Attorney's check (or QA itself)
	CopyRequested    bool            // a party asked for the Final Order Rationale Copy (change log 2026-11-25 #19)
	Reviewers        []wfReviewer    // further reviewers named on the case (SOP step 10, review_team.go)
	// Client feedback 2026-12-19: the tenant's choices (features.go, all off by default) and what they read.
	Opts                 wfOpts
	SummaryReviewType    string // coding | medical | both, as the Dispute Summary records it
	SummaryNeedsCoder    bool   // the Admin's Dispute Summary asks for the Coder (a missing AOR or a coding review)
	SummaryCoderVerified bool   // the Coder verified the Dispute Summary
	SummaryAORMissing    bool   // the Dispute Summary records the AOR as missing (the Attorney rules on it)
	SummaryAt            time.Time
	AORConfirmedValid    bool
	DefaultRecommended   bool // a reviewer recommended a Default Award (client feedback 2026-12-19 #8)
}

// wfOpts: the workflow choices a tenant makes (client feedback 2026-12-19).
type wfOpts struct {
	ChecklistRequired    bool `json:"checklist_required"`     // the Eligibility checklist and the Dispute Summary must be done before the case goes on
	CoderWhenNeeded      bool `json:"coder_when_needed"`      // the Admin writes the Dispute Summary; the Coder joins for a missing AOR or a coding review
	EstimateByCoder      bool `json:"estimate_by_coder"`      // the Coder confirms, prepares and revises the cost estimate
	NurseFinalizes       bool `json:"nurse_finalizes"`        // the Nurse Reviewer's approval finalizes a medical-necessity decision letter
	SummaryAtReview      bool `json:"summary_at_review"`      // the Admin records the case information early; the Coder writes the summary at the review (with coder_when_needed)
	SummaryAfterEstimate bool `json:"summary_after_estimate"` // the cost-estimate question comes before the Dispute Summary
}

// wfClinical: the case's review includes a medical-necessity review -- the Coder asked for it, or the Dispute
// Summary says so.
func wfClinical(f wfFacts) bool {
	return wfFlag(f, "CODING_REVIEW_COMPLETE", "clinical_requested") || f.SummaryReviewType == "medical" || f.SummaryReviewType == "both"
}

// wfMedicalOnly: the dispute has a medical-necessity review and no coding review (client feedback 2026-12-19 #2).
func wfMedicalOnly(f wfFacts) bool {
	return f.Opts.CoderWhenNeeded && f.SummaryReviewType == "medical"
}

// summaryAtReview: the Dispute Summary is written at the review, SOP step 12 (client feedback 2026-12-19 #5). It
// builds on the Admin's early record of the case information, so it only applies with coder_when_needed.
func (o wfOpts) summaryAtReview() bool { return o.SummaryAtReview && o.CoderWhenNeeded }

// wfNoCodingReview: completing this event ends the reviews of a medical-only dispute. The case workflow waits for the
// coding review before the clinical one, so it must be told there is none -- it stayed at "Review In Progress" to the
// end otherwise (found end to end on dev, 2026-12-19).
func wfNoCodingReview(f wfFacts, signal string) bool {
	_, coded := f.Act["CODING_REVIEW_COMPLETE"]
	return signal == "CLINICAL_REVIEW_COMPLETE" && wfMedicalOnly(f) && !coded
}

var wfOwnerLabels = map[string]string{
	"CASE_MANAGER": "Admin", "PM": "PM", "QA": "QA", "CODER": "Coder", "NURSE_PHYSICIAN": "Nurse Reviewer",
	"ATTORNEY": "Attorney", "FINANCE": "Finance",
}

// wfClosedStatuses: Internal Statuses at which nothing further is due.
var wfClosedStatuses = map[string]bool{
	"Provider Closure Letter Issued": true, "Ineligible": true, "Dismissed": true, "Withdrawn": true,
	"Provider - Withdrawal": true, "Plan Opt-Out": true, "Invoice Paid": true, "Decided - Invoice Paid": true,
	"Closed-Refunded": true,
}

// wfStatusReached: for cases that got where they are before the steps were
// tracked, the Internal Status says how far along they are.
var wfStatusReached = map[string]string{
	"Initial Review Pending":            "packet",
	"Provider Acceptance Letter Issued": "qa:acceptance",
	"Plan Notification Packet Issued":   "qa:plan_notification",
	"Review In Progress":                "plan_response",
	"Plan - No Response":                "plan_response",
	// The reviews are done by then; the decision letter's own steps (drafted, the Attorney's check, QA) are read from
	// its record -- a letter sent back by QA goes round them again (change log #14 / #24d).
	"QA Final Determination":   "coding_review",
	"Determination Sent to FL": "qa:final_order",
	"Final Order Issued":       "final_order_issued",
}

// buildWorkflowSteps is the pure core: facts in, ordered steps out, with at
// most one step in state "next".
func buildWorkflowSteps(f wfFacts) []wfStep {
	var steps []wfStep
	done := map[string]bool{}
	// Steps whose evidence may come early: the decision report and its letters
	// can be saved and generated at any point (the Attorney and the Coder
	// write their parts during their own steps), so their being done says
	// nothing about how far the case has got.
	early := map[string]bool{}
	add := func(key, label, role, action string, isDone bool, hint string) {
		// An email that reads as its letter (mail_letter.go) waits for that letter: while the letter sits in QA, the
		// step is QA's -- not "Draft it" again, which could only say the letter is waiting (2026-12-29).
		if mk := strings.TrimPrefix(action, "letter:"); mk != action && !isDone {
			for _, lk := range letterTextKeys(mk) {
				if f.Generated[lk] && !f.GeneratedPassed[lk] {
					name := mailLetterNames[mk]
					if name == "" {
						name = "letter"
					}
					label, role, action = "Approve the "+name+" in QA", "QA", "qa:"+lk
					hint = "The letter was made and waits in the QA gate. Once it is approved, draft the email: it reads as the letter and links it."
					break
				}
			}
		}
		steps = append(steps, wfStep{Key: key, Label: label, Owner: wfOwnerLabels[role], OwnerRoles: []string{role},
			Action: action, Hint: hint})
		done[key] = isDone
	}
	has := func(typ string) bool { _, ok := f.Act[typ]; return ok }
	flag := func(typ, field string) bool { // `"field":true` in the signal's recorded data
		return strings.Contains(strings.ReplaceAll(f.Act[typ].Body, " ", ""), `"`+field+`":true`)
	}
	// A letter is two steps: its owner drafts it, then the QA role approves
	// it, which is what sends it.
	letter := func(tpl, label, drafter, qaRole string) bool {
		if qaRole == "PM" { // change log #14: QA reviews the letters (the PM oversees, no longer approves)
			qaRole = "QA"
		}
		st := f.Letter[tpl]
		sent := st == "SENT"
		// A template with a first check (the Dismissal: QA checks, then the Attorney approves): the QA step is whoever's
		// turn it is, so the case doesn't tell the Attorney to act on a draft QA hasn't checked yet.
		if pre := f.QAPreRole[tpl]; pre != "" && st == "PENDING" && !f.LetterPreDone[tpl] {
			qaRole = qaStepRole(qaRole, pre, false)
		}
		add("letter:"+tpl, "Draft the "+label, drafter, "letter:"+tpl, sent || st == "PENDING" || st == "APPROVED",
			"Compose it in Correspondence; it is held for QA, not sent.")
		if f.ReviewerSends {
			add("qa:"+tpl, "QA the "+label, qaRole, "qa:"+tpl, sent || st == "APPROVED",
				"Check the parties, the analysis, the letter and the links; correct anything wrong.")
			add("send:"+tpl, "Send the "+label, drafter, "send:"+tpl, sent,
				"Enter the addresses and send. The send is logged and the dates are set.")
			return sent
		}
		add("qa:"+tpl, "QA and send the "+label, qaRole, "qa:"+tpl, sent, "Approve it in the QA gate; approval sends it.")
		return sent
	}
	// The review invoice's letter, for each party it bills: the health plan, the provider, or both when the cost is
	// split. The step used to ask for the health plan's always, so a case billing the provider could never pass it
	// (its letter can't be generated without an invoice to the plan). Before any invoice, the health plan's.
	invoiceLetters := func() {
		billed := f.BilledParties
		if len(billed) == 0 {
			billed = map[string]bool{"HEALTH_PLAN": true}
		}
		if billed["HEALTH_PLAN"] {
			add("report_plan_invoice", "Generate the health plan invoice", "CASE_MANAGER", "report:invoice_health_plan",
				f.Generated["invoice_health_plan"], "")
		}
		if billed["PROVIDER"] {
			add("report_provider_invoice", "Generate the provider invoice", "CASE_MANAGER", "report:invoice_provider",
				f.Generated["invoice_provider"], "")
		}
	}

	// The generated documents pass QA before the Final Order package that carries them (2026-11-26): the package
	// refuses documents still waiting for QA, so without these steps the list pointed the Admin at a step they
	// could not do. One QA step per document generated from the steps at and after from.
	qaGenerated := func(from int) {
		n := len(steps)
		for i := from; i < n; i++ {
			a := steps[i].Action
			if !strings.HasPrefix(a, "report:") || a == "report:save" {
				continue
			}
			tpl := strings.TrimPrefix(a, "report:")
			add("qa:"+tpl, "QA the "+strings.TrimPrefix(steps[i].Label, "Generate the "), "QA", "qa:"+tpl, f.GeneratedPassed[tpl],
				"Approve it in the QA gate; the Final Order package carries only documents that passed QA.")
			early["qa:"+tpl] = true
		}
	}
	// The Final Order Rationale Copy goes to the parties only when one asks for it (change log 2026-11-25 #19): an
	// optional last step, listed once requested on the case (details.final_order_copy_requested) or once begun.
	finalOrderCopy := func() {
		if f.CopyRequested || f.Letter["final_order_rationale_copy"] != "" {
			letter("final_order_rationale_copy", "Final Order Rationale Copy (requested)", "CASE_MANAGER", "PM")
		}
	}
	add("fee", "Initial fee paid", "FINANCE", "settle", f.Status != "AWAITING_PAYMENT",
		"The filer pays by card, or Finance records a check/ACH against the invoice.")
	add("packet", "Confirm the filing packet is complete", "CASE_MANAGER", "signal:PACKET_COMPLETE",
		f.Dates["packet_complete_at"] != "" || has("PACKET_COMPLETE"), "Payment and documents have both arrived.")

	withdrawn := has("PROVIDER_WITHDRAW")
	closing := false // the remaining steps end the case
	switch {
	case withdrawn:
		// handled below, after whatever was already done
	case f.HasElig && f.EligResult == "HOLD_AOR":
		add("eligibility", "Eligibility review", "CASE_MANAGER", "eligibility", true, "On hold: the AOR was recorded as invalid.")
		add("aor_confirm", "Confirm the AOR is invalid", "ATTORNEY", "aor_confirm", f.AORConfirmedAt.After(f.EligAt), "")
		add("aor_revised", "Record the revised AOR", "CASE_MANAGER", "signal:AOR_REVISED", f.Act["AOR_REVISED"].At.After(f.EligAt),
			"Ask the filer for a revised AOR; record it when it arrives.")
		add("eligibility_again", "Run the eligibility review again", "CASE_MANAGER", "eligibility", false, "")
		closing = true // nothing after this is known until the new review
	default:
		add("eligibility", "Eligibility review", "CASE_MANAGER", "eligibility", f.HasElig, "Complete the Eligibility Checklist.")
	}

	estimate := wfEstimateRequested(f)
	switch {
	case withdrawn || closing:
	case f.HasElig && f.EligResult == "INELIGIBLE":
		if f.Letter["dismissal"] == "SENT" || f.Letter["dismissal"] == "PENDING" {
			letter("dismissal", "Dismissal letter", "CASE_MANAGER", "ATTORNEY")
		} else {
			letter("ineligible", "Ineligible Dispute letter", "CASE_MANAGER", "PM")
		}
		closing = true
	default:
		opt := f.Opts
		// The Eligibility checklist step was removed (2026-12-22): the case follows its steps, and the checklist only
		// repeated them. The Dispute Summary / case information gate below still applies with checklist_required.
		// The Dispute Summary follows the eligibility review, and is only owed on a dispute that is going forward.
		// By default it is the Coder's; with "coder when needed" the Admin writes it and the Coder joins only for a
		// missing AOR or a coding review (client feedback 2026-12-19 #2), checking what the Admin recorded.
		summarySteps := func() {
			owner, hint := "CODER", "Verify the plan type from the plan's letterhead, and the case details."
			if opt.CoderWhenNeeded {
				owner, hint = "CASE_MANAGER", "Case details are filled in from the filing; say which review is needed, and whether the Coder is needed."
			}
			recorded, verify := f.HasSummary, "Verify the Dispute Summary (Coder)"
			if opt.summaryAtReview() {
				// A case whose summary was written before the setting was turned on has its information recorded.
				recorded, verify = f.SummaryReviewType != "" || f.HasSummary, "Verify the case information (Coder)"
				add("case_info", "Record the case information and the review needed", owner, "summary_info", recorded,
					"Filled in from the filing; say which review is needed, and whether the AOR may be missing. The summary itself is written at the review.")
			} else {
				add("dispute_summary", "Complete the Dispute Summary", owner, "summary", recorded, hint)
			}
			if opt.CoderWhenNeeded && recorded && f.SummaryNeedsCoder {
				add("summary_coder", verify, "CODER", "summary_verify", f.SummaryCoderVerified,
					"The Admin asked for the Coder: check the case details and the review needed, and flag a missing AOR.")
			}
			// A missing AOR found in the Dispute Summary goes to the Attorney (client feedback 2026-12-19 #2).
			if f.SummaryAORMissing {
				ruled := !f.AORConfirmedAt.IsZero() && f.AORConfirmedAt.After(f.SummaryAt)
				add("summary_aor", "Rule on the missing AOR", "ATTORNEY", "aor_confirm", ruled,
					"The Dispute Summary records the AOR as missing.")
				if ruled && !f.AORConfirmedValid {
					add("summary_aor_revised", "Record the revised AOR", "CASE_MANAGER", "signal:AOR_REVISED",
						f.Act["AOR_REVISED"].At.After(f.AORConfirmedAt), "Ask the filer for a revised AOR; record it when it arrives.")
				}
			}
		}
		if !opt.SummaryAfterEstimate {
			summarySteps()
		}
		// Whether the filer asked for a cost estimate decides the path (with an estimate: estimate, permission,
		// then the plan's notice; without: the acceptance and the plan's notice together, by day 13). A case whose
		// acceptance letter was drafted before this step existed has been past it. With "estimate by the Coder"
		// (client feedback 2026-12-19 #3) the Coder confirms, prepares and drafts it; QA sends revisions back to them.
		estOwner := "CASE_MANAGER"
		if opt.EstimateByCoder {
			estOwner = "CODER"
		}
		add("estimate_confirm", "Confirm if Cost Estimate requested", estOwner, "signal:ESTIMATE_CONFIRMED",
			has("ESTIMATE_CONFIRMED") || f.Letter["acceptance"] != "", "The filing packet's “estimate requested” box.")
		steps[len(steps)-1].OwnerRoles = []string{estOwner, "PM"}
		// Written at the review: its early part says which review is needed, which the estimate is worked out from.
		infoFirst := opt.SummaryAfterEstimate && opt.summaryAtReview()
		if infoFirst {
			summarySteps()
		}
		if !estimate {
			if opt.SummaryAfterEstimate && !infoFirst {
				summarySteps() // no estimate: straight on to the Dispute Summary
			}
			letter("acceptance", "Acceptance letter", "CASE_MANAGER", "PM")
		}
		if estimate {
			add("estimate", "Prepare the full review cost estimate", estOwner, "estimate", f.HasEstimate,
				"Pick the figure from the Estimated Cost Matrix (the suggested figure is filled in when the tenant set one).")
			if opt.SummaryAfterEstimate && !infoFirst {
				summarySteps()
			}
			// Change log 2026-11-25 #13: the Cost Estimate, then the acceptance -- both drafted, both through QA, and
			// sent together (estimate first) once the second has passed. Approving the first holds it for the second.
			estimatePair(f, add, estOwner)
			add("permission", "Record the provider's permission to proceed", "CASE_MANAGER", "signal:ESTIMATE_PERMISSION",
				has("ESTIMATE_PERMISSION"), "15 calendar days; call and reply-all on day 13.")
			if has("ESTIMATE_PERMISSION") && !flag("ESTIMATE_PERMISSION", "granted") {
				letter("dismissal", "Dismissal letter", "CASE_MANAGER", "ATTORNEY")
				closing = true
			}
		}
	}
	optedOut := wfOptedOut(f)
	if !withdrawn && !closing {
		letter("plan_notification", "Health Plan Notification", "CASE_MANAGER", "PM")
		add("plan_response", "Record the health plan's response", "CASE_MANAGER", "signal:PLAN_RESPONSE_RECEIVED",
			has("PLAN_RESPONSE_RECEIVED") || f.Dates["date_plan_responded"] != "" || f.Internal == "Plan - No Response" ||
				f.Dates["plan_no_response_at"] != "" || optedOut,
			"15 calendar days from the notification. No response by day 15 becomes a default determination.")
		if optedOut {
			// The plan opted out with its supporting documentation: the Opt-Out Determination Letter closes the case.
			letter("plan_opt_out", "Opt-Out Determination Letter", "CASE_MANAGER", "PM")
			closing = true
		}
	}
	// Default (SOP 7): the plan's 15 days ran out with no response. The determination is a default for the provider --
	// no Coder, Nurse or Attorney review -- and goes to AHCA like any determination: the Default Determination,
	// its cover letter and the default invoice, as the Final Order package.
	if !withdrawn && !closing && wfDefaulted(f) {
		add("invoice", "Create the default invoice", "PM", "invoice", f.ReviewInvoice, "The health plan is billed: a default.")
		reportFrom := len(steps)
		add("report_default", "Generate the Default Determination", "CASE_MANAGER", "report:default_determination",
			f.Generated["default_determination"], "The plan did not respond within its 15 days: a default determination for the provider.")
		add("report_cover_letter", "Generate the cover letter", "CASE_MANAGER", "report:cover_letter_final_notice",
			f.Generated["cover_letter_final_notice"], "")
		invoiceLetters()
		for i := reportFrom; i < len(steps); i++ {
			early[steps[i].Key] = true
			steps[i].OwnerRoles = []string{"CASE_MANAGER", "PM"}
		}
		qaGenerated(reportFrom)
		letter("final_order", "Final Order package to AHCA", "CASE_MANAGER", "PM")
		// Change log 2026-11-25 #20: the outcome and party billed close the Final Order package step.
		add("outcome", "Record the outcome and party billed", "CASE_MANAGER", "outcome", f.HasOutcome,
			"Default Award, the health plan billed.")
		add("final_order_issued", "Record AHCA's Final Order", "CASE_MANAGER", "signal:FINAL_ORDER_ISSUED",
			has("FINAL_ORDER_ISSUED") || f.Dates["date_final_order_sent"] != "", "")
		add("payment", "Review costs paid", "FINANCE", "settle",
			f.Internal == "Invoice Paid" || f.Internal == "Decided - Invoice Paid" || (f.ReviewInvoice && f.OpenInvoices == 0),
			"The case closes when the invoices are paid.")
		finalOrderCopy()
		closing = true
	}
	if !withdrawn && !closing {
		// Client feedback 2026-12-19 #2: with "coder when needed", a medical-only dispute (as the Dispute Summary says)
		// has no coding review: the Nurse Reviewer starts and does the review.
		medicalOnly := wfMedicalOnly(f)
		fullReviewOwner := "CODER"
		if medicalOnly {
			fullReviewOwner = "NURSE_PHYSICIAN"
		}
		// SOP step 7 (2026-11-26): the Coder records that the full review has started, once the plan's packet is in.
		add("full_review", "Record that the full review has started", fullReviewOwner, "signal:FULL_REVIEW_INITIATED",
			has("FULL_REVIEW_INITIATED") || has("CODING_REVIEW_COMPLETE") || has("CLINICAL_REVIEW_COMPLETE") || f.Dates["coding_review_started_at"] != "" ||
				f.Internal == "Review In Progress", // a case already in review before this step existed is not asked again
			"The review clock starts on receipt of the health plan's complete packet.")
		if medicalOnly {
			steps[len(steps)-1].OwnerRoles = []string{"NURSE_PHYSICIAN", "DOCTOR", "NURSE"}
		}
		// Client feedback 2026-12-19 #5: the Dispute Summary at step 12, the Coder's, before the review can be completed.
		// A medical-only dispute has no Coder: the Nurse Reviewer, who does its review, writes it.
		if f.Opts.summaryAtReview() {
			add("dispute_summary", "Complete the Dispute Summary", fullReviewOwner, "summary", f.HasSummary,
				"From the case information recorded by the Admin. The review can't be completed without it.")
			if medicalOnly {
				steps[len(steps)-1].OwnerRoles = []string{"NURSE_PHYSICIAN", "DOCTOR", "NURSE"}
			}
		}
		// Further reviewers (SOP step 10, 2026-11-26): each records their own review before the main one completes.
		furtherReview := func(role, kind string) {
			for _, x := range f.Reviewers {
				if x.Role == role {
					add("review:"+x.ID, kind+" review — "+x.Name, role, "review:"+x.ID, x.Done, "Your own review: findings and the outcome you recommend.")
				}
			}
		}
		if !medicalOnly {
			furtherReview("CODER", "Coding")
			add("coding_review", "Coding review", "CODER", "signal:CODING_REVIEW_COMPLETE", has("CODING_REVIEW_COMPLETE"),
				"Decide whether clinical review is needed.")
		}
		if wfClinical(f) || len(pendingReviewers(f.Reviewers, "NURSE_PHYSICIAN")) > 0 ||
			hasReviewerRole(f.Reviewers, "NURSE_PHYSICIAN") {
			furtherReview("NURSE_PHYSICIAN", "Clinical")
			// Change log 2026-11-25 #15: the Coder's call on the scenario says who reviews with the Nurse / Physician.
			hint := "Medical necessity: review it, and decide whether the external Medical Reviewer (a physician) is needed."
			if strings.Contains(strings.ReplaceAll(f.Act["CODING_REVIEW_COMPLETE"].Body, " ", ""), `"review_scenario":"med_nec_coding"`) {
				hint = "Medical necessity and coding: review it with the Coder, and decide whether the external Medical Reviewer (a physician) is needed."
			}
			add("clinical_review", "Clinical review", "NURSE_PHYSICIAN", "signal:CLINICAL_REVIEW_COMPLETE",
				has("CLINICAL_REVIEW_COMPLETE"), hint)
			// Accounts made before NURSE_PHYSICIAN existed hold DOCTOR or NURSE.
			steps[len(steps)-1].OwnerRoles = []string{"NURSE_PHYSICIAN", "DOCTOR", "NURSE"}
		}
		// The decision letter (change log #14): drafted by the Coder for a coding determination, by the Nurse Reviewer
		// for a clinical one; reviewed and approved by the Attorney (or sent back to its drafter); then QA.
		drafter, drafterRoles := "CODER", []string{"CODER"}
		clinical := wfClinical(f)
		if clinical {
			drafter, drafterRoles = "NURSE_PHYSICIAN", []string{"NURSE_PHYSICIAN", "DOCTOR", "NURSE"}
			if strings.Contains(strings.ReplaceAll(f.Act["CODING_REVIEW_COMPLETE"].Body, " ", ""), `"review_scenario":"med_nec_coding"`) ||
				f.SummaryReviewType == "both" {
				drafterRoles = append(drafterRoles, "CODER") // medical necessity and coding: written with the Coder
			}
		}
		reportFrom := len(steps)
		// Written means the letter can be made from it: a saved report missing the outcome or an amount keeps this
		// step open and says what to fill in (2026-12-22: "Generate it" failed with nothing on screen).
		saveHint := "The outcome, the amounts and the rationale -- or upload the finished letter -- and save."
		if f.ReportSaved && f.ReportGap != "" {
			saveHint = "Still needed: " + f.ReportGap + "."
		}
		add("report_save", "Write the decision letter", drafter, "report:save", f.ReportSaved && f.ReportGap == "", saveHint)
		add("report_generate", "Generate the decision letter", drafter, "report:final_order_rationale",
			f.Generated["final_order_rationale"], "It goes to the Attorney for review, then to QA.")
		for i := reportFrom; i < len(steps); i++ {
			early[steps[i].Key] = true
			steps[i].OwnerRoles = drafterRoles
		}
		if f.Opts.NurseFinalizes && clinical {
			// Client feedback 2026-12-19 #4: after a medical review the Nurse Reviewer finalizes the letter for QA.
			add("attorney_review", "Finalize the decision letter", "NURSE_PHYSICIAN", "qa:final_order_rationale",
				f.AttorneyPassed["final_order_rationale"], "Your final approval of the letter; QA then reviews it.")
			steps[len(steps)-1].OwnerRoles = []string{"NURSE_PHYSICIAN", "DOCTOR", "NURSE"}
		} else {
			add("attorney_review", "Review and approve the decision letter", "ATTORNEY", "qa:final_order_rationale",
				f.AttorneyPassed["final_order_rationale"],
				"Approve it for QA's final review, or send it back to its drafter with the revisions needed.")
		}
		qaGenerated(reportFrom) // QA's final review of the decision letter
		add("invoice", "Create the review invoice", "PM", "invoice", f.ReviewInvoice, "")
		// The Admin's documents that go with the decision, before the Final Order package that carries them.
		docsFrom := len(steps)
		add("report_cover_letter", "Generate the cover letter", "CASE_MANAGER", "report:cover_letter_final_notice",
			f.Generated["cover_letter_final_notice"], "")
		invoiceLetters()
		for i := docsFrom; i < len(steps); i++ {
			early[steps[i].Key] = true
		}
		reportFrom = docsFrom
		qaGenerated(reportFrom)
		letter("final_order", "Final Order package to AHCA", "CASE_MANAGER", "QA")
		// Change log 2026-11-25 #20: the outcome and party billed close the Final Order package step.
		add("outcome", "Record the outcome and party billed", "CASE_MANAGER", "outcome", f.HasOutcome,
			"Case Outcome, Number of Claims Reviewed, Final Amount Awarded, Party Billed.")
		add("final_order_issued", "Record AHCA's Final Order", "CASE_MANAGER", "signal:FINAL_ORDER_ISSUED",
			has("FINAL_ORDER_ISSUED") || f.Dates["date_final_order_sent"] != "", "")
		add("payment", "Review costs paid", "FINANCE", "settle",
			f.Internal == "Invoice Paid" || f.Internal == "Decided - Invoice Paid" || (f.ReviewInvoice && f.OpenInvoices == 0),
			"The case closes when the invoices are paid.")
		finalOrderCopy()
	}
	if withdrawn {
		add("withdrawal_confirm", "Confirm the withdrawal request", "CASE_MANAGER", "signal:WITHDRAWAL_CONFIRMED",
			has("WITHDRAWAL_CONFIRMED") || f.Letter["withdrawal"] != "", "Verify the request with the party who asked.")
		steps[len(steps)-1].OwnerRoles = []string{"CASE_MANAGER", "PM"}
		letter("withdrawal", "Withdrawal letter", "CASE_MANAGER", "PM")
	}

	// How far the case has got, for steps with no evidence of their own: the
	// step its Internal Status implies. Anything before that was done before
	// steps were tracked (a case migrated mid-way), so it reads skipped.
	// Only the status says so -- not a later step done out of order. With
	// "follow the steps in order" off, a specialist can finish a later step
	// first; that must not mark the Acceptance letter, the Health Plan
	// Notification or the plan's response as passed. (It did: a coding review
	// done early skipped 8 steps, so a case could reach a decision without
	// the plan ever being notified.)
	reached := -1
	mapped := wfStatusReached[f.Internal]
	if _, listed := done[mapped]; mapped == "coding_review" && !listed {
		mapped = "clinical_review" // a medical-only dispute has no coding review
	}
	for i, st := range steps {
		if st.Key == mapped || (strings.HasPrefix(mapped, "qa:") && st.Key == "send:"+strings.TrimPrefix(mapped, "qa:")) {
			reached = i
		}
	}
	closed := wfClosedStatuses[f.Internal]
	nextSet := false
	for i := range steps {
		switch {
		case done[steps[i].Key]:
			steps[i].State = "done"
		case i <= reached || closed:
			steps[i].State = "skipped"
		case !nextSet:
			steps[i].State, nextSet = "next", true
		default:
			steps[i].State = "upcoming"
		}
	}
	return steps
}

// wfFlag: `"field":true` in the data a signal recorded.
func wfFlag(f wfFacts, typ, field string) bool {
	return strings.Contains(strings.ReplaceAll(f.Act[typ].Body, " ", ""), `"`+field+`":true`)
}

// wfEstimateRequested: what the Admin confirmed (Confirm if Cost Estimate requested), or for a case from
// before that step, the answer recorded with the filing packet.
func wfEstimateRequested(f wfFacts) bool {
	if _, ok := f.Act["ESTIMATE_CONFIRMED"]; ok {
		return wfFlag(f, "ESTIMATE_CONFIRMED", "requested")
	}
	return wfFlag(f, "PACKET_COMPLETE", "estimate_requested")
}

// wfDefaulted: the plan never responded within its 15 days (the workflow set "Plan - No Response", which case-api
// keeps as plan_no_response_at). A response logged after the 15 days doesn't undo it (SOP 7: no response by then is
// a default); an opt-out within them means it was never a default.
func wfDefaulted(f wfFacts) bool {
	if wfOptedOut(f) {
		return false
	}
	return f.Dates["plan_no_response_at"] != "" || f.Internal == "Plan - No Response" || f.Generated["default_determination"]
}

// wfOptedOut: the plan exercised a valid opt-out (the Attorney found it eligible, or its letter is under way).
func wfOptedOut(f wfFacts) bool {
	return f.Internal == "Plan Opt-Out" || wfFlag(f, "PLAN_OPT_OUT", "eligible") || f.Letter["plan_opt_out"] != "" ||
		strings.HasPrefix(f.Act["OPT_OUT_DECISION"].Body, "Opt-out eligibility: true")
}

// wfAnytime: actions that are never tied to a position in the list.
func wfAnytime(action string) bool {
	switch action {
	case "signal:PROVIDER_WITHDRAW", "signal:OUTREACH_DONE", "signal:RFI_SENT", "signal:RFI_RESPONSE_RECEIVED",
		"signal:PLAN_OPT_OUT", "signal:LETTER_SENT", "signal:ELIGIBILITY_RESULT", "signal:REFUND_APPROVED", "signal:WITHDRAWAL_CONFIRMED":
		return true
	}
	return false
}

// wfStagedLetters: templates that ARE steps. Every other template (RFI,
// withdrawal, dismissal, reminders, notices) can be drafted at any time.
var wfStagedLetters = map[string]bool{
	"acceptance": true, "ineligible": true, "estimate_cost": true, "plan_notification": true,
	"final_order": true, "final_order_rationale_copy": true,
}

// wfDecide: may `action` be taken now, given the steps? Returns "" for yes,
// otherwise the reason. Pure.
func wfDecide(steps []wfStep, action string, firstLetterSent bool) string {
	if wfAnytime(action) {
		return ""
	}
	if strings.HasPrefix(action, "letter:") && !wfStagedLetters[strings.TrimPrefix(action, "letter:")] {
		return ""
	}
	var next *wfStep
	staged := false
	for i := range steps {
		if steps[i].State == "next" {
			next = &steps[i]
		}
		if steps[i].Action == action {
			staged = true
		}
	}
	if next != nil && next.Action == action {
		return ""
	}
	// A finding can be corrected until the letter that announces it is out.
	if action == "eligibility" && !firstLetterSent {
		for _, st := range steps {
			if st.Key == "eligibility" && st.State != "upcoming" {
				return ""
			}
		}
	}
	if !staged && !strings.HasPrefix(action, "signal:") && !strings.HasPrefix(action, "letter:") {
		return "" // not something the step list governs
	}
	if next == nil {
		return "this case has no open step: nothing further is due on it"
	}
	return fmt.Sprintf("not the next step on this case — next is %q (%s)", next.Label, next.Owner)
}

func (s *server) workflowFacts(ctx context.Context, tenant, caseID string) (wfFacts, error) {
	f := wfFacts{Dates: map[string]string{}, Act: map[string]wfAct{}, Letter: map[string]string{}, LetterPreDone: map[string]bool{}, QAPreRole: map[string]string{}}
	tbl := sanitizeTenant(tenant)
	var details, dates map[string]any
	var internal *string
	if err := s.db.QueryRow(ctx, fmt.Sprintf(`
		SELECT status, internal_status, coalesce(details,'{}'::jsonb), coalesce(program_dates,'{}'::jsonb)
		FROM tenant_%s.cases WHERE id::text=$1`, tbl), caseID).Scan(&f.Status, &internal, &details, &dates); err != nil {
		return f, err
	}
	if internal != nil {
		f.Internal = *internal
	}
	for k, v := range dates {
		f.Dates[k] = fmt.Sprint(v)
	}
	if ds, ok := details["dispute_summary"].(map[string]any); ok {
		// A Dispute Summary with only the Admin's estimate in it is not the summary yet.
		f.HasSummary = ds["summary"] != nil && fmt.Sprint(ds["summary"]) != ""
		_, f.HasEstimate = ds["full_review_estimate_cents"]
		f.SummaryReviewType, _ = ds["review_type"].(string)
		f.SummaryNeedsCoder, _ = ds["needs_coder"].(bool)
		f.SummaryAORMissing, _ = ds["aor_missing"].(bool)
		if cv, ok := ds["coder_verified"].(map[string]any); ok && cv["by"] != nil {
			f.SummaryCoderVerified = true
		}
		f.SummaryAt, _ = time.Parse(time.RFC3339, fmt.Sprint(ds["at"]))
	}
	f.DefaultRecommended = recommendedDefaultAward(details)
	if by, _ := details["outcome_recorded_by"].(string); by != "" {
		f.HasOutcome = true
	}
	if v, _ := details["final_order_copy_requested"].(bool); v {
		f.CopyRequested = true
	}
	if ac, ok := details["aor_confirmation"].(map[string]any); ok {
		f.AORConfirmedAt, _ = time.Parse(time.RFC3339, fmt.Sprint(ac["at"]))
		f.AORConfirmedValid, _ = ac["valid"].(bool)
	}
	flags := s.featureFlagsCtx(ctx, tenant)
	on := func(k string) bool { v, ok := flags[k]; return ok && v } // all of these are off unless turned on
	f.Opts = wfOpts{ChecklistRequired: on("checklist_required"), CoderWhenNeeded: on("coder_when_needed"),
		EstimateByCoder: on("estimate_by_coder"), NurseFinalizes: on("nurse_finalizes"), SummaryAfterEstimate: on("summary_after_estimate"),
		SummaryAtReview: on("summary_at_review")}
	if err := s.db.QueryRow(ctx, `
		SELECT result, created_at FROM public.eligibility_reviews
		WHERE tenant=$1 AND case_id=$2 ORDER BY created_at DESC LIMIT 1`, tenant, caseID).Scan(&f.EligResult, &f.EligAt); err == nil {
		f.HasElig = true
	}
	if rows, err := s.db.Query(ctx, `
		SELECT DISTINCT ON (type) type, coalesce(body,''), created_at FROM public.case_activities
		WHERE tenant=$1 AND case_id=$2 AND type = ANY($3) ORDER BY type, created_at DESC`, tenant, caseID,
		[]string{"PACKET_COMPLETE", "AOR_REVISED", "ESTIMATE_PERMISSION", "PLAN_RESPONSE_RECEIVED", "CODING_REVIEW_COMPLETE",
			"CLINICAL_REVIEW_COMPLETE", "ATTORNEY_REVIEW_COMPLETE", "FINAL_ORDER_ISSUED", "PROVIDER_WITHDRAW",
			"ESTIMATE_CONFIRMED", "WITHDRAWAL_CONFIRMED", "PLAN_OPT_OUT", "OPT_OUT_DECISION", "RFI_SENT"}); err == nil {
		for rows.Next() {
			var typ string
			var a wfAct
			if rows.Scan(&typ, &a.Body, &a.At) == nil {
				f.Act[typ] = a
			}
		}
		rows.Close()
	}
	// The latest draft of each template decides its state; a rejected draft
	// puts the letter back to "not drafted".
	if rows, err := s.db.Query(ctx, `
		SELECT DISTINCT ON (artifact) artifact, status, coalesce(pre_approved_by,'') <> '' FROM public.qa_reviews
		WHERE tenant=$1 AND case_id=$2 AND coalesce(channel,'email')='email' ORDER BY artifact, created_at DESC`, tenant, caseID); err == nil {
		for rows.Next() {
			var tpl, st string
			var pre bool
			if rows.Scan(&tpl, &st, &pre) == nil {
				f.Letter[tpl] = st
				f.LetterPreDone[tpl] = pre
			}
		}
		rows.Close()
	}
	if rows, err := s.db.Query(ctx, `
		SELECT t->>'key', t->>'qa_pre_role' FROM public.program_rules, jsonb_array_elements(config->'correspondence'->'templates') t
		WHERE tenant=$1 AND coalesce(t->>'qa_pre_role','') <> ''`, tenant); err == nil {
		for rows.Next() {
			var tpl, pre string
			if rows.Scan(&tpl, &pre) == nil {
				f.QAPreRole[tpl] = pre
			}
		}
		rows.Close()
	}
	_ = s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.decision_reports WHERE tenant=$1 AND case_id=$2)`,
		tenant, caseID).Scan(&f.ReportSaved)
	if f.ReportSaved {
		f.ReportGap = s.decisionLetterGap(ctx, tenant, caseID)
	}
	f.Generated = map[string]bool{}
	f.GeneratedPassed = map[string]bool{}
	f.AttorneyPassed = map[string]bool{}
	if rows, err := s.db.Query(ctx, `
		SELECT DISTINCT ON (artifact) artifact, status, coalesce(pre_approved_by,'') FROM public.qa_reviews
		WHERE tenant=$1 AND case_id=$2 AND channel='letter' ORDER BY artifact, created_at DESC`, tenant, caseID); err == nil {
		for rows.Next() {
			var tpl, st, pre string
			if rows.Scan(&tpl, &st, &pre) == nil {
				f.AttorneyPassed[tpl] = st == "APPROVED" || st == "SENT" || (st == "PENDING" && pre != "")
				f.Generated[tpl] = st != "REJECTED"
				f.GeneratedPassed[tpl] = st == "APPROVED" || st == "SENT"
			}
		}
		rows.Close()
	}
	_ = s.db.QueryRow(ctx,
		`SELECT coalesce((config->'correspondence'->>'reviewer_sends')::boolean, false) FROM public.program_rules WHERE tenant=$1`,
		tenant).Scan(&f.ReviewerSends)
	_ = s.db.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE kind <> 'INITIAL_FEE') > 0, count(*) FILTER (WHERE status='OPEN')
		FROM public.invoices WHERE tenant=$1 AND case_id=$2`, tenant, caseID).Scan(&f.ReviewInvoice, &f.OpenInvoices)
	f.BilledParties = map[string]bool{}
	if rows, err := s.db.Query(ctx, `SELECT DISTINCT party FROM public.invoices WHERE tenant=$1 AND case_id=$2
		AND kind NOT IN ('INITIAL_FEE','LATE_FEE') AND status <> 'VOID'`, tenant, caseID); err == nil {
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil {
				f.BilledParties[p] = true
			}
		}
		rows.Close()
	}
	f.Reviewers = s.caseReviewTeam(ctx, tenant, caseID) // further reviewers (SOP step 10)
	return f, nil
}

func wfIsAdmin(p principal) bool {
	return hasAnyRole(p, "FEDERAL_ADMIN", "PLATFORM_ADMIN", "TENANT_ADMIN")
}

// wfMayAct: the owner role, or an admin. hasAnyRole would let a tenant admin
// through on its own; it is spelled out here because this is the rule.
func wfMayAct(p principal, st wfStep) bool {
	return wfIsAdmin(p) || hasAnyRole(p, st.OwnerRoles...)
}

// wfRules is the tenant's step rules (features.go): step_order -- only the next step can be acted on;
// step_owner -- only its owner role (or an admin) can act on it. Both on unless a tenant admin turns them off.
type wfRules struct{ order, owner bool }

func (s *server) stepRules(r *http.Request, tenant string) wfRules {
	return wfRules{order: s.featureEnabled(r, tenant, "step_order"), owner: s.featureEnabled(r, tenant, "step_owner")}
}

// open: the step can be acted on at all -- the next one, or with step order off any step not done yet.
func (x wfRules) open(st wfStep) bool {
	if x.order {
		return st.State == "next"
	}
	return st.State != "done"
}

// mayAct: its owner or an admin; with step owners off, anyone who may work the case.
func (x wfRules) mayAct(p principal, st wfStep) bool {
	return !x.owner || wfMayAct(p, st)
}

// caseWorkflow: GET /cases/{caseId}/workflow — the steps, for the case page.
func (s *server) caseWorkflow(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, append(append([]string{}, caseStaffRoles...), "FINANCE")...) {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	if s.loadProgram(r, tenant) == nil {
		writeJSON(w, http.StatusOK, map[string]any{"steps": []wfStep{}, "programmed": false})
		return
	}
	f, err := s.workflowFacts(r.Context(), tenant, caseID)
	if err != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	s.ensureStepHelper(r, tenant, caseID) // cases already at a specialist's step get one too (helpers.go)
	steps := buildWorkflowSteps(f)
	rules := s.stepRules(r, tenant)
	for i := range steps {
		steps[i].CanAct = rules.open(steps[i]) && rules.mayAct(p, steps[i])
		if id, ok := strings.CutPrefix(steps[i].Action, "review:"); ok { // a further reviewer's own review: theirs to record
			steps[i].CanAct = !wfClosedStatuses[f.Internal] && p.Subject == id
		}
	}
	out := map[string]any{"steps": steps, "programmed": true, "closed": wfClosedStatuses[f.Internal], "is_admin": wfIsAdmin(p),
		"step_order": rules.order, "step_owner": rules.owner,
		// Client feedback 2026-12-19: the tenant's workflow choices, for the case page's forms.
		"options": f.Opts, "default_recommended": f.DefaultRecommended}
	// The document's numbered steps for this case's workflow, each with the countdown of the clock that times it.
	doc := buildDocSteps(f, steps)
	if cfg := s.loadProgram(r, tenant); cfg != nil {
		views := map[string]ClockView{}
		for _, v := range s.programClockViews(r, tenant, caseID, cfg) {
			views[v.Clock] = v
		}
		var invDue *time.Time
		_ = s.db.QueryRow(r.Context(), `SELECT min(due_date) FROM public.invoices WHERE tenant=$1 AND case_id=$2
			AND kind NOT IN ('INITIAL_FEE','LATE_FEE') AND status='OPEN'`, tenant, caseID).Scan(&invDue)
		for i := range doc.Steps {
			if v, ok := views[doc.Steps[i].Clock]; ok {
				doc.Steps[i].View = &v
			}
			if doc.Steps[i].Title == "Invoice cycle begins" && invDue != nil {
				doc.Steps[i].Due = invDue.Format("2006-01-02")
			}
		}
	}
	out["doc"] = doc
	// Whether the case's workflow can still take its steps (workflow_alive.go); left out when Temporal can't be asked.
	var caseNumber string
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`SELECT case_number FROM tenant_%s.cases WHERE id=$1`, sanitizeTenant(tenant)), caseID).Scan(&caseNumber)
	if caseNumber != "" {
		// An open case's steps stay open even while its workflow isn't running: taking one starts the workflow again
		// (signalCaseWorkflow, workflow_alive.go). Only a closed case's steps are shut.
		if running, known := s.workflowRunning(r.Context(), s.caseWorkflowID(r, tenant, caseNumber)); known && !running && wfClosedStatuses[f.Internal] {
			out["workflow_running"] = false
			for i := range steps {
				steps[i].CanAct = false
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// stepGuard refuses an action that is not the case's next step, or that the
// caller does not own. It writes the response and returns false when it
// refuses. Tenants without a program, and the worker, are not governed.
func (s *server) stepGuard(w http.ResponseWriter, r *http.Request, tenant, caseID, action string) bool {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if contains(p.Roles, serviceRole) || s.loadProgram(r, tenant) == nil {
		return true
	}
	f, err := s.workflowFacts(r.Context(), tenant, caseID)
	if err != nil {
		return true // let the handler answer 404
	}
	steps := buildWorkflowSteps(f)
	rules := s.stepRules(r, tenant)
	firstLetterSent := f.Letter["acceptance"] == "SENT" || f.Letter["ineligible"] == "SENT" || f.Letter["dismissal"] == "SENT"
	if rules.order {
		if why := wfDecide(steps, action, firstLetterSent); why != "" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": why})
			return false
		}
	}
	// Client feedback 2026-12-19 #1/#5: with checklist_required, the Eligibility checklist and the Dispute Summary
	// are gates even when the steps need not be followed in order: nothing after them can be acted on first.
	if why := wfHardGate(f, steps, action); why != "" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": why})
		return false
	}
	for _, st := range steps {
		if st.Action == action && rules.open(st) && !rules.mayAct(p, st) {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": fmt.Sprintf("forbidden: %q is done by the %s", st.Label, st.Owner)})
			return false
		}
	}
	return true
}

// wfHardGate: the step an action belongs to comes after an unfinished gate (checklist_required).
func wfHardGate(f wfFacts, steps []wfStep, action string) string {
	if !f.Opts.ChecklistRequired {
		return ""
	}
	gates := map[string]string{"dispute_summary": "Complete the Dispute Summary first",
		"case_info": "Record the case information and the review needed first"}
	pending := ""
	for _, st := range steps {
		if st.Action == action && pending != "" {
			return pending
		}
		if msg, ok := gates[st.Key]; ok && st.State != "done" && st.State != "skipped" {
			pending = msg
		}
	}
	return ""
}

// estimatePair: the Cost Estimate and the acceptance as one pair (change log 2026-11-25 #13): the Coder drafts the
// estimate, the Admin the acceptance; the PM passes each in QA -- the first approval holds it -- and the second
// approval sends both, the estimate first. Where the drafter sends (ReviewerSends), the estimate goes before the
// acceptance.
func estimatePair(f wfFacts, add func(key, label, owner, action string, done bool, hint string), estOwner string) {
	est, acc := f.Letter["estimate_cost"], f.Letter["acceptance"]
	drafted := func(st string) bool { return st == "SENT" || st == "PENDING" || st == "APPROVED" }
	passed := func(st string) bool { return st == "SENT" || st == "APPROVED" }
	add("letter:estimate_cost", "Draft the Full Review Estimated Cost email", estOwner, "letter:estimate_cost", drafted(est),
		"Compose it in Correspondence; it is held for QA and goes out with the acceptance.")
	add("letter:acceptance", "Draft the Acceptance letter", "CASE_MANAGER", "letter:acceptance", drafted(acc),
		"Compose it in Correspondence; it goes out right after the Cost Estimate.")
	if f.ReviewerSends {
		add("qa:estimate_cost", "QA the Full Review Estimated Cost email", "QA", "qa:estimate_cost", passed(est), "")
		add("qa:acceptance", "QA the Acceptance letter", "QA", "qa:acceptance", passed(acc), "")
		// One send from the QA gate sends both, the Cost Estimate first (2026-11-26).
		add("send:estimate_acceptance", "Send the Cost Estimate and the Acceptance letter together", "CASE_MANAGER", "send:acceptance",
			est == "SENT" && acc == "SENT", "From the QA gate, once both have passed QA: one Send, the Cost Estimate first, then the acceptance.")
		return
	}
	add("qa:estimate_cost", "QA the Full Review Estimated Cost email", "QA", "qa:estimate_cost", passed(est),
		"Approving it holds it until the acceptance has passed QA too.")
	add("qa:acceptance", "QA the Acceptance letter — both go out together", "QA", "qa:acceptance", acc == "SENT",
		"Approving it sends the Cost Estimate, then the acceptance.")
}

func hasReviewerRole(team []wfReviewer, role string) bool {
	for _, x := range team {
		if x.Role == role {
			return true
		}
	}
	return false
}
