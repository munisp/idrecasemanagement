package main

// org_tasks.go — the Tasks tab of a TPA's and a health plan's page (2026-12-30): the organization's own to-dos, the
// same public.tasks rows the calendar shows (tpa_calendar.go, hp_calendar.go), listed in full.
//
//   GET  /tpa/tasks[?status=open|done]          GET  /hp/tasks[?status=open|done]
//   POST /tpa/tasks/{taskId}/reopen             POST /hp/tasks/{taskId}/reopen
//
// A task belongs to the whole organization ("tpa:<id>" / "plan:<id>"); no other organization sees it. Open tasks come
// soonest due first; done ones newest first, from the last 180 days.

import (
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
)

// orgTasks lists an organization's tasks. names: SQL giving the adder's name from k.created_by ("" = none on file).
func (s *server) orgTasks(w http.ResponseWriter, r *http.Request, tenant, assignee, names string) {
	status := r.URL.Query().Get("status")
	where, order := "k.status='OPEN'", "k.due_date NULLS LAST, k.created_at"
	if status == "done" {
		where, order = "k.status='DONE' AND k.completed_at > now() - interval '180 days'", "k.completed_at DESC"
	} else if status != "" && status != "open" {
		http.Error(w, `{"error":"status must be open or done"}`, http.StatusBadRequest)
		return
	}
	if names == "" {
		names = "''"
	}
	rows, err := s.queryRows(r, fmt.Sprintf(`
		SELECT k.id::text AS id, k.subject, coalesce(k.due_date::text,'') AS due_date, k.status,
		       coalesce(k.case_id,'') AS case_id, coalesce(c.case_number,'') AS case_number,
		       k.created_at, k.completed_at, coalesce((%s),'') AS added_by,
		       (k.status='OPEN' AND k.due_date < current_date) AS overdue
		FROM public.tasks k LEFT JOIN tenant_%s.cases c ON c.id::text=k.case_id
		WHERE k.tenant=$1 AND k.assignee=$2 AND %s ORDER BY %s LIMIT 500`, names, sanitizeTenant(tenant), where, order), tenant, assignee)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": rows})
}

// orgTaskReopen puts a done task back on the list.
func (s *server) orgTaskReopen(w http.ResponseWriter, r *http.Request, tenant, assignee string) {
	tag, err := s.db.Exec(r.Context(), `UPDATE public.tasks SET status='OPEN', completed_at=NULL
		WHERE tenant=$1 AND id::text=$2 AND assignee=$3 AND status='DONE'`, tenant, chi.URLParam(r, "taskId"), assignee)
	if err != nil || tag.RowsAffected() == 0 {
		http.Error(w, `{"error":"no such done task for your organization"}`, http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "OPEN"})
}

// tpaTaskList: GET /tpa/tasks -- the TPA's tasks, with who added each.
func (s *server) tpaTaskList(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	org, err := s.tpaForPrincipal(r, tenant)
	if err != nil {
		http.Error(w, `{"error":"not linked to any TPA organization"}`, http.StatusNotFound)
		return
	}
	s.orgTasks(w, r, tenant, "tpa:"+org.ID, `SELECT coalesce(nullif(u.full_name,''), u.username) FROM public.tpa_users u WHERE u.tenant=k.tenant AND u.user_sub=k.created_by LIMIT 1`)
}

// tpaTaskReopen: POST /tpa/tasks/{taskId}/reopen.
func (s *server) tpaTaskReopen(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	org, err := s.tpaForPrincipal(r, tenant)
	if err != nil {
		http.Error(w, `{"error":"not linked to any TPA organization"}`, http.StatusNotFound)
		return
	}
	s.orgTaskReopen(w, r, tenant, "tpa:"+org.ID)
}

// hpTaskList: GET /hp/tasks -- the plan's tasks.
func (s *server) hpTaskList(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	py, err := s.payerFor(r, tenant, "hp")
	if err != nil {
		http.Error(w, `{"error":"`+jsonSafe(err.Error())+`"}`, http.StatusNotFound)
		return
	}
	s.orgTasks(w, r, tenant, "plan:"+py.id, "")
}

// hpTaskReopen: POST /hp/tasks/{taskId}/reopen.
func (s *server) hpTaskReopen(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	py, err := s.payerFor(r, tenant, "hp")
	if err != nil {
		http.Error(w, `{"error":"`+jsonSafe(err.Error())+`"}`, http.StatusNotFound)
		return
	}
	s.orgTaskReopen(w, r, tenant, "plan:"+py.id)
}
