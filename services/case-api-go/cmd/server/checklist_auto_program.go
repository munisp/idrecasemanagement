package main

import (
	"fmt"
	"net/http"
	"strings"
)

// Program checklists (FL AHCA's, in program_rules.config.checklist) are worded by the program, not by the
// federal defaults autoChecklist knows, so none of their items were ever ticked for the Admin. This ticks
// the ones whose truth is already in platform records: the eligibility engine's own result, the invoices,
// the e-mails sent and the documents on file. Items are matched by a phrase so a reworded item still
// matches while its meaning holds; an item no rule recognizes stays with the person who owns it.
//
// done_by always says "auto: <why>". Until the eligibility review is recorded, an automatic tick whose
// reason no longer holds is taken back (only automatic ones: a person's tick is never touched), so a case
// whose amount is corrected below the threshold is not left with "meets threshold" done.

// progCheckFacts is what the program rules below look at. Built once per call from the case.
type progCheckFacts struct {
	elig           *eligibilityFacts // nil: the engine could not run on this case (no program rules)
	requesterEmail bool
	requesterOrg   bool
	caseNumber     bool
	feePaid        bool
	planNotified   bool
	estimateSent   bool
}

// eligibilityFacts: what the eligibility engine finds from the case record and the analyzed documents,
// with the same inputs the automatic eligibility review uses.
type eligibilityFacts struct {
	in         eligibilityInput
	missing    []string // rule inputs the engine could not find
	invalid    string   // a date read wrong ("" = fine)
	unsure     []string // document conflicts or inferred inputs: a person decides
	reasons    []string // every reason the dispute fails on
	evidence   map[string]any
	filedByRep bool // a TPA filed for the provider: its authorization (AOR) is a person's call
	proofDoc   bool // an analyzed remittance advice or determination letter is on the case
}

// progCheckRule: an item phrase and the test that ticks it. ok=false leaves (or puts back) the item open.
type progCheckRule struct {
	phrase string
	test   func(f progCheckFacts) (ok bool, why string)
}

// engineSure: the engine had everything it needs and nothing about its inputs is in doubt.
func engineSure(e *eligibilityFacts) bool {
	return e != nil && len(e.missing) == 0 && e.invalid == "" && len(e.unsure) == 0
}

func hasReason(e *eligibilityFacts, r ...string) bool {
	for _, x := range e.reasons {
		for _, y := range r {
			if x == y {
				return true
			}
		}
	}
	return false
}

var progCheckRules = []progCheckRule{
	// INTAKE
	{"requester email + organization", func(f progCheckFacts) (bool, string) {
		return f.requesterEmail && f.requesterOrg, "requester e-mail and organization are on the case"
	}},
	{"initial review fee paid", func(f progCheckFacts) (bool, string) {
		return f.feePaid, "the case's invoice is paid"
	}},
	{"case number assigned", func(f progCheckFacts) (bool, string) {
		return f.caseNumber, "the case has its number"
	}},
	// ELIGIBILITY: from the eligibility engine
	{"meets threshold", func(f progCheckFacts) (bool, string) {
		e := f.elig
		if !engineSure(e) || e.evidence["threshold_min_cents"] == nil || hasReason(e, "below_threshold", "unrecognized_provider_type") {
			return false, ""
		}
		min, _ := e.evidence["threshold_min_cents"].(int64)
		return true, fmt.Sprintf("eligibility engine: %s disputed, threshold %s for %s",
			centsUSD(e.in.DisputedAmountCents), centsUSD(min), e.in.ProviderType)
	}},
	{"filing window not expired", func(f progCheckFacts) (bool, string) {
		e := f.elig
		if !engineSure(e) || e.evidence["filing_deadline"] == nil || hasReason(e, "over_filing_window") {
			return false, ""
		}
		return true, fmt.Sprintf("eligibility engine: filed %v, deadline %v (final determination %s)",
			e.evidence["filed_on"], e.evidence["filing_deadline"], e.in.FinalDeterminationAt)
	}},
	{"proof of timely filing", func(f progCheckFacts) (bool, string) {
		e := f.elig
		if e == nil || !e.proofDoc || e.in.FinalDeterminationAt == "" {
			return false, ""
		}
		return true, "a remittance advice or determination letter on the case dates the decision " + e.in.FinalDeterminationAt
	}},
	{"aor valid", func(f progCheckFacts) (bool, string) {
		e := f.elig
		switch {
		case e == nil:
			return false, ""
		case e.in.AORValid != nil:
			if *e.in.AORValid {
				return true, "AOR ruled valid on the case"
			}
			return false, ""
		case !e.filedByRep:
			return true, "filed by the party itself, so no representative's authorization is needed"
		}
		return false, ""
	}},
	{"no ineligibility reason", func(f progCheckFacts) (bool, string) {
		e := f.elig
		if !engineSure(e) || len(e.reasons) > 0 {
			return false, ""
		}
		return true, "eligibility engine: no ineligibility reason applies"
	}},
	// PLAN_NOTIFICATION / PROVIDER_PERMISSION
	{"health plan notified", func(f progCheckFacts) (bool, string) {
		return f.planNotified, "the plan's notice e-mail was sent"
	}},
	{"cost estimate sent", func(f progCheckFacts) (bool, string) {
		return f.estimateSent, "the cost estimate e-mail was sent"
	}},
}

func centsUSD(c int64) string {
	neg := ""
	if c < 0 {
		neg, c = "-", -c
	}
	d := fmt.Sprint(c / 100)
	for i := len(d) - 3; i > 0; i -= 3 {
		d = d[:i] + "," + d[i:]
	}
	return fmt.Sprintf("%s$%s.%02d", neg, d, c%100)
}

// progCheckDecide: for each checklist item, whether a rule recognizes it and what it says.
// Pure, so the matching and the reasons are tested without a database.
func progCheckDecide(items []string, f progCheckFacts) map[string]struct {
	ok  bool
	why string
} {
	out := map[string]struct {
		ok  bool
		why string
	}{}
	for _, item := range items {
		low := strings.ToLower(item)
		for _, rule := range progCheckRules {
			if strings.Contains(low, rule.phrase) {
				ok, why := rule.test(f)
				out[item] = struct {
					ok  bool
					why string
				}{ok, why}
				break
			}
		}
	}
	return out
}

// autoProgramChecklist ticks (and untick, for its own ticks) the program checklist items above.
func (s *server) autoProgramChecklist(r *http.Request, tenant, caseID string) {
	cfg := s.loadProgram(r, tenant)
	if cfg == nil || len(cfg.Checklist) == 0 {
		return
	}
	ctx := r.Context()
	rows, err := s.db.Query(ctx, `SELECT item, done, coalesce(done_by,'') FROM public.case_checklists
		WHERE tenant=$1 AND case_id=$2`, tenant, caseID)
	if err != nil {
		return
	}
	type row struct {
		done bool
		by   string
	}
	state := map[string]row{}
	var items []string
	for rows.Next() {
		var it string
		var rw row
		if rows.Scan(&it, &rw.done, &rw.by) == nil {
			state[it] = rw
			// Only open items and our own ticks are ours to look at.
			if !rw.done || strings.HasPrefix(rw.by, "auto: ") {
				items = append(items, it)
			}
		}
	}
	rows.Close()
	if len(items) == 0 {
		return
	}

	t := sanitizeTenant(tenant)
	var f progCheckFacts
	var details map[string]any
	_ = s.db.QueryRow(ctx, fmt.Sprintf(`SELECT coalesce(case_number,'') <> '', coalesce(details,'{}'::jsonb)
		FROM tenant_%s.cases WHERE id::text=$1`, t), caseID).Scan(&f.caseNumber, &details)
	str := func(k string) string { v, _ := details[k].(string); return strings.TrimSpace(v) }
	f.requesterEmail = str("requester_email") != ""
	f.requesterOrg = str("requester_org") != ""
	_ = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.invoices WHERE tenant=$1 AND case_id=$2 AND status='PAID')`,
		tenant, caseID).Scan(&f.feePaid)
	_ = s.db.QueryRow(ctx, `SELECT
		  EXISTS(SELECT 1 FROM public.correspondence_log WHERE tenant=$1 AND case_id=$2 AND direction='OUT'
		         AND template IN ('plan_notification','respondent_notice') AND delivery_status='SENT'),
		  EXISTS(SELECT 1 FROM public.correspondence_log WHERE tenant=$1 AND case_id=$2 AND direction='OUT'
		         AND template='estimate_cost' AND delivery_status='SENT')`,
		tenant, caseID).Scan(&f.planNotified, &f.estimateSent)

	if in, err := s.deriveEligibilityInput(r, tenant, caseID); err == nil {
		e := &eligibilityFacts{in: in, invalid: invalidEligibilityInput(in), missing: missingEligibilityInputs(cfg, in)}
		_, e.reasons, e.evidence = evalEligibilityAll(cfg, in)
		e.unsure = append(s.eligibilityConflicts(r, tenant, caseID), s.inferredInputs(r, tenant, caseID)...)
		e.filedByRep = str("filed_by_tpa") != ""
		_ = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.doc_analysis WHERE tenant=$1 AND case_id=$2
			AND status LIKE 'ANALYZED%' AND doc_type IN ('eob','determination_letter'))`, tenant, caseID).Scan(&e.proofDoc)
		f.elig = e
	}

	// Once an eligibility review is on file the checklist is part of that record: nothing is taken back.
	var reviewed bool
	_ = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.eligibility_reviews WHERE tenant=$1 AND case_id::text=$2)`,
		tenant, caseID).Scan(&reviewed)
	for item, d := range progCheckDecide(items, f) {
		cur := state[item]
		switch {
		case d.ok && !cur.done:
			_, _ = s.db.Exec(ctx, `UPDATE public.case_checklists SET done=true, done_by=$4, done_at=now()
				WHERE tenant=$1 AND case_id=$2 AND item=$3 AND NOT done`, tenant, caseID, item, "auto: "+d.why)
		case d.ok && cur.by != "auto: "+d.why:
			_, _ = s.db.Exec(ctx, `UPDATE public.case_checklists SET done_by=$4
				WHERE tenant=$1 AND case_id=$2 AND item=$3 AND done AND done_by LIKE 'auto: %'`, tenant, caseID, item, "auto: "+d.why)
		case !d.ok && cur.done && !reviewed:
			_, _ = s.db.Exec(ctx, `UPDATE public.case_checklists SET done=false, done_by=NULL, done_at=NULL
				WHERE tenant=$1 AND case_id=$2 AND item=$3 AND done AND done_by LIKE 'auto: %'`, tenant, caseID, item)
		}
	}
}
