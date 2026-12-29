package main

// Paying an invoice from the party's own portal (2026-12-29: "they should be able to pay in their portal also"). The
// initial fee was already paid there; a review invoice (after the Final Order) went only by ACH outside it, with staff
// recording the payment. Now the TPA (its Finance list) and the health plan (its Invoices tab) open the same Stripe
// checkout staff could open, for an open invoice billed to them -- by bank account (ACH), as the program takes them.

import (
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
)

// planInvoiceSQL: an invoice (aliased i) is the plan's -- billed to the health plan, on a dispute the plan answers
// (its responding-party link) or filed itself.
const planInvoiceSQL = `i.party='HEALTH_PLAN' AND (
	EXISTS (SELECT 1 FROM public.case_respondents rs WHERE rs.tenant=i.tenant AND rs.case_id=i.case_id AND rs.plan_id::text=$2)
	OR EXISTS (SELECT 1 FROM public.case_origin o WHERE o.tenant=i.tenant AND o.case_id=i.case_id AND o.health_plan_id::text=$2))`

// hpInvoices: GET /hp/invoices -- the invoices billed to the plan (the TPA's are in GET /tpa/finance).
func (s *server) hpInvoices(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	py, err := s.payerFor(r, tenant, "hp")
	if err != nil {
		http.Error(w, `{"error":"`+jsonSafe(err.Error())+`"}`, http.StatusNotFound)
		return
	}
	rows, err := s.queryRows(r, fmt.Sprintf(`
		SELECT i.id::text AS invoice_id, coalesce(i.invoice_no,'') AS invoice_no, i.kind, i.amount_cents, i.status,
		       coalesce(i.due_date::text,'') AS due_date, coalesce(i.paid_at::text,'') AS paid_at, i.created_at::date::text AS issued,
		       i.case_id, coalesce(c.case_number,'') AS case_number,
		       coalesce((SELECT py.status FROM public.payments py WHERE py.tenant=i.tenant AND py.invoice_id=i.id ORDER BY py.created_at DESC LIMIT 1),'') AS payment_status
		FROM public.invoices i JOIN tenant_%s.cases c ON c.id::text=i.case_id
		WHERE i.tenant=$1 AND i.status <> 'VOID' AND `+planInvoiceSQL+`
		ORDER BY i.created_at DESC LIMIT 500`, sanitizeTenant(tenant)), tenant, py.id)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"invoices": rows})
}

// partyInvoicePay: POST /tpa/invoices/{invId}/pay and /hp/invoices/{invId}/pay -- a Stripe checkout for one open
// review invoice of the party's (an initial fee keeps its own Pay now, which can pay several at once). By bank
// account: the program takes its invoices by ACH.
func (s *server) partyInvoicePay(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenant := r.Context().Value(ctxTenant{}).(string)
		invID := chi.URLParam(r, "invId")
		p := r.Context().Value(ctxPrincipal{}).(principal)
		var owns bool
		back := ""
		switch kind {
		case "hp":
			py, err := s.payerFor(r, tenant, "hp")
			if err != nil {
				http.Error(w, `{"error":"`+jsonSafe(err.Error())+`"}`, http.StatusNotFound)
				return
			}
			_ = s.db.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM public.invoices i WHERE i.tenant=$1 AND i.id::text=$3
				AND i.kind <> 'INITIAL_FEE' AND `+planInvoiceSQL+`)`, tenant, py.id, invID).Scan(&owns)
			back = "app.html#/healthplan"
		default:
			org, err := s.tpaForPrincipal(r, tenant)
			if err != nil {
				http.Error(w, `{"error":"`+jsonSafe(err.Error())+`"}`, http.StatusNotFound)
				return
			}
			// Who may see the TPA's money may pay it: its admins and Finance logins (as GET /tpa/finance).
			if org.TeamRole != "ADMIN" && org.TeamRole != "FINANCE" && !hasAnyRole(p, "FEDERAL_ADMIN", "PLATFORM_ADMIN") {
				http.Error(w, `{"error":"forbidden: invoices are paid by your organization's admins and Finance logins"}`, http.StatusForbidden)
				return
			}
			_ = s.db.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM public.invoices i
				JOIN public.case_origin o ON o.tenant=i.tenant AND o.case_id=i.case_id
				WHERE i.tenant=$1 AND i.id::text=$3 AND i.kind <> 'INITIAL_FEE' AND i.party='PROVIDER' AND o.tpa_id::text=$2
				  AND `+tpaScopeSQL("o.client_id", "$4")+`)`, tenant, org.ID, invID, org.Scope()).Scan(&owns)
			back = "app.html#/tpa"
		}
		if !owns {
			http.Error(w, `{"error":"invoice not found"}`, http.StatusNotFound)
			return
		}
		s.invoiceCheckout(w, r, tenant, invID, back, payByBank)
	}
}
