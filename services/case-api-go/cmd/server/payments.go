// Author: Patrick Munis at newwave
package main

// Card payment collection via Stripe Checkout, implemented against the Stripe
// REST API directly (no SDK dependency): form-encoded POSTs with the secret
// key, webhook signature verified with HMAC-SHA256 per Stripe's scheme.
//
// Flow: staff issues an invoice -> POST /invoices/{id}/checkout creates a
// Checkout Session and persists a PENDING payment row -> payer completes
// checkout on Stripe-hosted page -> Stripe calls /api/webhooks/stripe ->
// signature verified -> invoice marked PAID with the payment intent as
// remittance ref -> financial_events row written -> activity timeline entry.
// Refunds: refunds.go (POST /v1/refunds for this fee's amount when staff refunds a card-paid
// invoice; refund.* and charge.refunded webhooks confirm it).

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	tb_types "github.com/tigerbeetle/tigerbeetle-go/pkg/types"
)

// acctStripeClearing is the ledger account card payments land in; settlement
// moves funds clearing -> escrow (and refunds move escrow -> clearing), so the
// TigerBeetle ledger stays the source of truth for money movement even when
// the collection rail is Stripe.
const acctStripeClearing uint32 = 6000

// postPaymentLedger posts the double-entry leg of a card payment/refund to
// the tenant's TigerBeetle ledger. Idempotent via a deterministic transfer id
// (sha256 of payment_intent + direction), so Stripe webhook retries are safe.
// Fail-open with an error log: the payment itself is already real; a missing
// ledger leg is caught by dashboard reconciliation (payments vs TB balances).
// paymentLeg is the accounts and transfer id of a payment's ledger leg
// (clearing -> escrow; a refund reverses it). The ledger backfill uses the
// same, so a replayed payment and a live one are the same transfer.
func paymentLeg(paymentIntent, party string, refund bool) (debit, credit ledgerAcct, id tb_types.Uint128) {
	debit, credit = ledgerAcct{acctStripeClearing, ""}, ledgerAcct{acctEscrowTrustHeld, party}
	if refund {
		debit, credit = credit, debit
	}
	return debit, credit, ledgerTransferID(paymentLegKey(paymentIntent, refund))
}

func paymentLegKey(paymentIntent string, refund bool) string {
	return fmt.Sprintf("stripe:%s:%v", paymentIntent, refund)
}

func (s *server) postPaymentLedger(tenant, caseID, paymentIntent, party string, amount uint64, refund bool) {
	if s.tb == nil || paymentIntent == "" {
		return
	}
	debit, credit, id := paymentLeg(paymentIntent, party, refund)
	res, err := s.postLedger(tenant, debit, credit, tb_types.Transfer{ID: id, Amount: tb_types.ToUint128(amount)})
	if err != nil {
		slog.Error("ledger leg failed for stripe payment", "pi", paymentIntent, "err", err)
		return
	}
	for _, r := range res {
		if r.Result != tb_types.TransferOK && r.Result != tb_types.TransferExists {
			slog.Error("ledger rejected stripe transfer", "pi", paymentIntent, "result", r.Result.String())
		}
	}
}

var stripeHTTP = &http.Client{Timeout: 30 * time.Second}

// stripePost calls the Stripe API with form-encoded params, through the
// stripe circuit breaker: a Stripe outage trips the breaker after 3
// consecutive failures and subsequent calls fail fast (ErrBreakerOpen) for
// 30s instead of stacking 30s timeouts. Callers surface 503-with-retry to
// the user; the invoice stays OPEN, so nothing is lost.
func (s *server) stripePost(path string, form url.Values) (map[string]any, error) {
	return s.stripePostIdem(path, form, "")
}

// stripePostIdem is stripePost with an Idempotency-Key: a retry of the same request (a timeout, a double submit)
// gets Stripe's first answer back instead of doing it twice.
func (s *server) stripePostIdem(path string, form url.Values, idemKey string) (map[string]any, error) {
	if s.cfg.StripeSecret == "" {
		return nil, fmt.Errorf("card payments not configured (STRIPE_SECRET_KEY unset)")
	}
	var out map[string]any
	var clientErr *stripeHTTPError // 4xx: our request's fault — returned to the caller, never trips the breaker
	err := stripeBreaker.do(func() error {
		req, err := http.NewRequest("POST", "https://api.stripe.com"+path, strings.NewReader(form.Encode()))
		if err != nil {
			return err
		}
		if idemKey != "" {
			req.Header.Set("Idempotency-Key", idemKey) // a retry gets Stripe's first answer, never a second charge
		}
		req.SetBasicAuth(s.cfg.StripeSecret, "")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := stripeHTTP.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if err := json.Unmarshal(body, &out); err != nil {
			return fmt.Errorf("stripe: bad response")
		}
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			if e, ok := out["error"].(map[string]any); ok {
				clientErr = &stripeHTTPError{code: resp.StatusCode, msg: fmt.Sprint(e["message"])}
			} else {
				clientErr = &stripeHTTPError{code: resp.StatusCode}
			}
			return nil
		}
		if resp.StatusCode >= 500 {
			return &stripeHTTPError{code: resp.StatusCode} // outage-side: counts toward tripping
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if clientErr != nil {
		return nil, clientErr
	}
	return out, nil
}

// stripeHTTPError distinguishes client errors (4xx — returned without
// tripping the breaker) from server-side failures (5xx — counted toward
// tripping).
type stripeHTTPError struct {
	code int
	msg  string
}

func (e *stripeHTTPError) Error() string {
	if e.msg != "" {
		return "stripe: " + e.msg
	}
	return fmt.Sprintf("stripe: HTTP %d", e.code)
}

// createCheckout opens a Stripe Checkout Session for an open invoice and
// returns the hosted payment URL.
func (s *server) createCheckout(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, "CASE_MANAGER", "PM", "FINANCE", "FEDERAL_ADMIN", "PLATFORM_ADMIN", serviceRole) {
		http.Error(w, `{"error":"forbidden: requires CASE_MANAGER, PM, FINANCE, FEDERAL_ADMIN, or PLATFORM_ADMIN"}`, http.StatusForbidden)
		return
	}
	s.invoiceCheckout(w, r, tenant, chi.URLParam(r, "invId"), "", r.URL.Query().Get("method"))
}

// invoiceCheckout opens a Stripe checkout for one open invoice. back is the portal page to return to ("" = the case
// page, for staff); method is "card", "bank" or "" (an initial fee then goes by card, another invoice by Stripe's
// default page). The party portals use it too (party_invoices.go), after checking the invoice is theirs.
func (s *server) invoiceCheckout(w http.ResponseWriter, r *http.Request, tenant, invID, back, methodIn string) {
	var caseID, invoiceNo, party, kind string
	var amount int64
	var status string
	err := s.db.QueryRow(r.Context(), `
		SELECT case_id, invoice_no, party, kind, amount_cents, status
		FROM public.invoices WHERE tenant=$1 AND id=$2`, tenant, invID).
		Scan(&caseID, &invoiceNo, &party, &kind, &amount, &status)
	if err != nil {
		http.Error(w, `{"error":"invoice not found"}`, http.StatusNotFound)
		return
	}
	if status != "OPEN" {
		http.Error(w, `{"error":"invoice is not open"}`, http.StatusConflict)
		return
	}
	// One open checkout per fee: a TPA's or plan's checkout for this fee is
	// closed first, so the fee cannot be paid twice.
	if !s.expireOverlapping(r.Context(), tenant, []string{invID}) {
		http.Error(w, `{"error":"a payment for this fee is being completed — check again in a minute"}`, http.StatusConflict)
		return
	}
	// Provider selection: default stripe; provider=mojaloop routes through the
	// scheme adapter (prepare/fulfil) when MOJALOOP_ADAPTER_URL is configured.
	if r.URL.Query().Get("provider") == "mojaloop" {
		if !s.mojaloopEnabled() {
			http.Error(w, `{"error":"mojaloop provider not configured"}`, http.StatusBadRequest)
			return
		}
		s.checkoutMojaloop(w, r, tenant, caseID, invID, party, amount)
		return
	}

	form := url.Values{}
	form.Set("mode", "payment")
	if back == "" {
		back = "#/cases/" + caseID
	}
	form.Set("success_url", s.cfg.PortalBaseURL+"/"+back+"?paid=1")
	form.Set("cancel_url", s.cfg.PortalBaseURL+"/"+back)
	form.Set("line_items[0][quantity]", "1")
	form.Set("line_items[0][price_data][currency]", "usd")
	form.Set("line_items[0][price_data][unit_amount]", strconv.FormatInt(amount, 10))
	form.Set("line_items[0][price_data][product_data][name]",
		fmt.Sprintf("IDRE %s — invoice %s (%s)", strings.ReplaceAll(kind, "_", " "), invoiceNo, party))
	// An initial fee is paid one way (?method=card, the default, or bank): by card with its card fee (card_fee.go).
	var cardFee int64
	if q := methodIn; kind == "INITIAL_FEE" || q != "" {
		method := payMethodOf(q)
		if method == payByCard {
			_, cardFee = s.cardFees(r.Context(), tenant, []string{invID})
		}
		if err := s.checkoutFor(form, method, cardFee, 1); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusFailedDependency)
			return
		}
	}
	form.Set("metadata[invoice_id]", invID)
	form.Set("metadata[tenant]", tenant)
	form.Set("metadata[case_id]", caseID)
	// Field Criteria auto-fill: who paid, organization (contact email comes back
	// as customer_email on completion). Passed by the staffer issuing checkout.
	form.Set("metadata[payer_name]", r.URL.Query().Get("payer_name"))
	form.Set("metadata[payer_org]", r.URL.Query().Get("payer_org"))
	form.Set("payment_intent_data[metadata][invoice_id]", invID)
	form.Set("payment_intent_data[metadata][tenant]", tenant)
	sess, err := s.stripePost("/v1/checkout/sessions", form)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadGateway)
		return
	}
	sessID, _ := sess["id"].(string)
	checkoutURL, _ := sess["url"].(string)

	raw, _ := json.Marshal(sess)
	var payID string
	_ = s.db.QueryRow(r.Context(), `
		INSERT INTO public.payments (tenant, case_id, invoice_id, session_id, amount_cents, raw, card_fee_cents)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (session_id) DO UPDATE SET updated_at=now()
		RETURNING id`, tenant, caseID, invID, sessID, amount, raw, cardFee).Scan(&payID)
	s.finEvent(r, tenant, caseID, invID, "PAYMENT_INITIATED", "NONE", amount, party, sessID,
		displayName(r.Context().Value(ctxPrincipal{}).(principal)))
	s.logAudit(r.Context(), tenant, caseID, "CHECKOUT_CREATED", map[string]any{
		"by": r.Context().Value(ctxPrincipal{}).(principal).Subject, "provider": "stripe",
		"invoice_id": invID, "payment_id": payID, "session_id": sessID, "amount_cents": amount,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"payment_id": payID, "checkout_url": checkoutURL, "session_id": sessID, "amount_cents": amount + cardFee, "card_fee_cents": cardFee,
	})
}

// stripeWebhook receives Stripe events. Signature verified against
// STRIPE_WEBHOOK_SECRET; only then is any state mutated. Idempotent per event.
func (s *server) stripeWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, `{"error":"read"}`, http.StatusBadRequest)
		return
	}
	if s.cfg.StripeWebhook == "" || !verifyStripeSig(body, r.Header.Get("Stripe-Signature"), s.cfg.StripeWebhook) {
		http.Error(w, `{"error":"bad signature"}`, http.StatusUnauthorized)
		return
	}
	var evt struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Data struct {
			Object json.RawMessage `json:"object"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &evt) != nil {
		http.Error(w, `{"error":"bad event"}`, http.StatusBadRequest)
		return
	}

	if s.handleSavedPaymentEvent(r.Context(), evt.Type, evt.Data.Object) {
		w.WriteHeader(http.StatusOK)
		return
	}
	switch evt.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded":
		var sess struct {
			ID            string `json:"id"`
			PaymentIntent string `json:"payment_intent"`
			PaymentStatus string `json:"payment_status"`
			AmountTotal   int64  `json:"amount_total"`
			Email         string `json:"customer_email"`
			Details       struct {
				Email string `json:"email"`
			} `json:"customer_details"`
			Metadata map[string]string `json:"metadata"`
		}
		if json.Unmarshal(evt.Data.Object, &sess) != nil {
			break
		}
		if sess.Email == "" {
			sess.Email = sess.Details.Email
		}
		tenant, invID, caseID := sess.Metadata["tenant"], sess.Metadata["invoice_id"], sess.Metadata["case_id"]
		// A fee checkout covers one or many invoices (fee_payments.go).
		if gid := sess.Metadata["payment_group_id"]; gid != "" {
			if sess.PaymentStatus != "paid" {
				// Completed, but the money is not confirmed yet (bank debit): pending.
				_, _ = s.db.Exec(r.Context(), `UPDATE public.payment_groups SET status='PROCESSING', updated_at=now() WHERE tenant=$1 AND id::text=$2 AND status='OPEN'`, tenant, gid)
				break
			}
			var want int64
			if s.db.QueryRow(r.Context(), `SELECT amount_cents FROM public.payment_groups WHERE tenant=$1 AND id::text=$2`, tenant, gid).Scan(&want) == nil && want != sess.AmountTotal {
				s.flagPayment(r.Context(), tenant, gid, fmt.Sprintf("Stripe took %s for a checkout of %s — not settled, check it", usd(sess.AmountTotal), usd(want)))
				break
			}
			s.settlePaymentGroup(r, tenant, gid, sess.ID, sess.PaymentIntent, sess.Email)
			break
		}
		if sess.PaymentStatus != "" && sess.PaymentStatus != "paid" {
			break // async payment: settled on async_payment_succeeded
		}
		s.settleSingleSession(r, tenant, sess.ID, invID, caseID, sess.PaymentIntent, sess.Email, sess.AmountTotal,
			evt.Data.Object, sess.Metadata["payer_name"], sess.Metadata["payer_org"])

	case "checkout.session.async_payment_failed":
		var sess struct {
			ID       string            `json:"id"`
			Metadata map[string]string `json:"metadata"`
		}
		if json.Unmarshal(evt.Data.Object, &sess) == nil {
			tenant := sess.Metadata["tenant"]
			if gid := sess.Metadata["payment_group_id"]; gid != "" {
				_, _ = s.db.Exec(r.Context(), `UPDATE public.payment_groups SET status='OPEN' WHERE tenant=$1 AND id::text=$2 AND status='PROCESSING'`, tenant, gid)
				s.closeGroup(r.Context(), tenant, gid, "FAILED", "the bank payment failed")
			} else {
				_, _ = s.db.Exec(r.Context(), `UPDATE public.payments SET status='FAILED', last_error='the bank payment failed', raw=$3, updated_at=now()
					WHERE session_id=$1 AND tenant=$2 AND status='PENDING'`, sess.ID, tenant, evt.Data.Object)
			}
		}

	case "checkout.session.expired":
		var sess struct {
			ID       string            `json:"id"`
			Metadata map[string]string `json:"metadata"`
		}
		if json.Unmarshal(evt.Data.Object, &sess) == nil {
			tenant := sess.Metadata["tenant"]
			if gid := sess.Metadata["payment_group_id"]; gid != "" {
				s.closeGroup(r.Context(), tenant, gid, "EXPIRED", "")
			} else {
				_, _ = s.db.Exec(r.Context(), `
					UPDATE public.payments SET status='EXPIRED', raw=$3, updated_at=now()
					WHERE session_id=$1 AND tenant=$2 AND status='PENDING'`, sess.ID, tenant, evt.Data.Object)
			}
		}

	case "payment_intent.payment_failed":
		// A declined card: the checkout stays open for another try; the payer
		// sees why the last one failed.
		var pi struct {
			Metadata  map[string]string `json:"metadata"`
			LastError struct {
				Message string `json:"message"`
			} `json:"last_payment_error"`
		}
		if json.Unmarshal(evt.Data.Object, &pi) == nil && pi.LastError.Message != "" {
			tenant := pi.Metadata["tenant"]
			if gid := pi.Metadata["payment_group_id"]; gid != "" {
				_, _ = s.db.Exec(r.Context(), `UPDATE public.payment_groups SET last_error=$3, updated_at=now() WHERE tenant=$1 AND id::text=$2 AND status IN ('OPEN','PROCESSING')`,
					tenant, gid, pi.LastError.Message)
			} else if inv := pi.Metadata["invoice_id"]; inv != "" {
				_, _ = s.db.Exec(r.Context(), `UPDATE public.payments SET last_error=$3, updated_at=now() WHERE tenant=$1 AND invoice_id::text=$2 AND status='PENDING'`,
					tenant, inv, pi.LastError.Message)
			}
		}

	case "charge.refunded":
		s.chargeRefundedEvent(r.Context(), evt.Data.Object) // refunds.go
	case "refund.created", "refund.updated", "refund.failed":
		s.stripeRefundEvent(r.Context(), evt.Data.Object)
	}
	writeJSON(w, http.StatusOK, map[string]string{"received": evt.Type})
}

// verifyStripeSig implements Stripe's signed-scheme: HMAC-SHA256 of
// "{timestamp}.{payload}" against any v1 signature, with a 5-minute tolerance.
func verifyStripeSig(payload []byte, header, secret string) bool {
	var ts string
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "t":
			ts = kv[1]
		case "v1":
			sigs = append(sigs, kv[1])
		}
	}
	if ts == "" || len(sigs) == 0 {
		return false
	}
	t, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || time.Since(time.Unix(t, 0)) > 5*time.Minute || time.Until(time.Unix(t, 0)) > 5*time.Minute {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(payload)
	want := hex.EncodeToString(mac.Sum(nil))
	for _, sig := range sigs {
		if hmac.Equal([]byte(sig), []byte(want)) {
			return true
		}
	}
	return false
}

// listPayments: payment history for a case or the whole tenant.
func (s *server) listPayments(w http.ResponseWriter, r *http.Request) {
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, financialReadRoles...) {
		http.Error(w, `{"error":"forbidden: requires a financial/management role"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	where, args := `tenant=$1`, []any{tenant}
	if caseID != "" {
		where += ` AND case_id=$2`
		args = append(args, caseID)
	}
	if like := searchLike(r.URL.Query().Get("q")); like != "" {
		args = append(args, like)
		where += searchClause(len(args), "payer_email", "payer_name", "payer_org", "case_id", "status", "provider", "session_id", "payment_intent")
	}
	limit, offset := pageParams(r, 50, 500)
	var total int
	if err := s.db.QueryRow(r.Context(),
		`SELECT count(*) FROM public.payments WHERE `+where, args...).Scan(&total); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	rows, err := s.queryRows(r, fmt.Sprintf(`
		SELECT id, case_id, invoice_id, provider, session_id, payment_intent,
		       amount_cents, currency, payer_email, status, stripe_fee_cents, created_at
		FROM public.payments WHERE `+where+` ORDER BY created_at DESC, id DESC LIMIT %d OFFSET %d`,
		limit, offset), args...)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"payments": rows,
		"total": total, "next_offset": nextOffset(offset, limit, total)})
}

// finEvent appends to the unified financial event stream.
// The record of money is written even if the request that moved it is cancelled part-way (the client gave up,
// a slow step after it timed out): the money moved, so its event must exist. A failure is logged, never dropped.
func (s *server) finEvent(r *http.Request, tenant, caseID, invID, kind, direction string, amount int64, party, ref, actor string) {
	if _, err := s.db.Exec(context.WithoutCancel(r.Context()), `
		INSERT INTO public.financial_events (tenant, case_id, invoice_id, kind, direction, amount_cents, party, ref, actor)
		VALUES ($1,$2,nullif($3,'')::uuid,$4,$5,$6,$7,$8,$9)`,
		tenant, caseID, invID, kind, direction, amount, party, ref, actor); err != nil {
		slog.Error("financial event NOT recorded", "tenant", tenant, "case", caseID, "invoice", invID, "kind", kind, "amount_cents", amount, "err", err)
	}
}

// financialReport powers the finance dashboard: money in/out by period,
// receivables aging, payment-method mix, and the raw event stream.
func (s *server) financialReport(w http.ResponseWriter, r *http.Request) {
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, financialReadRoles...) {
		http.Error(w, `{"error":"forbidden: requires a financial/management role"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)

	kpis, err := s.queryRows(r, `
		SELECT
		  sum(amount_cents) FILTER (WHERE kind='PAYMENT_PAID')                       AS collected_cents,
		  coalesce(sum(amount_cents) FILTER (WHERE kind='REFUND_ISSUED'),0) - coalesce(sum(amount_cents) FILTER (WHERE kind='REFUND_REVERSED'),0) AS refunded_cents,
		  sum(amount_cents) FILTER (WHERE kind='PAYMENT_PAID' AND created_at > now() - interval '30 days') AS collected_30d_cents,
		  count(*) FILTER (WHERE kind='PAYMENT_PAID')                                AS payments_count,
		  coalesce(sum(amount_cents) FILTER (WHERE kind='PAYMENT_UNAPPLIED'),0) - coalesce(sum(amount_cents) FILTER (WHERE kind IN ('UNAPPLIED_RETURNED','UNAPPLIED_APPLIED')),0) AS unapplied_cents
		FROM public.financial_events WHERE tenant=$1`, tenant)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	receivables, _ := s.queryRows(r, `
		SELECT status, party, count(*) AS n, sum(amount_cents) AS total_cents
		FROM public.invoices WHERE tenant=$1 GROUP BY status, party ORDER BY status, party`, tenant)
	aging, _ := s.queryRows(r, `
		SELECT CASE
		         WHEN due_date IS NULL OR due_date >= now()::date THEN 'current'
		         WHEN due_date >= now()::date - 30 THEN '1-30'
		         WHEN due_date >= now()::date - 60 THEN '31-60'
		         ELSE '60+' END AS bucket,
		       count(*) AS n, sum(amount_cents) AS total_cents
		FROM public.invoices WHERE tenant=$1 AND status='OPEN'
		GROUP BY 1 ORDER BY 1`, tenant)
	events, _ := s.queryRows(r, `
		SELECT id, case_id, kind, direction, amount_cents, party, ref, actor, created_at
		FROM public.financial_events WHERE tenant=$1 ORDER BY created_at DESC LIMIT 100`, tenant)
	byMethod, _ := s.queryRows(r, `
		SELECT provider, status, count(*) AS n, sum(amount_cents) AS total_cents
		FROM public.payments WHERE tenant=$1 GROUP BY provider, status
		UNION ALL
		-- Fees recorded as paid by hand (check / ACH / other, settleInvoice PAY): no payment record of their own,
		-- but in Collected -- so the rails add up to it. A fee paid from money held as not applied is not new money
		-- (it arrived with its check, already in that rail), so it is left out here.
		SELECT 'manual', 'PAID', count(*), coalesce(sum(e.amount_cents),0)
		FROM public.financial_events e
		WHERE e.tenant=$1 AND e.kind='PAYMENT_PAID' AND coalesce(e.ref,'') NOT LIKE 'unapplied:%'
		  AND NOT EXISTS (SELECT 1 FROM public.payments p WHERE p.tenant=e.tenant AND p.invoice_id::text=e.invoice_id::text
		                  AND p.status IN ('PAID','REFUNDED','REFUND_DUE'))
		HAVING count(*) > 0`, tenant)

	kpi := map[string]any{}
	if len(kpis) > 0 {
		kpi = kpis[0]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"kpi": kpi, "receivables": receivables, "aging": aging,
		"events": events, "by_method": byMethod,
		"stripe_enabled": s.cfg.StripeSecret != "",
	})
}

// ---------------------------------------------------------------------------
// Ledger balance export (reconciliation + lakehouse settlement positions)
// ---------------------------------------------------------------------------

// ledgerBalances returns TigerBeetle balances for the tenant's standard
// accounts: the four global accounts (admin remittance, IDRE compensation,
// refund payable, Stripe clearing) plus per-party escrow accounts derived
// from parties seen in public.financial_events. Authenticated like every
// /v1 route — intended callers are the Temporal reconciliation workflow and
// the balance-snapshot exporter (WORKER_TOKEN service auth).
func (s *server) ledgerBalances(w http.ResponseWriter, r *http.Request) {
	// The comment above says WORKER_TOKEN service auth was the intent, but
	// nothing enforced it -- full ledger balances across every party/escrow
	// account were readable by any authenticated tenant member. Reconciliation
	// job + the humans who'd actually act on a balance, nobody else.
	if p := r.Context().Value(ctxPrincipal{}).(principal); !hasAnyRole(p, "FINANCE", "FEDERAL_ADMIN", "PLATFORM_ADMIN", serviceRole) {
		http.Error(w, `{"error":"forbidden: requires FINANCE, FEDERAL_ADMIN, or PLATFORM_ADMIN"}`, http.StatusForbidden)
		return
	}
	tenant := chi.URLParam(r, "*")
	if tenant == "" {
		tenant = chi.URLParam(r, "tenant")
	}
	if s.tb == nil {
		http.Error(w, `{"error":"ledger unavailable"}`, http.StatusBadGateway)
		return
	}
	parties := []string{""}
	rows, err := s.db.Query(r.Context(),
		`SELECT DISTINCT party FROM public.financial_events
		  WHERE tenant=$1 AND party IS NOT NULL AND party <> ''`, tenant)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil {
				parties = append(parties, p)
			}
		}
	}
	type acctRef struct {
		code  uint32
		party string
	}
	var refs []acctRef
	for _, c := range []uint32{acctAdminRemittance, acctIdreCompensation, acctRefundPayable, acctStripeClearing,
		acctSvcReceivable, acctSvcRevenue, acctOperatingCash, acctAccountsPayable, acctProgramExpense} {
		refs = append(refs, acctRef{c, ""})
	}
	for _, p := range parties {
		refs = append(refs, acctRef{acctEscrowTrustHeld, p})
	}
	ids := make([]tb_types.Uint128, len(refs))
	for i, a := range refs {
		ids[i] = acctID(tenant, a.code, a.party)
	}
	accts, err := s.tb.LookupAccounts(ids)
	if err != nil {
		http.Error(w, `{"error":"ledger lookup failed"}`, http.StatusBadGateway)
		return
	}
	found := make(map[string]tb_types.Account, len(accts))
	for _, a := range accts {
		found[hex128(a.ID)] = a
	}
	type balance struct {
		Code           uint32 `json:"code"`
		Party          string `json:"party"`
		DebitsPosted   uint64 `json:"debits_posted"`
		CreditsPosted  uint64 `json:"credits_posted"`
		DebitsPending  uint64 `json:"debits_pending"`
		CreditsPending uint64 `json:"credits_pending"`
		Exists         bool   `json:"exists"`
	}
	out := make([]balance, 0, len(refs))
	for i, ref := range refs {
		key := hex128(ids[i])
		b := balance{Code: ref.code, Party: ref.party}
		if a, ok := found[key]; ok {
			b.Exists = true
			b.DebitsPosted = u128lo(a.DebitsPosted)
			b.CreditsPosted = u128lo(a.CreditsPosted)
			b.DebitsPending = u128lo(a.DebitsPending)
			b.CreditsPending = u128lo(a.CreditsPending)
		}
		out = append(out, b)
	}
	writeJSON(w, http.StatusOK, map[string]any{"tenant": tenant, "accounts": out})
}
