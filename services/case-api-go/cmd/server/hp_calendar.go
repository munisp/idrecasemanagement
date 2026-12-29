package main

// hp_calendar.go — a health plan's calendar (2026-12-29: "the health plan doesn't have their own calendar"),
// the same shape as a TPA's (tpa_calendar.go):
//
//   RESPONSE_DUE    the plan's own response deadline on a dispute filed against it
//   INVOICE_DUE     an unpaid review invoice billed to the plan
//   FEE_DUE         an unpaid initial fee on a dispute the plan filed itself
//   DOCS_DUE        documents the review team asked the plan for
//   DECISION_DUE    the recommendation to AHCA on its disputes (to watch, not to act on)
//   TASK            the plan's own tasks
//
//   GET  /hp/calendar
//   POST /hp/tasks                 {subject, due_date, case_id?}
//   POST /hp/tasks/{taskId}/done
//
// Each item carries "tab": where in the plan's area it is dealt with (against, invoices, docreq), because a
// plan answers its disputes there, not on the office's case page. A plan's task is a public.tasks row assigned
// to "plan:<id>", shared by the plan's logins and invisible to every other organization.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

type hpCalItem struct {
	calItem
	Tab string `json:"tab,omitempty"`
}

// planCaseSQL: the dispute (case id in $3) is the plan's -- filed against it (its responding-party link) or by it.
const planCaseSQL = `(EXISTS (SELECT 1 FROM public.case_respondents rs WHERE rs.tenant=$1 AND rs.case_id=$3 AND rs.plan_id::text=$2)
	OR EXISTS (SELECT 1 FROM public.case_origin o WHERE o.tenant=$1 AND o.case_id=$3 AND o.health_plan_id::text=$2))`

func (s *server) planHasCase(ctx context.Context, tenant, planID, caseID string) bool {
	var ok bool
	_ = s.db.QueryRow(ctx, `SELECT `+planCaseSQL, tenant, planID, caseID).Scan(&ok)
	return ok
}

func (s *server) hpCalendarItems(r *http.Request, tenant, planID string) []hpCalItem {
	ctx, t := r.Context(), sanitizeTenant(tenant)
	out := []hpCalItem{}
	add := func(it calItem, tab string) {
		if len(it.Due) >= 10 {
			it.Due = it.Due[:10]
			out = append(out, hpCalItem{it, tab})
		}
	}

	// Its own response deadline on the disputes filed against it.
	if rows, err := s.queryRows(r, fmt.Sprintf(`
		SELECT rs.case_id, c.case_number,
		       coalesce(c.program_dates->>'date_health_plan_response_due','') AS response_due,
		       coalesce(c.program_dates->>'plan_notified_at','') AS notified_at,
		       coalesce(least(rs.notified_at, rs.emailed_at)::text,'') AS told_at, rs.name
		FROM public.case_respondents rs JOIN tenant_%s.cases c ON c.id::text=rs.case_id
		WHERE rs.tenant=$1 AND rs.plan_id::text=$2 AND rs.response_status='AWAITING'
		  AND (rs.notified_at IS NOT NULL OR rs.emailed_at IS NOT NULL)
		  AND c.status NOT IN ('WITHDRAWN','CLOSED','INELIGIBLE')`, t), tenant, planID); err == nil {
		s.fillResponseDue(r, tenant, rows)
		for _, x := range rows {
			due, _ := x["response_due"].(string)
			cid, _ := x["case_id"].(string)
			num, _ := x["case_number"].(string)
			add(calItem{"resp:" + cid, "RESPONSE_DUE", "Your response is due — " + num, due, cid, num,
				"Add your documents and submit your response in Disputes against us; with no response by this date, a default determination follows"}, "against")
		}
	}

	// Unpaid invoices billed to the plan: review invoices, and the initial fee on a dispute it filed.
	if rows, err := s.db.Query(ctx, fmt.Sprintf(`
		SELECT i.id::text, i.kind, i.amount_cents, i.due_date::text, i.case_id, c.case_number
		FROM public.invoices i JOIN tenant_%s.cases c ON c.id::text=i.case_id
		WHERE i.tenant=$1 AND i.status='OPEN' AND i.due_date IS NOT NULL AND `+planInvoiceSQL+`
		  AND c.status NOT IN ('WITHDRAWN','CLOSED','INELIGIBLE')`, t), tenant, planID); err == nil {
		for rows.Next() {
			var id, kind, due, caseID, num string
			var cents int64
			if rows.Scan(&id, &kind, &cents, &due, &caseID, &num) == nil {
				if kind == "INITIAL_FEE" {
					add(calItem{id, "FEE_DUE", "Initial fee due — " + num, due, caseID, num, usd(cents) + "; the dispute opens when it is paid"}, "invoices")
				} else {
					add(calItem{id, "INVOICE_DUE", "Review invoice due — " + num, due, caseID, num, usd(cents) + "; pay it in Invoices"}, "invoices")
				}
			}
		}
		rows.Close()
	}

	// Documents the review team asked the plan for.
	if rows, err := s.db.Query(ctx, fmt.Sprintf(`
		SELECT q.id::text, q.due_date::text, q.case_id, c.case_number, jsonb_array_length(coalesce(q.items,'[]'::jsonb))
		FROM public.document_requests q JOIN tenant_%s.cases c ON c.id::text=q.case_id
		WHERE q.tenant=$1 AND q.org=$2 AND q.status='OPEN' AND q.due_date IS NOT NULL`, t), tenant, "plan:"+planID); err == nil {
		for rows.Next() {
			var id, due, caseID, num string
			var n int
			if rows.Scan(&id, &due, &caseID, &num, &n) == nil {
				add(calItem{id, "DOCS_DUE", "Documents due — " + num, due, caseID, num,
					fmt.Sprintf("%d document%s requested; answer in Document requests", n, map[bool]string{true: "", false: "s"}[n == 1])}, "docreq")
			}
		}
		rows.Close()
	}

	// The recommendation to AHCA on its open disputes (to watch).
	var rules []ClockRule
	if cfg := s.loadProgram(r, tenant); cfg != nil {
		rules = cfg.Clocks
	}
	if rows, err := s.db.Query(ctx, fmt.Sprintf(`
		SELECT c.id::text, c.case_number, coalesce(c.program_dates,'{}'::jsonb)
		FROM tenant_%s.cases c
		WHERE (EXISTS (SELECT 1 FROM public.case_respondents rs WHERE rs.tenant=$1 AND rs.case_id=c.id::text AND rs.plan_id::text=$2)
		    OR EXISTS (SELECT 1 FROM public.case_origin o WHERE o.tenant=$1 AND o.case_id=c.id::text AND o.health_plan_id::text=$2))
		  AND c.status NOT IN ('WITHDRAWN','CLOSED','INELIGIBLE','AWAITING_PAYMENT')
		  AND coalesce(c.internal_status,'') NOT IN ('Provider Closure Letter Issued','Ineligible','Dismissed','Withdrawn',
		      'Provider - Withdrawal','Plan Opt-Out','Invoice Paid','Decided - Invoice Paid','Closed-Refunded')`, t), tenant, planID); err == nil {
		type oc struct {
			id, num string
			dates   map[string]string
		}
		var cs []oc
		for rows.Next() {
			var c oc
			var raw map[string]any
			if rows.Scan(&c.id, &c.num, &raw) == nil {
				c.dates = map[string]string{}
				for k, v := range raw {
					c.dates[k] = fmt.Sprint(v)
				}
				cs = append(cs, c)
			}
		}
		rows.Close()
		for _, c := range cs {
			if c.dates["date_recommendation_sent_to_agency"] != "" {
				continue
			}
			if due, _, ok := clockDue(rules, c.dates, "AGENCY_RECOMMENDATION"); ok {
				add(calItem{"rec:" + c.id, "DECISION_DUE", "Recommendation due to AHCA — " + c.num, due.Format("2006-01-02"), c.id, c.num,
					"60 calendar days from receipt; AHCA then issues the Final Order"}, "against")
			}
		}
	}

	// Its own tasks.
	if rows, err := s.db.Query(ctx, fmt.Sprintf(`
		SELECT k.id::text, k.subject, k.due_date::text, coalesce(k.case_id,''), coalesce(c.case_number,''),
		       k.status='DONE', coalesce(to_char(k.completed_at,'YYYY-MM-DD"T"HH24:MI'),'')
		FROM public.tasks k LEFT JOIN tenant_%s.cases c ON c.id::text=k.case_id
		WHERE k.tenant=$1 AND k.assignee=$2 AND k.due_date IS NOT NULL
		  AND (k.status='OPEN' OR (k.status='DONE' AND k.completed_at > now() - interval '45 days'))`, t), tenant, "plan:"+planID); err == nil {
		for rows.Next() {
			var it calItem
			var done bool
			var doneAt string
			if rows.Scan(&it.Ref, &it.Label, &it.Due, &it.CaseID, &it.CaseNumber, &done, &doneAt) == nil {
				it.Kind = "TASK"
				if done {
					it.Kind, it.Detail = "TASK_DONE", "done "+doneAt
				}
				tab := ""
				if it.CaseID != "" {
					tab = "against"
				}
				add(it, tab)
			}
		}
		rows.Close()
	}
	return out
}

// hpCalendar: GET /hp/calendar.
func (s *server) hpCalendar(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	py, err := s.payerFor(r, tenant, "hp")
	if err != nil {
		http.Error(w, `{"error":"`+jsonSafe(err.Error())+`"}`, http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, s.hpCalendarItems(r, tenant, py.id))
}

// hpTaskCreate: POST /hp/tasks -- a task for the whole plan.
func (s *server) hpTaskCreate(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	p := r.Context().Value(ctxPrincipal{}).(principal)
	py, err := s.payerFor(r, tenant, "hp")
	if err != nil {
		http.Error(w, `{"error":"`+jsonSafe(err.Error())+`"}`, http.StatusNotFound)
		return
	}
	var in struct {
		Subject string `json:"subject"`
		DueDate string `json:"due_date"`
		CaseID  string `json:"case_id"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&in) != nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	in.Subject = strings.TrimSpace(in.Subject)
	if in.Subject == "" || len(in.Subject) > 300 {
		http.Error(w, `{"error":"say what the task is (up to 300 characters)"}`, http.StatusBadRequest)
		return
	}
	if _, err := time.Parse("2006-01-02", in.DueDate); err != nil {
		http.Error(w, `{"error":"due_date must be a date (YYYY-MM-DD)"}`, http.StatusBadRequest)
		return
	}
	var caseArg any
	if in.CaseID != "" {
		if !s.planHasCase(r.Context(), tenant, py.id, in.CaseID) {
			http.Error(w, `{"error":"that dispute is not one your plan is part of"}`, http.StatusNotFound)
			return
		}
		caseArg = in.CaseID
	}
	var id string
	if err := s.db.QueryRow(r.Context(), `
		INSERT INTO public.tasks (tenant, subject, case_id, assignee, due_date, status, created_by)
		VALUES ($1,$2,$3,$4,$5::date,'OPEN',$6) RETURNING id::text`,
		tenant, in.Subject, caseArg, "plan:"+py.id, in.DueDate, p.Subject).Scan(&id); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

// hpTaskDone: POST /hp/tasks/{taskId}/done.
func (s *server) hpTaskDone(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	py, err := s.payerFor(r, tenant, "hp")
	if err != nil {
		http.Error(w, `{"error":"`+jsonSafe(err.Error())+`"}`, http.StatusNotFound)
		return
	}
	tag, err := s.db.Exec(r.Context(), `
		UPDATE public.tasks SET status='DONE', completed_at=now()
		WHERE tenant=$1 AND id::text=$2 AND assignee=$3 AND status='OPEN'`, tenant, chi.URLParam(r, "taskId"), "plan:"+py.id)
	if err != nil || tag.RowsAffected() == 0 {
		http.Error(w, `{"error":"no such open task for your plan"}`, http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "DONE"})
}
