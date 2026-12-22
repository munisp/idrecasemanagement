package main

import (
	"context"
	"fmt"
)

// decisionLetterGap says what the decision letter (final_order_rationale) still needs from the case's Decision
// report, in the words lettergen would use, or "" when it can be generated. It mirrors lettergen's _decision check
// (builtin_letters.py), so the step card and the Generate button say so up front instead of a "Generating" toast
// and a failure only the case's activity shows (2026-12-22). A default-determination case uses its own layout,
// which needs no amounts: it is never held here.
func (s *server) decisionLetterGap(ctx context.Context, tenant, caseID string) string {
	var outcomeLabel, internal string
	_ = s.db.QueryRow(ctx, fmt.Sprintf(`SELECT coalesce(details->>'case_outcome',''), coalesce(internal_status,'')
		FROM tenant_%s.cases WHERE id=$1`, sanitizeTenant(tenant)), caseID).Scan(&outcomeLabel, &internal)
	if outcomeLabel == "Default Award" || internal == "Plan - No Response" || internal == "Default Determination" {
		return ""
	}
	var outcome, reportType string
	var awarded, paid, owed *int64
	err := s.db.QueryRow(ctx, `SELECT coalesce(outcome,''), coalesce(report_type,''), awarded_cents, already_paid_cents, owed_cents
		FROM public.decision_reports WHERE tenant=$1 AND case_id=$2`, tenant, caseID).
		Scan(&outcome, &reportType, &awarded, &paid, &owed)
	return decisionGapWords(err == nil, outcome, reportType, awarded, paid, owed)
}

// decisionGapWords is decisionLetterGap's rule on what the report holds (found: the case has a report).
func decisionGapWords(found bool, outcome, reportType string, awarded, paid, owed *int64) string {
	if !found || outcome == "" {
		return "the decision report has no outcome yet: open the case's Decision report, choose overturned, partially overturned or upheld, and save"
	}
	if reportType == "IRO" {
		return ""
	}
	if awarded == nil {
		return "the decision report has no amount awarded yet: enter the amount awarded on the case's Decision report and save"
	}
	statesOwed := outcome != "UPHELD" && ((paid != nil && *paid != 0) || outcome == "PARTIALLY_OVERTURNED")
	if statesOwed && owed == nil {
		return "the decision report has no amount owed to the provider yet: enter it on the case's Decision report and save"
	}
	return ""
}
