// Author: Patrick Munis at newwave
package main

// Program operations: invoicing/receivables with dual parties (G8), bulk
// claims import for large-volume disputes (G10), pre-case intake requests
// with refund windows (G12), contract deliverables schedule (G7), and
// agency opt-out decisions (G14). All amounts in cents; invoice number =
// case number per FL AHCA program semantics, configurable per tenant.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
)

// ---- Invoices / receivables (G8) --------------------------------------------

// issueInvoice creates a receivable against HEALTH_PLAN or PROVIDER. Invoice
// number equals the case number (program convention); both parties can carry
// independent receivables on one case (dual receivables).
func (s *server) issueInvoice(w http.ResponseWriter, r *http.Request) {
	// The PM creates invoices (SOP); the Admin does not.
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, "PM", "FEDERAL_ADMIN", "PLATFORM_ADMIN", serviceRole) {
		http.Error(w, `{"error":"forbidden: invoices are created by the PM"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	var in struct {
		Party       string `json:"party"` // HEALTH_PLAN|PROVIDER|BOTH (a partial award: split by PctPlan)
		Kind        string `json:"kind"`  // INITIAL_FEE|FULL_REVIEW|DEFAULT
		AmountCents int64  `json:"amount_cents"`
		DueDays     int    `json:"due_days"`
		// BOTH: the health plan's share of AmountCents, 0-100; the provider pays the rest. Both invoices are
		// created before either letter is made, so each letter states its party's real share (2026-12-08: issued
		// one after the other, the plan's letter was made before the provider's invoice existed and said 100%).
		PctPlan *float64 `json:"pct_plan"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil ||
		(in.Party != "HEALTH_PLAN" && in.Party != "PROVIDER" && in.Party != "BOTH") || in.AmountCents <= 0 {
		http.Error(w, `{"error":"party (HEALTH_PLAN|PROVIDER|BOTH) and positive amount_cents required"}`, http.StatusBadRequest)
		return
	}
	type share struct {
		party string
		cents int64
	}
	shares := []share{{in.Party, in.AmountCents}}
	if in.Party == "BOTH" {
		if in.PctPlan == nil || *in.PctPlan < 0 || *in.PctPlan > 100 {
			http.Error(w, `{"error":"a split invoice needs pct_plan, the health plan's share from 0 to 100"}`, http.StatusBadRequest)
			return
		}
		plan := int64(math.Round(float64(in.AmountCents) * *in.PctPlan / 100))
		shares = nil
		for _, sh := range []share{{"HEALTH_PLAN", plan}, {"PROVIDER", in.AmountCents - plan}} {
			if sh.cents > 0 {
				shares = append(shares, sh)
			}
		}
	}
	if in.Kind == "" {
		in.Kind = "INITIAL_FEE"
	}
	// A case closed without review (ineligible, withdrawn, dismissed, plan opt-out, refunded) generates no invoice.
	if in.Kind != "INITIAL_FEE" {
		var internal, outcome string
		_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`SELECT coalesce(internal_status,''), coalesce(details->>'case_outcome','') FROM tenant_%s.cases WHERE id=$1`,
			sanitizeTenant(tenant)), caseID).Scan(&internal, &outcome)
		if why := s.closingWithoutReview(r.Context(), tenant, caseID, internal); why != "" || s.loadProgram(r, tenant).outcomeGroupOf(outcome) == "Closed Without Review" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "no invoice is generated for a case closed without review (" + orWord(outcome, why) + ")"})
			return
		}
	}
	// The review invoice is a step of its own (after the Attorney's review).
	if in.Kind != "INITIAL_FEE" && !s.stepGuard(w, r, tenant, caseID, "invoice") {
		return
	}
	if in.DueDays <= 0 {
		in.DueDays = 30
		if cfg := s.loadProgram(r, tenant); cfg != nil && cfg.Fees.InvoiceDueDays != nil {
			in.DueDays = *cfg.Fees.InvoiceDueDays
		}
	}
	var caseNumber, finalOrder, noResponse string
	if err := s.db.QueryRow(r.Context(),
		fmt.Sprintf(`SELECT case_number, coalesce(program_dates->>'date_final_order_sent',''), coalesce(program_dates->>'plan_no_response_at','') FROM tenant_%s.cases WHERE id=$1`, sanitizeTenant(tenant)), caseID).
		Scan(&caseNumber, &finalOrder, &noResponse); err != nil {
		http.Error(w, `{"error":"case not found"}`, http.StatusNotFound)
		return
	}
	// The review invoice follows the path: a default (the plan never responded) is billed with the default invoice,
	// a full review with the full review one.
	if msg := reviewInvoiceKindProblem(in.Kind, noResponse != ""); msg != "" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": msg})
		return
	}
	// The invoice cycle begins with AHCA's Final Order: a review invoice issued after it is due when the payment
	// window from the order ends (fees.late_fee.after_days, 35 days), as the ones issued before it now are.
	dueFrom := "now()::date"
	if finalOrder != "" && in.Kind != "INITIAL_FEE" {
		in.DueDays = 35
		if cfg := s.loadProgram(r, tenant); cfg != nil && cfg.Fees.LateFee != nil && cfg.Fees.LateFee.AfterDays > 0 {
			in.DueDays = cfg.Fees.LateFee.AfterDays
		}
		dueFrom = "'" + finalOrder + "'::date"
		if _, err := time.Parse("2006-01-02", finalOrder); err != nil {
			dueFrom = "now()::date"
		}
	}
	p := r.Context().Value(ctxPrincipal{}).(principal)
	// Every invoice first (one transaction), then the letters: a split's letters each see both invoices.
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	type issued struct {
		id, party string
		cents     int64
	}
	var made []issued
	for _, sh := range shares {
		var invID string
		err := tx.QueryRow(r.Context(), `
		INSERT INTO public.invoices (tenant, case_id, invoice_no, party, kind, amount_cents, due_date)
		VALUES ($1,$2,$3,$4,$5,$6, (`+dueFrom+` + make_interval(days => $7))::date)
		ON CONFLICT (tenant, case_id, party, kind) DO UPDATE SET amount_cents=EXCLUDED.amount_cents, status='OPEN'
		  WHERE invoices.status NOT IN ('PAID','REFUND_PENDING','REFUNDED')
		RETURNING id`, tenant, caseID, caseNumber, sh.party, in.Kind, sh.cents, in.DueDays).Scan(&invID)
		if errors.Is(err, pgx.ErrNoRows) {
			// A settled invoice already exists for this case/party/kind: re-issuing
			// would silently flip it back to OPEN and lose the paid state (the
			// payment row still says PAID). Refuse; the invoice must be voided first.
			writeJSON(w, http.StatusConflict, map[string]string{"error": "this case already has a settled invoice for that party — void it before issuing a new one"})
			return
		}
		if err != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return
		}
		made = append(made, issued{invID, sh.party, sh.cents})
	}
	if err := tx.Commit(r.Context()); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	letterQueued := in.Kind != "INITIAL_FEE"
	for _, m := range made {
		s.logActivity(r.Context(), tenant, caseID, "INVOICE_ISSUED",
			fmt.Sprintf("Invoice %s issued to %s for $%d.%02d (%s, %d-day terms) by %s",
				caseNumber, m.party, m.cents/100, m.cents%100, in.Kind, in.DueDays, displayName(p)))
		s.finEvent(r, tenant, caseID, m.id, "INVOICE_ISSUED", "NONE", m.cents, m.party, caseNumber, displayName(p))
		s.logAudit(r.Context(), tenant, caseID, "INVOICE_ISSUED", map[string]any{
			"by": p.Subject, "invoice_id": m.id, "party": m.party, "kind": in.Kind, "amount_cents": m.cents,
		})
	}
	// A review invoice is mailed to the party billed: its PDF is made now, and once it passes QA the email that
	// carries it is drafted for the PM to send (draftInvoiceEmail).
	if in.Kind != "INITIAL_FEE" {
		for _, m := range made {
			key := map[string]string{"HEALTH_PLAN": "invoice_health_plan", "PROVIDER": "invoice_provider"}[m.party]
			if s.enqueueLetter(r, tenant, caseID, caseNumber, key, displayName(p)) != nil {
				letterQueued = false
			}
		}
	}
	out := map[string]any{"invoice_id": made[0].id, "invoice_no": caseNumber, "invoice_letter_queued": letterQueued}
	if len(made) > 1 {
		list := []map[string]any{}
		for _, m := range made {
			list = append(list, map[string]any{"invoice_id": m.id, "party": m.party, "amount_cents": m.cents})
		}
		out["invoices"] = list
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) listInvoices(w http.ResponseWriter, r *http.Request) {
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, financialReadRoles...) {
		http.Error(w, `{"error":"forbidden: requires a financial/management role"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	// The case from the path (/cases/{id}/invoices), or ?case_id= on /invoices; ?status= narrows either.
	caseID := chi.URLParam(r, "caseId")
	if caseID == "" {
		caseID = strings.TrimSpace(r.URL.Query().Get("case_id"))
	}
	where, args := `tenant=$1`, []any{tenant}
	if caseID != "" {
		args = append(args, caseID)
		where += fmt.Sprintf(` AND case_id=$%d`, len(args))
	}
	if st := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("status"))); st != "" {
		args = append(args, st)
		where += fmt.Sprintf(` AND status=$%d`, len(args))
	}
	limit, offset := pageParams(r, 50, 500)
	var total int
	if err := s.db.QueryRow(r.Context(),
		`SELECT count(*) FROM public.invoices WHERE `+where, args...).Scan(&total); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	rows, err := s.queryRows(r, fmt.Sprintf(`
		SELECT id, case_id, invoice_no, party, kind, amount_cents, status, due_date, paid_at, remittance_ref, created_at
		FROM public.invoices WHERE `+where+` ORDER BY created_at DESC, id DESC LIMIT %d OFFSET %d`,
		limit, offset), args...)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"invoices": rows,
		"total": total, "next_offset": nextOffset(offset, limit, total)})
}

// settleInvoice records a payment, void, or refund (remittance reference kept
// for reconciliation with the payment provider).
func (s *server) settleInvoice(w http.ResponseWriter, r *http.Request) {
	// PM removed (access-control audit, AC-5 separation of duties): PM
	// holds case-adjacent QA/review powers, so settling real money sits
	// with FINANCE/admins alone -- same reasoning CASE_MANAGER was already
	// excluded for.
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, "FINANCE", "FEDERAL_ADMIN", "PLATFORM_ADMIN", serviceRole) {
		http.Error(w, `{"error":"forbidden: requires FINANCE, FEDERAL_ADMIN, or PLATFORM_ADMIN"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	invID := chi.URLParam(r, "invId")
	var in struct {
		Action        string `json:"action"` // PAY|REFUND|VOID
		RemittanceRef string `json:"remittance_ref"`
		RefundMethod  string `json:"refund_method"` // REFUND: "" (how it was paid) | "outside" (check / ACH, not the card)
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	status := map[string]string{"PAY": "PAID", "REFUND": "REFUNDED", "VOID": "VOID"}[in.Action]
	if status == "" {
		http.Error(w, `{"error":"action must be PAY|REFUND|VOID"}`, http.StatusBadRequest)
		return
	}
	// A refund goes through refunds.go: claimed once, the card refunded for this fee's own amount, and only
	// called REFUNDED when the money has gone back (a card refund can stay REFUND_PENDING until Stripe confirms).
	if in.Action == "REFUND" {
		actorP := r.Context().Value(ctxPrincipal{}).(principal)
		st, err := s.startRefund(r, tenant, invID, in.RemittanceRef, displayName(actorP), in.RefundMethod == "outside")
		if errors.Is(err, errRefundState) {
			http.Error(w, `{"error":"invoice not paid, or already being refunded"}`, http.StatusConflict)
			return
		} else if err != nil {
			// 422, not 502: Cloudflare replaces a 5xx from the origin with its own error page, and the person
			// pressing Refund needs Stripe's reason (the fee is still paid; nothing was recorded).
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": st})
		return
	}
	// PAY and VOID both require OPEN (you settle or void something outstanding).
	requiredStatus := "OPEN"
	var caseID string
	var amount int64
	var party string
	err := s.db.QueryRow(r.Context(), `
		UPDATE public.invoices SET status=$3, remittance_ref=$4,
		       paid_at = CASE WHEN $3='PAID' THEN now()::date ELSE paid_at END
		WHERE tenant=$1 AND id=$2 AND status=$5 RETURNING case_id, amount_cents, party`,
		tenant, invID, status, in.RemittanceRef, requiredStatus).Scan(&caseID, &amount, &party)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"invoice not %s or not found"}`, strings.ToLower(requiredStatus)), http.StatusConflict)
		return
	}
	s.logActivity(r.Context(), tenant, caseID, "INVOICE_"+status,
		fmt.Sprintf("Invoice %s marked %s%s", invID, status, orDash(" — remittance "+in.RemittanceRef)))
	// The money record and the audit first, before the slower follow-ons below (a case can open, rules fire):
	// a settlement that went through must never be missing from the books.
	kind, dir := "INVOICE_VOIDED", "NONE"
	if in.Action == "PAY" {
		kind, dir = "PAYMENT_PAID", "IN"
	}
	// finEvent's actor is shown to reviewers (financial-report transaction
	// stream) and gets displayName(); logAudit's "by" stays the stable
	// subject ID -- a tamper-evident compliance record should point at the
	// permanent account identity, not a display name that could change.
	actorP := r.Context().Value(ctxPrincipal{}).(principal)
	s.finEvent(r, tenant, caseID, invID, kind, dir, amount, party, in.RemittanceRef, displayName(actorP))
	s.logAudit(context.WithoutCancel(r.Context()), tenant, caseID, "INVOICE_SETTLED", map[string]any{
		"by": actorP.Subject, "invoice_id": invID, "action": in.Action, "status": status,
		"amount_cents": amount, "party": party, "remittance_ref": in.RemittanceRef,
	})
	if status == "PAID" {
		// Paid offline: an open card checkout for this fee must not take it again.
		_ = s.expireOverlapping(r.Context(), tenant, []string{invID})
		s.maybeMarkDecidedInvoicePaid(r, tenant, caseID)
		// Offline settlement (check/ACH/manual) releases a payment-gated
		// intake exactly like the Stripe webhook path does.
		s.activatePaidIntake(r, tenant, caseID)
		// Program rules (invoice.settled) — offline settlement path
		// (check/ACH/manual); same semantics as the Stripe webhook path.
		s.fireEventRules(r, tenant, "invoice.settled", map[string]any{
			"case_id": caseID, "invoice_id": invID, "amount_cents": amount,
			"party": party, "method": "offline", "remittance_ref": in.RemittanceRef,
			"tenant": tenant,
		})
	}
	// Money moved — the case status and checklist follow the fact.
	s.maybeAdvanceStatus(r, tenant, caseID)
	s.autoChecklist(r, tenant, caseID)
	writeJSON(w, http.StatusOK, map[string]string{"status": status})
}

// receivablesReport: aging view across the tenant (open/paid/refunded totals).
func (s *server) receivablesReport(w http.ResponseWriter, r *http.Request) {
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, financialReadRoles...) {
		http.Error(w, `{"error":"forbidden: requires a financial/management role"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	rows, err := s.queryRows(r, `
		SELECT party, kind, status, count(*) AS n, sum(amount_cents) AS total_cents,
		       sum(amount_cents) FILTER (WHERE status='OPEN' AND due_date < now()::date) AS overdue_cents
		FROM public.invoices WHERE tenant=$1 GROUP BY party, kind, status ORDER BY party, kind, status`, tenant)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"receivables": rows})
}

// ---- Bulk claims (G10: large-volume disputes, e.g. 21k claims/case) --------

// importClaims accepts a batch of claim lines for a case; idempotent on
// (case_id, claim_number). Batch endpoint keeps 21k-claim cases ingestible
// without per-row HTTP overhead.
func (s *server) importClaims(w http.ResponseWriter, r *http.Request) {
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, "CASE_MANAGER", "CODER", "PM", "FEDERAL_ADMIN", "PLATFORM_ADMIN", serviceRole) {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	var in struct {
		Claims []struct {
			ClaimNumber     string `json:"claim_number"`
			CPT             string `json:"cpt"`
			BilledCents     int64  `json:"billed_cents"`
			PaidCents       int64  `json:"paid_cents"`
			DisputedCents   int64  `json:"disputed_cents"`
			PatientFirst    string `json:"patient_first_name"`
			PatientLast     string `json:"patient_last_name"`
			TypeOfService   string `json:"type_of_service"`
			DenialReason    string `json:"denial_reason"`
			DateOfService   string `json:"date_of_service"`
			DateSubmitted   string `json:"date_claim_submitted"`
			DateOfDenial    string `json:"date_of_denial"`
			DateFinalDeterm string `json:"date_of_final_determination"`
			ProviderName    string `json:"provider_name"`
			FacilityName    string `json:"facility_name"`
			EvidenceLoc     string `json:"evidence_location"`
		} `json:"claims"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || len(in.Claims) == 0 {
		http.Error(w, `{"error":"claims array required"}`, http.StatusBadRequest)
		return
	}
	if len(in.Claims) > 5000 {
		http.Error(w, `{"error":"max 5000 claims per batch"}`, http.StatusBadRequest)
		return
	}
	// Capitol Bridge policy item 4: once a dispute crosses the large-volume
	// threshold (>=100 claims), every claim line must carry the full
	// spreadsheet record, not just claim_number/cpt/amounts. Checked against
	// existing + this batch's count so the batch that CROSSES the threshold
	// is already held to the fuller standard (a batch that keeps the dispute
	// under threshold is exempt, matching "disputes with 100 claims or more").
	var existingClaims int
	_ = s.db.QueryRow(r.Context(),
		fmt.Sprintf(`SELECT coalesce(num_claims,0) FROM tenant_%s.cases WHERE id=$1`, sanitizeTenant(tenant)), caseID).
		Scan(&existingClaims)
	requireFull := false
	if vr := s.loadVolumeRules(r, tenant); vr != nil && existingClaims+len(in.Claims) >= vr.Threshold {
		requireFull = true
	}
	if requireFull {
		var missing []string
		for i, c := range in.Claims {
			var absent []string
			if c.PatientFirst == "" {
				absent = append(absent, "patient_first_name")
			}
			if c.PatientLast == "" {
				absent = append(absent, "patient_last_name")
			}
			if c.TypeOfService == "" {
				absent = append(absent, "type_of_service")
			}
			if c.DenialReason == "" {
				absent = append(absent, "denial_reason")
			}
			if c.DateOfService == "" {
				absent = append(absent, "date_of_service")
			}
			if c.DateSubmitted == "" {
				absent = append(absent, "date_claim_submitted")
			}
			if c.ProviderName == "" {
				absent = append(absent, "provider_name")
			}
			if c.FacilityName == "" {
				absent = append(absent, "facility_name")
			}
			if c.EvidenceLoc == "" {
				absent = append(absent, "evidence_location")
			}
			if len(absent) > 0 {
				missing = append(missing, fmt.Sprintf("line %d (%s): missing %s", i+1, c.ClaimNumber, strings.Join(absent, ", ")))
			}
			if len(missing) >= 20 {
				missing = append(missing, "… additional rows also incomplete")
				break
			}
		}
		if len(missing) > 0 {
			detailsJSON, _ := json.Marshal(missing)
			http.Error(w, fmt.Sprintf(`{"error":"large-volume dispute (Capitol Bridge policy item 4): every claim line requires the full spreadsheet record","details":%s}`,
				detailsJSON), http.StatusBadRequest)
			return
		}
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	defer tx.Rollback(r.Context())
	// A claim already on the case is updated from the line (a corrected spreadsheet uploaded again); a blank
	// cell leaves what it held. Only claims new to the case add to its count and billed amount.
	var billed int64
	added, updated := 0, 0
	for _, c := range in.Claims {
		if c.ClaimNumber == "" {
			continue
		}
		var inserted bool
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO public.case_claims (tenant, case_id, claim_number, cpt, billed_cents, paid_cents,
				disputed_cents, patient_first_name, patient_last_name, type_of_service, denial_reason,
				date_of_service, date_claim_submitted, date_of_denial, date_of_final_determination,
				provider_name, facility_name, evidence_location)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,nullif($12,'')::date,nullif($13,'')::date,
				nullif($14,'')::date,nullif($15,'')::date,$16,$17,$18)
			ON CONFLICT (tenant, case_id, claim_number) DO UPDATE SET
				cpt = coalesce(nullif(excluded.cpt,''), case_claims.cpt),
				billed_cents = CASE WHEN excluded.billed_cents > 0 THEN excluded.billed_cents ELSE case_claims.billed_cents END,
				paid_cents = CASE WHEN excluded.paid_cents > 0 THEN excluded.paid_cents ELSE case_claims.paid_cents END,
				disputed_cents = CASE WHEN excluded.disputed_cents > 0 THEN excluded.disputed_cents ELSE case_claims.disputed_cents END,
				patient_first_name = coalesce(nullif(excluded.patient_first_name,''), case_claims.patient_first_name),
				patient_last_name = coalesce(nullif(excluded.patient_last_name,''), case_claims.patient_last_name),
				type_of_service = coalesce(nullif(excluded.type_of_service,''), case_claims.type_of_service),
				denial_reason = coalesce(nullif(excluded.denial_reason,''), case_claims.denial_reason),
				date_of_service = coalesce(excluded.date_of_service, case_claims.date_of_service),
				date_claim_submitted = coalesce(excluded.date_claim_submitted, case_claims.date_claim_submitted),
				date_of_denial = coalesce(excluded.date_of_denial, case_claims.date_of_denial),
				date_of_final_determination = coalesce(excluded.date_of_final_determination, case_claims.date_of_final_determination),
				provider_name = coalesce(nullif(excluded.provider_name,''), case_claims.provider_name),
				facility_name = coalesce(nullif(excluded.facility_name,''), case_claims.facility_name),
				evidence_location = coalesce(nullif(excluded.evidence_location,''), case_claims.evidence_location)
			RETURNING (xmax = 0)`,
			tenant, caseID, c.ClaimNumber, c.CPT, c.BilledCents, c.PaidCents,
			c.DisputedCents, c.PatientFirst, c.PatientLast, c.TypeOfService, c.DenialReason,
			c.DateOfService, c.DateSubmitted, c.DateOfDenial, c.DateFinalDeterm,
			c.ProviderName, c.FacilityName, c.EvidenceLoc).Scan(&inserted); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, "claim "+c.ClaimNumber+": "+claimDBError(err)), http.StatusBadRequest)
			return
		}
		if inserted {
			added++
			billed += c.BilledCents
		} else {
			updated++
		}
	}
	if _, err := tx.Exec(r.Context(),
		fmt.Sprintf(`UPDATE tenant_%s.cases SET num_claims = (SELECT count(*) FROM public.case_claims WHERE tenant=$3 AND case_id=$4),
			disputed_amount_cents = coalesce(disputed_amount_cents,0)+$2, updated_at=now() WHERE id=$1`,
			sanitizeTenant(tenant)), caseID, billed, tenant, caseID); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	// Program rules (claims.imported) fire BEFORE commit so block_request is a
	// real rejection (the transaction rolls back — no partial import).
	if blocked, msg := s.fireEventRules(r, tenant, "claims.imported", map[string]any{
		"case_id": caseID, "line_count": len(in.Claims), "billed_cents": billed,
		"tenant": tenant,
	}); blocked {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, msg), http.StatusConflict)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	// large-volume disputes can trip the escalation trigger too
	var disputed int64
	_ = s.db.QueryRow(r.Context(),
		fmt.Sprintf(`SELECT coalesce(disputed_amount_cents,0) FROM tenant_%s.cases WHERE id=$1`, sanitizeTenant(tenant)), caseID).Scan(&disputed)
	s.escalationTrigger(r, tenant, caseID, disputed)
	s.sendLargeVolumePolicy(r, tenant, caseID) // the import that takes a dispute to 100 claims sends the policy
	s.logActivity(r.Context(), tenant, caseID, "CLAIMS_IMPORT",
		fmt.Sprintf("%d claim lines imported: %d new ($%d.%02d billed), %d updated", len(in.Claims), added, billed/100, billed%100, updated))
	s.logAudit(r.Context(), tenant, caseID, "CLAIMS_IMPORTED", map[string]any{
		"by": r.Context().Value(ctxPrincipal{}).(principal).Subject, "line_count": len(in.Claims),
		"billed_cents": billed, "full_record_required": requireFull,
	})
	resp := map[string]any{"imported": added + updated, "added": added, "updated": updated}
	// Adopted Capitol Bridge large-volume policy (v01.01.2026): evaluated on
	// every import when the tenant has it enabled; violations land on the
	// case record + activity stream.
	if vc := s.checkVolumeRules(r, tenant, caseID); vc != nil {
		resp["volume_check"] = vc
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) listClaims(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	rows, err := s.queryRows(r, `
		SELECT claim_number, cpt, billed_cents, paid_cents, disputed_cents,
		       patient_first_name, patient_last_name, type_of_service, denial_reason,
		       date_of_service, date_claim_submitted, date_of_denial, date_of_final_determination,
		       provider_name, facility_name, evidence_location, created_at, status,
		       ineligible_reason, ineligible_by, ineligible_at
		FROM public.case_claims WHERE tenant=$1 AND case_id=$2 ORDER BY claim_number LIMIT 500`,
		tenant, caseID)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"claims": rows, "note": "first 500 lines; export via reports for full sets"})
}

// ---- Pre-case intake (G12) ---------------------------------------------------

// createIntake opens a pre-case intake request (INSTRUCTURED = packet
// requested, awaiting docs/fee). outreach_at anchors the refund window AND
// the day-13 completeness gate. filing_party_type records who files —
// AHCA 2026: almost always PROVIDER, but a health plan CAN file; the value
// mirrors the notification flow (the NON-filing party receives the plan
// notification packet).
func (s *server) createIntake(w http.ResponseWriter, r *http.Request) {
	// CASE_MANAGER removed, PM added, per the "reviewer only reviews"
	// follow-up: opening a new intake is a creation action, not a review
	// one -- reviewer keeps advanceIntake (working an existing intake)
	// but not this. TENANT_ADMIN added back -- see reportsReadRoles
	// (casemgmt.go) for why.
	// CASE_MANAGER is back: the SOP has the Admin send the submission
	// instructions, and that is what opening an intake does.
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, "CASE_MANAGER", "PM", "FEDERAL_ADMIN", "PLATFORM_ADMIN", "TENANT_ADMIN", serviceRole) {
		http.Error(w, `{"error":"forbidden: requires CASE_MANAGER, PM, FEDERAL_ADMIN, or PLATFORM_ADMIN"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	var in struct {
		Email               string        `json:"email"`
		ContactName         string        `json:"contact_name"`
		Org                 string        `json:"org"`
		Notes               string        `json:"notes"`
		FilingPartyType     string        `json:"filing_party_type"` // PROVIDER|HEALTH_PLAN (default PROVIDER)
		DisputedAmountCents int64         `json:"disputed_amount_cents"`
		QPACents            int64         `json:"qpa_cents"`    // federal NSA tenants only — programmed tenants use disputed_amount_cents
		ServiceLine         string        `json:"service_line"` // programmed tenants only — the real case gets this at creation; legacy federal intake_requests rows have no such column (service_line is captured later, when staff open the real case via "New dispute")
		Packet              *filingPacket `json:"packet"`       // the filing packet form, when staff took the packet by phone/email (filing_packet.go)
		// The side the dispute is against and where its notices go (the intake page requires them; the assistant's
		// chat intake does not ask yet). Checked and recorded whenever given -- here or in the packet form.
		OtherPartyName  string `json:"other_party_name"`
		OtherPartyEmail string `json:"other_party_email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": decodeProblem(err)})
		return
	}
	if in.Email == "" {
		http.Error(w, `{"error":"email required"}`, http.StatusBadRequest)
		return
	}
	if msg := disputedAmountProblem(in.DisputedAmountCents, false); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": msg})
		return
	}
	fpt := strings.ToUpper(strings.TrimSpace(in.FilingPartyType))
	if fpt == "" {
		fpt = "PROVIDER"
	}
	if fpt != "PROVIDER" && fpt != "HEALTH_PLAN" {
		http.Error(w, `{"error":"filing_party_type must be PROVIDER or HEALTH_PLAN"}`, http.StatusBadRequest)
		return
	}
	if packetRejected(w, in.Packet) {
		return
	}
	rsp := in.Packet.otherParty(respondent{Side: otherSide(fpt), Name: in.OtherPartyName, Email: in.OtherPartyEmail})
	named := rsp.Name != "" || rsp.Email != ""
	if named {
		if msg := rsp.check(); msg != "" {
			http.Error(w, `{"error":"`+jsonSafe(msg)+`"}`, http.StatusBadRequest)
			return
		}
		if msg := emailReachMsg(r.Context(), "the other party's email", rsp.Email); rsp.Email != "" && msg != "" {
			http.Error(w, `{"error":"`+jsonSafe(msg)+`"}`, http.StatusBadRequest)
			return
		}
	}

	// Programmed tenants (FL AHCA CDR today): the Filing Party has always
	// reached Capitol Bridge by phone or email, never a self-service web
	// form (confirmed against the source documents) -- so staff processing
	// that inbound request here IS the real, standard intake moment. It
	// creates the real case immediately (startAhcaCase, shared with the
	// public no-login front door) instead of a lightweight intake_requests
	// row that would otherwise need a separate manual CONVERTED-linking
	// step later, and that never gets a case number of its own at all.
	if cfg := s.loadProgram(r, tenant); cfg != nil {
		caseID, caseNumber, err := s.startAhcaCase(r, tenant, cfg, in.Email, in.ContactName, in.Org, fpt, in.DisputedAmountCents, in.ServiceLine)
		if err != nil {
			if isUniqueViolation(err) {
				http.Error(w, `{"error":"case_number already exists — retry"}`, http.StatusConflict)
				return
			}
			http.Error(w, `{"error":"case creation failed"}`, http.StatusBadGateway)
			return
		}
		staff := r.Context().Value(ctxPrincipal{}).(principal)
		s.fileWithPacket(r, tenant, caseID, in.Packet, displayName(staff))
		if named {
			s.recordRespondent(r, tenant, caseID, rsp)
		}
		// Reflect the payment gate honestly to staff: when the program
		// charges an initial fee the case sits AWAITING_PAYMENT until the
		// party settles (case number/upload link release on payment).
		var st string
		_ = s.db.QueryRow(r.Context(), fmt.Sprintf(
			`SELECT status FROM tenant_%s.cases WHERE id=$1`, sanitizeTenant(tenant)), caseID).Scan(&st)
		writeJSON(w, http.StatusCreated, map[string]any{
			"case_id": caseID, "case_number": caseNumber, "status": st,
			"payment_required":  st == "AWAITING_PAYMENT",
			"filing_party_type": fpt, "programmed": true,
		})
		return
	}

	var id string
	_ = s.db.QueryRow(r.Context(), `
		INSERT INTO public.intake_requests (tenant, email, contact_name, org, notes, outreach_at, filing_party_type, qpa_cents)
		VALUES ($1,$2,$3,$4,$5, now(), $6, nullif($7,0)) RETURNING id`,
		tenant, in.Email, in.ContactName, in.Org, in.Notes, fpt, in.QPACents).Scan(&id)
	// The programmed-tenant branch above is already audited inside
	// startAhcaCase (CASE_INTAKE_OPENED); this is the legacy intake row.
	// The insert error is swallowed above, so only audit a row that exists.
	if id != "" {
		s.logAudit(r.Context(), tenant, "", "INTAKE_CREATED", map[string]any{
			"by": r.Context().Value(ctxPrincipal{}).(principal).Subject, "intake_id": id,
			"org": in.Org, "filing_party_type": fpt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"intake_id": id, "status": "INSTRUCTED", "filing_party_type": fpt})
}

// advanceIntake moves an intake through DOCS_RECEIVED → PACKET_COMPLETE →
// PAID → CONVERTED, or closes it CLOSED_REFUNDED (enforcing the program
// refund window when set) / INELIGIBLE.
//
// PACKET_COMPLETE is the statutory anchor (AHCA 2026): the 10-day initial
// review runs from COMPLETE-packet receipt, so the timestamp is written
// here and copied onto the case at CONVERTED as details.packet_complete_at —
// the basis the program's INITIAL_REVIEW clock config already references.
// The review clock never starts from payment or first submission.
func (s *server) advanceIntake(w http.ResponseWriter, r *http.Request) {
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, "CASE_MANAGER", "FEDERAL_ADMIN", "PLATFORM_ADMIN", serviceRole) {
		http.Error(w, `{"error":"forbidden: requires CASE_MANAGER, FEDERAL_ADMIN, or PLATFORM_ADMIN"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	id := chi.URLParam(r, "intakeId")
	var in struct {
		Status string `json:"status"`
		CaseID string `json:"case_id"` // required on CONVERTED
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Status == "" {
		http.Error(w, `{"error":"status required"}`, http.StatusBadRequest)
		return
	}
	// Whitelist + transition guard: free-text status writes would silently
	// corrupt the intake lifecycle (and bypass the PACKET_COMPLETE anchor).
	if !intakeStatuses[in.Status] {
		http.Error(w, fmt.Sprintf(`{"error":"status must be one of: %s"}`, intakeStatusList), http.StatusBadRequest)
		return
	}
	var current string
	if err := s.db.QueryRow(r.Context(),
		`SELECT status FROM public.intake_requests WHERE tenant=$1 AND id=$2`, tenant, id).Scan(&current); err != nil {
		http.Error(w, `{"error":"intake not found"}`, http.StatusNotFound)
		return
	}
	if intakeTerminal[current] {
		http.Error(w, fmt.Sprintf(`{"error":"intake is %s — terminal; open a new intake request to resubmit"}`, current), http.StatusConflict)
		return
	}
	// Rule engine: tenant-configured intake.advance rules can block a
	// transition (block_request) or attach notifications/activity. Facts are
	// the intake row plus the requested transition.
	{
		var outreach *time.Time
		var packetAt *time.Time
		_ = s.db.QueryRow(r.Context(),
			`SELECT outreach_at, packet_complete_at FROM public.intake_requests WHERE tenant=$1 AND id=$2`,
			tenant, id).Scan(&outreach, &packetAt)
		facts := map[string]any{
			"status": current, "to_status": in.Status, "packet_complete": packetAt != nil,
			"id": id, "tenant": tenant, "case_id": in.CaseID,
		}
		if outreach != nil {
			facts["days_since_outreach"] = int(time.Since(*outreach).Hours() / 24)
		}
		if blocked, msg := s.fireEventRules(r, tenant, "intake.advance", facts); blocked {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, msg), http.StatusConflict)
			return
		}
	}
	if in.Status == "CONVERTED" && in.CaseID == "" {
		http.Error(w, `{"error":"case_id required to convert"}`, http.StatusBadRequest)
		return
	}
	if in.Status == "PACKET_COMPLETE" {
		// Idempotent anchor: first completeness event wins; re-marks don't
		// restart the clock.
		if _, err := s.db.Exec(r.Context(), `
			UPDATE public.intake_requests SET status=$3, packet_complete_at=coalesce(packet_complete_at, now())
			WHERE tenant=$1 AND id=$2`, tenant, id, in.Status); err != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return
		}
		s.logAudit(r.Context(), tenant, "", "INTAKE_ADVANCED", map[string]any{
			"by": r.Context().Value(ctxPrincipal{}).(principal).Subject, "intake_id": id,
			"from_status": current, "to_status": in.Status,
		})
		writeJSON(w, http.StatusOK, map[string]string{"status": in.Status})
		return
	}
	if in.Status == "CONVERTED" {
		// Carry the filing party type, packet-complete anchor, and QPA
		// (federal NSA tenants only -- programmed tenants never reach this
		// branch) onto the case record so the review clock, notification
		// routing, and threshold/eligibility math all follow the case, not
		// the intake row that's about to become historical.
		var fpt string
		var packetAt *time.Time
		var qpaCents *int64
		_ = s.db.QueryRow(r.Context(),
			`SELECT filing_party_type, packet_complete_at, qpa_cents FROM public.intake_requests WHERE tenant=$1 AND id=$2`,
			tenant, id).Scan(&fpt, &packetAt, &qpaCents)
		var packetISO string
		if packetAt != nil {
			packetISO = packetAt.UTC().Format(time.RFC3339)
		}
		if _, err := s.db.Exec(r.Context(), fmt.Sprintf(`
			UPDATE tenant_%s.cases SET details = details || jsonb_build_object(
			  'filing_party_type', $2::text, 'packet_complete_at', $3::text),
			  qpa_cents = coalesce($4, qpa_cents), updated_at=now()
			WHERE id=$1`, sanitizeTenant(tenant)), in.CaseID, fpt, packetISO, qpaCents); err != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return
		}
	}
	if in.Status == "CLOSED_REFUNDED" {
		// refund window enforcement (G12 + fees.refund_window_days)
		if cfg := s.loadProgram(r, tenant); cfg != nil && cfg.Fees.RefundWindowDays > 0 {
			var outreach time.Time
			if err := s.db.QueryRow(r.Context(),
				`SELECT outreach_at FROM public.intake_requests WHERE tenant=$1 AND id=$2`, tenant, id).
				Scan(&outreach); err == nil &&
				time.Now().After(outreach.AddDate(0, 0, cfg.Fees.RefundWindowDays)) {
				http.Error(w, fmt.Sprintf(`{"error":"refund window (%d days) has closed"}`, cfg.Fees.RefundWindowDays), http.StatusConflict)
				return
			}
		}
	}
	_, err := s.db.Exec(r.Context(), `
		UPDATE public.intake_requests SET status=$3, case_id=$4
		WHERE tenant=$1 AND id=$2`, tenant, id, in.Status, in.CaseID)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	// case_id is only set on CONVERTED (in.CaseID is "" otherwise).
	s.logAudit(r.Context(), tenant, in.CaseID, "INTAKE_ADVANCED", map[string]any{
		"by": r.Context().Value(ctxPrincipal{}).(principal).Subject, "intake_id": id,
		"from_status": current, "to_status": in.Status,
	})
	writeJSON(w, http.StatusOK, map[string]string{"status": in.Status})
}

// listIntake shows every request to open a dispute, not just the legacy
// path: for non-programmed tenants that's only ever public.intake_requests
// (there's nothing else), but for programmed tenants (FL AHCA CDR) a
// request becomes a real case immediately (startAhcaCase) and so never
// gets an intake_requests row at all -- it would otherwise never appear
// here. Both are merged into one list, newest first, each row carrying
// "origin" so the UI knows which it's looking at (a real-case row has no
// intake lifecycle left to advance; it's just a link to the case).
func (s *server) listIntake(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	limit, offset := pageParams(r, 50, 500)
	rows, err := s.queryRows(r, `
		SELECT id, email, contact_name, org, status, outreach_at, case_id, created_at,
		       filing_party_type, packet_complete_at, NULL::text AS case_number,
		       NULL::bigint AS disputed_amount_cents, qpa_cents, 'legacy' AS origin,
		       NULL::text AS service_line
		FROM public.intake_requests WHERE tenant=$1 ORDER BY created_at DESC LIMIT 200`, tenant)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	if cfg := s.loadProgram(r, tenant); cfg != nil {
		// tenant_X.cases has no created_at column (only opened_at) -- this
		// query referenced created_at three times and has been failing on
		// every call since it was written, silently (queryRows just returns
		// an error that was swallowed by `if cerr == nil`), meaning no
		// real-case-origin row has EVER appeared in this merged list.
		// Confirmed live: a freshly-opened case's own row was absent here
		// despite satisfying the WHERE clause.
		caseRows, cerr := s.queryRows(r, fmt.Sprintf(`
			SELECT NULL::uuid AS id,
			       details->>'requester_email' AS email,
			       details->>'requester_contact_name' AS contact_name,
			       details->>'requester_org' AS org,
			       status,
			       opened_at AS outreach_at,
			       id AS case_id,
			       opened_at AS created_at,
			       coalesce(details->>'filing_party_type', 'PROVIDER') AS filing_party_type,
			       NULL::timestamptz AS packet_complete_at,
			       case_number,
			       disputed_amount_cents,
			       qpa_cents,
			       'case' AS origin,
			       service_line,
			       %s
			FROM tenant_%s.cases c
			WHERE details->>'requester_email' IS NOT NULL
			ORDER BY opened_at DESC LIMIT 200`, filedWithSQL(tenant), sanitizeTenant(tenant)))
		if cerr == nil {
			rows = append(rows, caseRows...)
		}
	}
	// legacy intake_requests and programmed-tenant cases come from two
	// different tables with no shared key to UNION on, so this can't be one
	// paginated SQL query the way accounts/leads/tasks are -- merge, sort,
	// then paginate the combined set in memory. Filtering after the merge
	// for the same reason: one status value, two sources with different
	// status vocabularies already normalized into the same "status" field
	// by the queries above.
	if status := r.URL.Query().Get("status"); status != "" {
		filtered := rows[:0]
		for _, row := range rows {
			if str(row["status"]) == status {
				filtered = append(filtered, row)
			}
		}
		rows = filtered
	}
	// ?filed_with=pdf|form|none: how the dispute was filed (2026-11-26).
	if fw := r.URL.Query().Get("filed_with"); fw != "" {
		filtered := rows[:0]
		for _, row := range rows {
			if str(row["packet_source"]) == fw {
				filtered = append(filtered, row)
			}
		}
		rows = filtered
	}
	// Search (?q=): same merged set, so it filters here too -- requester, contact, organization, case number,
	// status, service line, filing party.
	if t := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q"))); t != "" {
		filtered := rows[:0]
		for _, row := range rows {
			for _, k := range []string{"email", "contact_name", "org", "case_number", "status", "service_line", "filing_party_type"} {
				if strings.Contains(strings.ToLower(str(row[k])), t) {
					filtered = append(filtered, row)
					break
				}
			}
		}
		rows = filtered
	}
	sort.Slice(rows, func(i, j int) bool {
		ti, _ := rows[i]["created_at"].(time.Time)
		tj, _ := rows[j]["created_at"].(time.Time)
		return ti.After(tj)
	})
	// Rule-based next step per intake-pipeline row (computed from status and
	// timestamps already on the row — no extra queries). Case-origin rows are
	// covered by the case page's own next-action engine, so they're skipped.
	now := time.Now().UTC()
	for _, row := range rows {
		if str(row["origin"]) != "legacy" {
			continue
		}
		createdAt, _ := row["created_at"].(time.Time)
		packetAt, _ := row["packet_complete_at"].(time.Time)
		var packetPtr *time.Time
		if !packetAt.IsZero() {
			packetPtr = &packetAt
		}
		if step := recommendIntakeStep(str(row["status"]), createdAt, packetPtr, now); step != nil {
			row["next_step"] = step
		}
	}
	total := len(rows)
	end := offset + limit
	if end > total {
		end = total
	}
	page := []map[string]any{}
	if offset < total {
		page = rows[offset:end]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"intake": page, "total": total, "next_offset": nextOffset(offset, limit, total),
	})
}

// ---- Deliverables schedule (G7) ----------------------------------------------

// deliverables returns the program's contract deliverables with computed next
// due dates (weekly:MONDAY, monthly:10, case:EVENT).
func (s *server) listDeliverables(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	var raw []byte
	if err := s.db.QueryRow(r.Context(),
		`SELECT config->'deliverables' FROM public.program_rules WHERE tenant=$1`, tenant).
		Scan(&raw); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"deliverables": []any{}})
		return
	}
	var rules []deliverableRule
	_ = json.Unmarshal(raw, &rules)
	type dv struct {
		Name        string `json:"name"`
		ContractRef string `json:"contract_ref"`
		DueRule     string `json:"due_rule"`
		Format      string `json:"format"`
		NextDue     string `json:"next_due"`
	}
	out := []dv{}
	now := time.Now()
	// The contract's own dates drive the contract-level deliverables.
	contract := map[string]string{}
	var craw []byte
	if s.db.QueryRow(r.Context(),
		`SELECT coalesce(config->'contract','{}'::jsonb) FROM public.program_rules WHERE tenant=$1`, tenant).Scan(&craw) == nil {
		_ = json.Unmarshal(craw, &contract)
	}
	for _, d := range rules {
		next := ""
		switch {
		case len(d.DueRule) > 7 && d.DueRule[:7] == "weekly:":
			want := map[string]time.Weekday{"MONDAY": time.Monday, "TUESDAY": time.Tuesday, "WEDNESDAY": time.Wednesday, "THURSDAY": time.Thursday, "FRIDAY": time.Friday}[d.DueRule[7:]]
			delta := (int(want) - int(now.Weekday()) + 7) % 7
			if delta == 0 {
				delta = 7
			}
			next = now.AddDate(0, 0, delta).Format("2006-01-02")
		case len(d.DueRule) > 8 && d.DueRule[:8] == "monthly:":
			var day int
			fmt.Sscanf(d.DueRule[8:], "%d", &day)
			cand := time.Date(now.Year(), now.Month(), day, 0, 0, 0, 0, time.UTC)
			if cand.Before(now) {
				cand = cand.AddDate(0, 1, 0)
			}
			next = cand.Format("2006-01-02")
		case strings.HasPrefix(d.DueRule, "contract:"):
			next = contractDue(d.DueRule, contract)
			if next == "" {
				next = "set the contract dates"
				if d.DueRule == "contract:standing" {
					next = "standing"
				}
			}
		case strings.HasPrefix(d.DueRule, "case:"):
			next = "per case"
		default:
			next = "event-driven"
		}
		out = append(out, dv{d.Name, d.ContractRef, d.DueRule, d.Format, next})
	}
	// persisted deliverable instances (status + delivery timestamps) --
	// sorted by when it was actually delivered, not by due date: this is a
	// delivery HISTORY, and due_date DESC put next-due-soonest items above
	// ones delivered just now, which read as backwards live.
	rows, _ := s.queryRows(r, fmt.Sprintf(`
		SELECT d.name, d.case_id, c.case_number, d.due_date::text AS due_date, d.hard_due_date::text AS hard_due_date,
		       d.status, d.delivered_at, coalesce(d.timeliness,'') AS timeliness, coalesce(d.period,'') AS period,
		       coalesce(d.contract_ref,'') AS contract_ref
		FROM public.deliverables d LEFT JOIN tenant_%s.cases c ON c.id::text = d.case_id
		WHERE d.tenant=$1 ORDER BY (d.status='DUE') DESC, d.delivered_at DESC NULLS LAST, d.due_date DESC LIMIT 500`,
		sanitizeTenant(tenant)), tenant)
	resp := map[string]any{"deliverables": out, "history": rows, "contract": contract}
	if cfg := s.loadProgram(r, tenant); cfg != nil {
		resp["outstanding"] = s.outstandingDeliverables(r, tenant, cfg)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) submitDeliverable(w http.ResponseWriter, r *http.Request) {
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, "CASE_MANAGER", "PM", "FEDERAL_ADMIN", "PLATFORM_ADMIN", serviceRole) {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	var in struct {
		Name    string `json:"name"`
		CaseID  string `json:"case_id"`
		DueRule string `json:"due_rule"`
		DueDate string `json:"due_date"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Name == "" {
		http.Error(w, `{"error":"name required"}`, http.StatusBadRequest)
		return
	}
	if in.DueRule == "" {
		in.DueRule = "adhoc"
	}
	// A calendar report has a DUE entry for its period (sweepReportDeliverables):
	// delivering it closes the oldest open one, graded against its due date.
	if in.CaseID == "" {
		if res, err := s.db.Exec(r.Context(), `
			UPDATE public.deliverables SET status='DELIVERED', delivered_at=now(),
			       timeliness = CASE WHEN current_date <= due_date THEN 'ON_TIME' ELSE 'BREACH' END
			WHERE id = (SELECT id FROM public.deliverables
			            WHERE tenant=$1 AND name=$2 AND status='DUE' ORDER BY due_date LIMIT 1)`, tenant, in.Name); err == nil && res.RowsAffected() > 0 {
			s.logAudit(r.Context(), tenant, "", "DELIVERABLE_SUBMITTED", map[string]any{
				"by": r.Context().Value(ctxPrincipal{}).(principal).Subject, "name": in.Name, "closed_due_entry": true})
			writeJSON(w, http.StatusOK, map[string]string{"status": "DELIVERED"})
			return
		}
	}
	_, insErr := s.db.Exec(r.Context(), `
		INSERT INTO public.deliverables (tenant, name, due_rule, case_id, due_date, status, delivered_at)
		VALUES ($1,$2,$3,nullif($4,''),nullif($5,'')::date,'DELIVERED',now())
		ON CONFLICT (tenant, name, case_id) DO UPDATE SET status='DELIVERED', delivered_at=now()`,
		tenant, in.Name, in.DueRule, in.CaseID, in.DueDate)
	// Response unchanged (pre-existing behavior), but only audit a write that landed.
	if insErr == nil {
		s.logAudit(r.Context(), tenant, in.CaseID, "DELIVERABLE_SUBMITTED", map[string]any{
			"by": r.Context().Value(ctxPrincipal{}).(principal).Subject, "name": in.Name,
			"due_rule": in.DueRule, "due_date": in.DueDate,
		})
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "DELIVERED"})
}

// ---- Agency opt-out (G14) -----------------------------------------------------

func (s *server) recordOptOut(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, "ATTORNEY", "FEDERAL_ADMIN", "PLATFORM_ADMIN", serviceRole) {
		http.Error(w, `{"error":"forbidden: requires ATTORNEY, FEDERAL_ADMIN, or PLATFORM_ADMIN"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	var in struct {
		Eligible  bool   `json:"eligible"` // plan eligible to opt out of the state process
		Rationale string `json:"rationale"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	// opt_out_decisions carries no FK back to the case row, so without this
	// check a nonexistent case id would still insert a decision and return
	// 200. Looked up once here and reused below for the workflow signal.
	var caseNumber string
	if err := s.db.QueryRow(r.Context(),
		fmt.Sprintf(`SELECT case_number FROM tenant_%s.cases WHERE id=$1`, sanitizeTenant(tenant)), caseID).Scan(&caseNumber); err != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	_, optOutErr := s.db.Exec(r.Context(), `
		INSERT INTO public.opt_out_decisions (tenant, case_id, eligible, rationale, decided_by)
		VALUES ($1,$2,$3,$4,$5)`, tenant, caseID, in.Eligible, in.Rationale, p.Subject)
	// The case closes as "Plan Opt-Out" when the Opt-Out Determination Letter has been sent (SOP 4), which the
	// workflow sets. Closing it here, on the decision, skipped the letter: a closed case has no next step.
	// Auto-signal the case's program workflow -- recordOptOut IS the
	// Attorney's opt-out decision the workflow is waiting on, same
	// dedicated-endpoint correspondence as checkEligibility's auto-signal.
	wfID := fmt.Sprintf("AHCA-%s-%s", strings.ToUpper(tenant), caseNumber)
	_ = s.sigCase(r.Context(), tenant, caseID, wfID, "PLAN_OPT_OUT", map[string]any{"eligible": in.Eligible})
	if in.Eligible {
		s.markProgramDate(r.Context(), tenant, caseID, "opt_out_decided_at") // the Opt-Out letter is due by the next business day
	}
	s.logActivity(r.Context(), tenant, caseID, "OPT_OUT_DECISION",
		fmt.Sprintf("Opt-out eligibility: %v%s (by %s)", in.Eligible, orDash(" — "+in.Rationale), p.Subject))
	// Response unchanged (pre-existing behavior), but only audit a decision that was persisted.
	if optOutErr == nil {
		s.logAudit(r.Context(), tenant, caseID, "OPT_OUT_DECIDED", map[string]any{
			"by": p.Subject, "eligible": in.Eligible, "rationale": truncate(in.Rationale, 500),
			"workflow_id": wfID,
		})
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "recorded"})
}

// ---- FL AHCA lifecycle semantics (AHCA answers, 2026) -------------------------

// Intake lifecycle: valid statuses and the terminal set that locks the row.
var intakeStatuses = map[string]bool{
	"DOCS_RECEIVED": true, "PACKET_COMPLETE": true, "PAID": true,
	"CONVERTED": true, "INELIGIBLE": true, "CLOSED_REFUNDED": true,
}
var intakeTerminal = map[string]bool{"CONVERTED": true, "INELIGIBLE": true, "CLOSED_REFUNDED": true}

const intakeStatusList = "DOCS_RECEIVED, PACKET_COMPLETE, PAID, CONVERTED, INELIGIBLE, CLOSED_REFUNDED"

// decidedEnoughForInvoiceRest: internal statuses from which "all invoices
// paid" may rest a case at Decided - Invoice Paid. Without this guard an
// early fee invoice closing mid-review would prematurely mark the case
// complete.
//
// Only once AHCA's Final Order is issued (SOP: the invoice cycle begins with the Final Order). It used to accept any
// status naming a "Determination", and "QA Final Determination" -- the PM's QA, before anything has gone to AHCA --
// is one: paying the review invoice then closed a case mid-way. Costs paid before the Final Order close the case when
// it is recorded (setDualStatus).
func decidedEnoughForInvoiceRest(internal string) bool {
	switch internal {
	case "Final Order Issued":
		return true
	}
	return false
}

// terminalInternalStatuses: the ONLY ways a case is closed per AHCA — Plan
// Opt-Out, Ineligible, Dismissed, Withdrawn. A completed case is NOT closed;
// it rests at decidedInvoicePaidStatus.
var terminalInternalStatuses = map[string]bool{
	"Plan Opt-Out": true, "Ineligible": true, "Dismissed": true, "Withdrawn": true,
}

const decidedInvoicePaidStatus = "Decided - Invoice Paid" // the earlier resting status; still recognised

// invoicePaidStatus / invoicePaidAgencyStatus: the SOP's closure -- "A case
// closes when the review costs are paid (Internal Status = Invoice Paid,
// FL AHCA Status = Closed)".
const (
	invoicePaidStatus       = "Invoice Paid"
	invoicePaidAgencyStatus = "Closed"
)

// maybeMarkDecidedInvoicePaid sets the completed-case resting status when the
// last open receivable on a decided case is paid. AHCA: closure is reserved
// for opt-out/ineligible/dismissed/withdrawn — payment completion is its own
// terminal-but-not-closed state.
func (s *server) maybeMarkDecidedInvoicePaid(r *http.Request, tenant, caseID string) {
	var open int
	var internal string
	if err := s.db.QueryRow(r.Context(), `
		SELECT count(*) FILTER (WHERE status='OPEN') FROM public.invoices
		WHERE tenant=$1 AND case_id=$2`, tenant, caseID).Scan(&open); err != nil || open > 0 {
		return
	}
	if err := s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT coalesce(internal_status,'') FROM tenant_%s.cases WHERE id=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&internal); err != nil {
		return
	}
	if terminalInternalStatuses[internal] || internal == decidedInvoicePaidStatus || internal == invoicePaidStatus || !decidedEnoughForInvoiceRest(internal) {
		return // already terminal, already closed, or not yet decided
	}
	_, _ = s.db.Exec(r.Context(), fmt.Sprintf(
		`UPDATE tenant_%s.cases SET internal_status=$2, agency_status=$3, updated_at=now() WHERE id=$1`,
		sanitizeTenant(tenant)), caseID, invoicePaidStatus, invoicePaidAgencyStatus)
	s.logActivity(r.Context(), tenant, caseID, "CASE_COMPLETED",
		"All review costs paid — case closed (Internal Status: Invoice Paid, FL AHCA Status: Closed)")
}

// sweepIntakeDay13: AHCA completeness gate — an RFI may ride with the
// acceptance letter, but if the documentation hasn't arrived by the
// configured day after outreach, the case is found incomplete and an
// ineligibility letter is requested. Runs hourly (main.go); idempotent.
//
// RULE-ENGINE DRIVEN: the threshold day, source statuses, target status, and
// notification template come from the tenant's config (rules[] with event
// "sweep.intake"); the constants below are only the fallback when no rule
// is configured. Changing the gate from 13 days to anything else is a config
// edit, not a deploy.
func (s *server) sweepIntakeDay13() int {
	// Defaults (AHCA 2026) — overridable per tenant via rules config.
	thresholdDays, sourceStatuses := 13, []string{"INSTRUCTED", "DOCS_RECEIVED"}
	targetStatus, notifyBody := "INELIGIBLE",
		"Intake {{id}} ({{email}}) found incomplete at day {{days}} — issue ineligibility letter"

	// Tenants with no program config (federal NSA) have no intake gate at all.
	var tenantRules []struct {
		tenant string
		rule   Rule
	}
	rows0, err := s.db.Query(context.Background(),
		`SELECT tenant, config FROM public.program_rules WHERE config->'rules' IS NOT NULL`)
	if err != nil {
		return 0
	}
	type ruleCfg struct {
		days     int
		sources  []string
		target   string
		template string
	}
	perTenant := map[string]ruleCfg{}
	for rows0.Next() {
		var tn string
		var raw []byte
		if rows0.Scan(&tn, &raw) != nil {
			continue
		}
		var cfg struct {
			Rules []Rule `json:"rules"`
		}
		if json.Unmarshal(raw, &cfg) != nil {
			continue
		}
		for _, ru := range cfg.Rules {
			if ru.Event != "sweep.intake" || !ru.active() {
				continue
			}
			rc := ruleCfg{days: thresholdDays, sources: sourceStatuses, target: targetStatus, template: notifyBody}
			for _, c := range ru.Conditions {
				if c.Field == "days_since_outreach" {
					if f, ok := toFloat(c.Value); ok {
						rc.days = int(f)
					}
				}
				if c.Field == "status" && c.Op == "in" {
					if list, ok := c.Value.([]any); ok {
						rc.sources = rc.sources[:0]
						for _, it := range list {
							rc.sources = append(rc.sources, fmt.Sprint(it))
						}
					}
				}
			}
			for _, a := range ru.Actions {
				if a.Type == "set_status" && a.Params["status"] != nil {
					rc.target = fmt.Sprint(a.Params["status"])
				}
				if a.Type == "notify" && a.Params["body"] != nil {
					rc.template = fmt.Sprint(a.Params["body"])
				}
			}
			perTenant[tn] = rc
			tenantRules = append(tenantRules, struct {
				tenant string
				rule   Rule
			}{tn, ru})
		}
	}
	rows0.Close()
	_ = tenantRules

	total := 0
	for tenant, rc := range perTenant {
		rows, err := s.db.Query(context.Background(), fmt.Sprintf(`
			UPDATE public.intake_requests
			SET status=$3
			WHERE tenant=$1 AND status = ANY($4)
			  AND packet_complete_at IS NULL
			  AND outreach_at < now() - ($2 || ' days')::interval
			RETURNING id, email`), tenant, fmt.Sprint(rc.days), rc.target, rc.sources)
		if err != nil {
			continue
		}
		type hit struct{ id, email string }
		var hits []hit
		for rows.Next() {
			var h hit
			if rows.Scan(&h.id, &h.email) == nil {
				hits = append(hits, h)
			}
		}
		rows.Close()
		for _, h := range hits {
			body := expandTemplate(rc.template, map[string]any{
				"id": h.id, "email": h.email, "days": rc.days, "tenant": tenant})
			// Staff-facing notification so the ineligibility letter is drafted
			// and sent (letter content needs the program's DOCX template).
			_, _ = s.db.Exec(context.Background(), `
				INSERT INTO public.notifications (tenant, user_sub, type, body)
				VALUES ($1,'*','SLA_BREACH',$2)`, tenant, body)
		}
		total += len(hits)
	}
	return total
}

// ---- Large-volume claim dispute rules (Capitol Bridge policy v01.01.2026) ----

type volumeRules struct {
	Enabled   bool `json:"enabled"`
	Threshold int  `json:"large_volume_threshold_claims"`
	SingleCPT bool `json:"single_cpt_per_dispute"`
	Caps      map[string]struct {
		PerDispute   int `json:"max_claims_per_dispute"`
		Rolling14Day int `json:"max_claims_per_rolling_14_days"`
	} `json:"caps"`
}

func (s *server) loadVolumeRules(r *http.Request, tenant string) *volumeRules {
	var raw []byte
	if err := s.db.QueryRow(r.Context(),
		`SELECT config->'volume_rules' FROM public.program_rules WHERE tenant=$1`, tenant).Scan(&raw); err != nil {
		return nil
	}
	var vr volumeRules
	if json.Unmarshal(raw, &vr) != nil || !vr.Enabled || vr.Threshold <= 0 {
		return nil
	}
	return &vr
}

// checkVolumeRules evaluates the adopted Capitol Bridge large-volume policy
// against a case after a claims import. Violations are recorded on the case
// (details.volume_violations) and the activity stream; disposition per policy
// is INELIGIBLE with resubmission permitted, decided by staff at review.
func (s *server) checkVolumeRules(r *http.Request, tenant, caseID string) map[string]any {
	vr := s.loadVolumeRules(r, tenant)
	if vr == nil {
		return nil
	}
	var numClaims int
	var providerID, medReview string
	if err := s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT coalesce(num_claims,0), coalesce(provider_id,''),
		        coalesce(details->>'requires_medical_review','')
		 FROM tenant_%s.cases WHERE id=$1`, sanitizeTenant(tenant)), caseID).
		Scan(&numClaims, &providerID, &medReview); err != nil {
		return nil
	}
	if numClaims < vr.Threshold {
		return map[string]any{"large_volume": false, "claims": numClaims}
	}

	capKey := "no_medical_review"
	if medReview == "true" || medReview == "yes" {
		capKey = "medical_review"
	}
	caps := vr.Caps[capKey]
	var violations []string

	if caps.PerDispute > 0 && numClaims > caps.PerDispute {
		violations = append(violations, fmt.Sprintf(
			"%d claims exceeds the %d-claim per-dispute cap (%s)", numClaims, caps.PerDispute, capKey))
	}
	// One CPT code per dispute (claims without a CPT don't count against).
	if vr.SingleCPT {
		var distinct int
		_ = s.db.QueryRow(r.Context(), `
			SELECT count(DISTINCT nullif(cpt,'')) FROM public.case_claims
			WHERE tenant=$1 AND case_id=$2`, tenant, caseID).Scan(&distinct)
		if distinct > 1 {
			violations = append(violations, fmt.Sprintf(
				"%d distinct CPT codes — large-volume disputes are limited to one CPT code per dispute", distinct))
		}
	}
	// Rolling 14-day submission cap across the filing party's disputes.
	if caps.Rolling14Day > 0 && providerID != "" {
		var rolling int
		_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`
			SELECT coalesce(sum(num_claims),0) FROM tenant_%s.cases
			WHERE provider_id=$1 AND opened_at > now() - interval '14 days'`,
			sanitizeTenant(tenant)), providerID).Scan(&rolling)
		if rolling > caps.Rolling14Day {
			violations = append(violations, fmt.Sprintf(
				"%d claims submitted by this filing party in a 14-day window exceeds the %d-claim cap (%s)",
				rolling, caps.Rolling14Day, capKey))
		}
	}

	result := map[string]any{
		"large_volume": true, "claims": numClaims, "review_class": capKey,
		"violations": violations, "policy": "Capitol Bridge v01.01.2026",
		"disposition": "INELIGIBLE (resubmission permitted once cured)",
	}
	vj, _ := json.Marshal(map[string]any{
		"volume_checked_at": time.Now().UTC().Format(time.RFC3339),
		"volume_violations": violations,
		"volume_large":      true,
	})
	_, _ = s.db.Exec(r.Context(), fmt.Sprintf(
		`UPDATE tenant_%s.cases SET details = details || $2::jsonb, updated_at=now() WHERE id=$1`,
		sanitizeTenant(tenant)), caseID, string(vj))
	if len(violations) > 0 {
		s.logActivity(r.Context(), tenant, caseID, "VOLUME_RULE_VIOLATION",
			fmt.Sprintf("Large-volume policy: %s — per policy the dispute is ineligible; resubmission permitted once cured",
				strings.Join(violations, "; ")))
	}
	return result
}

// claimDBError: a claim line the database refused, in words (a date or an amount it could not read).
func claimDBError(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "date/time") || strings.Contains(msg, "type date"):
		return "a date could not be read (use YYYY-MM-DD or MM/DD/YYYY)"
	case strings.Contains(msg, "out of range"):
		return "an amount is too large"
	}
	return "it could not be saved"
}

// filedWithSQL: how a case was filed, for the intake list and the case page (2026-11-26) -- "pdf" (the filer
// uploaded their filled packet PDF), "form" (the packet was typed into the online form), "none" (no packet) -- from
// the case itself, so cases filed before details.packet_source was recorded read right too; and filing_docs, how
// many documents the filing side sent with it (supporting documents, by the filer or their TPA/plan login).
func filedWithSQL(tenant string) string {
	t := sanitizeTenant(tenant)
	return fmt.Sprintf(`coalesce(c.details->>'packet_source',
			         CASE WHEN EXISTS (SELECT 1 FROM tenant_%[1]s.documents d WHERE d.case_id=c.id AND d.filename='Filing packet (as uploaded by the filer).pdf') THEN 'pdf'
			              WHEN c.details ? 'packet_provider_type' THEN 'form' ELSE 'none' END) AS packet_source,
			       (SELECT count(*) FROM tenant_%[1]s.documents d WHERE d.case_id=c.id AND d.folder='INTAKE'
			          AND coalesce(d.uploaded_by,'') NOT LIKE 'lettergen:%%' AND d.filename NOT LIKE 'Eligibility Checklist%%'
			          AND d.filename NOT LIKE 'Filing packet%%' AND d.filename <> 'Appointment of representative letter.pdf') AS filing_docs`, t)
}
