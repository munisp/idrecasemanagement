package main

import (
	"strings"
	"testing"
)

// Every rule of the boundary, without a database: what a client's login, a Finance login and both may reach.
func TestTPAScopedDecision(t *testing.T) {
	const c, id = "c1", "11111111-1111-1111-1111-111111111111"
	client := tpaLogin{TPAID: "t", ClientID: c, Role: "STAFF"}
	clientAdmin := tpaLogin{TPAID: "t", ClientID: c, Role: "ADMIN"}
	finance := tpaLogin{TPAID: "t", Role: "FINANCE"}
	clientFinance := tpaLogin{TPAID: "t", ClientID: c, Role: "FINANCE"}
	for _, x := range []struct {
		name         string
		l            tpaLogin
		method, path string
		allowed      bool
		check        string
	}{
		{"shell", client, "GET", "/notifications", true, ""},
		{"client list narrowed by handler", client, "GET", "/tpa/clients", true, ""},
		{"own dispute checked", client, "GET", "/cases/" + id, true, "case"},
		{"case documents checked", client, "GET", "/cases/" + id + "/documents", true, "case"},
		{"case timeline stays closed", client, "GET", "/cases/" + id + "/timeline", false, ""},
		{"client path checked", client, "PUT", "/tpa/clients/" + id + "/profile", true, "client"},
		{"package checked", client, "POST", "/tpa/packages/" + id + "/docs", true, "package"},
		{"request checked", client, "POST", "/tpa/document-requests/" + id + "/submit", true, "request"},
		{"pay checked", client, "POST", "/tpa/disputes/" + id + "/pay", true, "case"},
		{"adding a document checked", client, "POST", "/tpa/disputes/" + id + "/documents", true, "case"},
		{"letter upload checked", client, "POST", "/tpa/clients/" + id + "/authorization-letter", true, "client"},
		{"finance reads the letter", finance, "GET", "/tpa/clients/" + id + "/authorization-letter", true, ""},
		{"finance cannot change the letter", finance, "POST", "/tpa/clients/" + id + "/authorization-letter", false, ""},
		{"finance cannot add a document", finance, "POST", "/tpa/disputes/" + id + "/documents", false, ""},
		{"bulk filing closed", client, "POST", "/tpa/disputes/bulk", false, ""},
		{"bulk report closed", client, "GET", "/tpa/disputes/bulk/" + id, false, ""},
		{"old bulk closed", client, "POST", "/intake/bulk", false, ""},
		{"claim closed", client, "POST", "/tpa/claim", false, ""},
		{"invite code closed", clientAdmin, "POST", "/tpa/invite-code", false, ""},
		{"add client closed", clientAdmin, "POST", "/tpa/clients", false, ""},
		{"import closed", clientAdmin, "POST", "/tpa/clients/import", false, ""},
		{"status closed", clientAdmin, "POST", "/tpa/clients/" + id + "/status", false, ""},
		{"groups write closed", clientAdmin, "POST", "/tpa/groups", false, ""},
		{"senders closed", clientAdmin, "GET", "/tpa/authorized-senders", false, ""},
		{"tasks closed", client, "POST", "/tpa/tasks", false, ""},
		{"own team open", clientAdmin, "POST", "/tpa/team", true, ""},
		{"unknown route closed", client, "GET", "/tpa/something-new", false, ""},
		{"finance page", finance, "GET", "/tpa/finance", true, ""},
		{"finance pays", finance, "POST", "/tpa/disputes/" + id + "/pay", true, ""},
		{"finance bulk payment", finance, "POST", "/tpa/disputes/bulk/" + id + "/checkout", true, ""},
		{"finance cannot file", finance, "POST", "/tpa/intake", false, ""},
		{"finance cannot bulk file", finance, "POST", "/tpa/disputes/bulk", false, ""},
		{"finance cannot edit a dispute", finance, "PATCH", "/tpa/disputes/" + id, false, ""},
		{"finance cannot change a profile", finance, "PUT", "/tpa/clients/" + id + "/profile", false, ""},
		{"finance cannot see the team", finance, "GET", "/tpa/team", false, ""},
		{"finance cannot upload", finance, "POST", "/tpa/packages/" + id + "/docs", false, ""},
		{"client finance checked", clientFinance, "POST", "/tpa/clients/" + id + "/fees/checkout", true, "client"},
		{"client finance no batches", clientFinance, "GET", "/tpa/disputes/bulk", false, ""},
		{"client finance cannot file", clientFinance, "POST", "/tpa/intake", false, ""},
		{"wrong method closed", client, "DELETE", "/tpa/clients", false, ""},
	} {
		ok, check, _ := tpaScopedDecision(x.l, x.method, x.path)
		if ok != x.allowed || check != x.check {
			t.Errorf("%s: %s %s = %v %q; want %v %q", x.name, x.method, x.path, ok, check, x.allowed, x.check)
		}
	}
	if (tpaLogin{Role: "STAFF"}).restricted() || (tpaLogin{Role: "ADMIN"}).restricted() {
		t.Error("whole-TPA admins and staff must not be restricted")
	}
}

func TestTPAFinanceSummary(t *testing.T) {
	rows := []map[string]any{
		{"client_id": "a", "client_name": "A", "amount_cents": int64(100), "status": "OPEN", "due_date": "2026-01-01", "payment_status": "FAILED"},
		{"client_id": "a", "client_name": "A", "amount_cents": int64(50), "status": "PAID", "due_date": "2026-01-01", "payment_status": "PAID"},
		{"client_id": "b", "client_name": "B", "amount_cents": int64(30), "status": "OPEN", "due_date": "2026-12-01", "payment_status": "PENDING", "clearing": true},
		{"client_id": "b", "client_name": "B", "amount_cents": int64(20), "status": "OPEN", "due_date": "2026-12-01", "payment_status": "PENDING", "clearing": false},
	}
	s := tpaFinanceSummary(rows, "2026-06-01")
	if s["outstanding_cents"] != int64(150) || s["overdue_cents"] != int64(100) || s["paid_cents"] != int64(50) || s["failed"] != 1 || s["pending"] != 1 {
		t.Errorf("summary wrong: %v", s)
	}
}

func TestCSVKeepsFormulasOut(t *testing.T) {
	if csvNoFormula("=HYPERLINK(1)") != "'=HYPERLINK(1)" || csvNoFormula("Clinic") != "Clinic" || csvNoFormula("") != "" {
		t.Error("csvNoFormula")
	}
}

// A draft is the caller's own: reachable by outside logins and by a client-limited or Finance login.
func TestDraftsAreOpenToEveryLogin(t *testing.T) {
	for _, l := range []tpaLogin{{ClientID: "c", Role: "STAFF"}, {Role: "FINANCE"}} {
		if ok, check, _ := tpaScopedDecision(l, "PUT", "/drafts/tpa-file"); !ok || check != "" {
			t.Errorf("%+v: drafts refused", l)
		}
	}
	if d, _, _ := accessDecision(principal{Roles: []string{"TPA"}}, "PUT", "/drafts/tpa-file"); d != "allow" {
		t.Errorf("outside login refused its own draft: %s", d)
	}
}

// A provider group's login: what a client's login may reach, checked against the group, plus adding clients.
func TestTPAGroupScopedDecision(t *testing.T) {
	const id = "11111111-1111-1111-1111-111111111111"
	group := tpaLogin{TPAID: "t", GroupID: "g1", Role: "ADMIN"}
	groupFinance := tpaLogin{TPAID: "t", GroupID: "g1", Role: "FINANCE"}
	clientAdmin := tpaLogin{TPAID: "t", ClientID: "c1", Role: "ADMIN"}
	for _, x := range []struct {
		name         string
		l            tpaLogin
		method, path string
		allowed      bool
		check        string
	}{
		{"group restricted", group, "GET", "/tpa/clients", true, ""},
		{"group dispute checked", group, "GET", "/cases/" + id, true, "case"},
		{"group client path checked", group, "PUT", "/tpa/clients/" + id + "/profile", true, "client"},
		{"group adds clients", group, "POST", "/tpa/clients", true, ""},
		{"group adds people", group, "POST", "/tpa/team", true, ""},
		{"group finance cannot add clients", groupFinance, "POST", "/tpa/clients", false, ""},
		{"client still cannot add clients", clientAdmin, "POST", "/tpa/clients", false, ""},
		{"group cannot move clients between groups", group, "PUT", "/tpa/clients/" + id + "/group", false, ""},
		{"group cannot edit groups", group, "PATCH", "/tpa/groups/" + id, false, ""},
		{"group bulk filing closed", group, "POST", "/tpa/disputes/bulk", false, ""},
		{"group invite code closed", group, "POST", "/tpa/invite-code", false, ""},
	} {
		if !x.l.restricted() {
			t.Fatalf("%s: a group login must be restricted", x.name)
		}
		allowed, check, _ := tpaScopedDecision(x.l, x.method, x.path)
		if allowed != x.allowed || (allowed && check != x.check) {
			t.Errorf("%s: got allowed=%v check=%q, want %v %q", x.name, allowed, check, x.allowed, x.check)
		}
	}
}

func TestTPAScopeKey(t *testing.T) {
	if k := (tpaLogin{GroupID: "g"}).scope(); k != "group:g" {
		t.Errorf("group key %q", k)
	}
	if k := (tpaLogin{ClientID: "c"}).scope(); k != "c" {
		t.Errorf("client key %q", k)
	}
	if (tpaLogin{Role: "STAFF"}).restricted() {
		t.Error("a whole-TPA staff login is not restricted")
	}
	if q := tpaScopeLiteralSQL("o.client_id", "group:x'y"); strings.Contains(q, "x'y") {
		t.Errorf("a quote must not reach the query: %s", q)
	}
}

func TestTPAClientListScope(t *testing.T) {
	const id = "11111111-1111-1111-1111-111111111111"
	several := tpaLogin{TPAID: "t", ClientIDs: []string{"c1", "c2"}, Role: "ADMIN"}
	if k := several.scope(); k != "clients:c1,c2" {
		t.Fatalf("client-list key %q", k)
	}
	if k := scopeKey("", "", []string{"c1"}); k != "c1" {
		t.Errorf("a one-client list is that client's key, got %q", k)
	}
	if !several.restricted() || !severalClientsKey(several.scope()) || severalClientsKey("c1") {
		t.Error("a client-list login is restricted and covers several clients; a client key does not")
	}
	s := &server{}
	for _, x := range []struct {
		client string
		in     bool
	}{{"c1", true}, {"c2", true}, {"c3", false}, {"", false}, {"c1,c2", false}} {
		if got := s.clientInScope(nil, "fl", several.scope(), x.client); got != x.in {
			t.Errorf("clientInScope(%q) = %v, want %v", x.client, got, x.in)
		}
	}
	for _, x := range []struct {
		name         string
		method, path string
		allowed      bool
		check        string
	}{
		{"lists open", "GET", "/tpa/clients", true, ""},
		{"dispute checked", "GET", "/cases/" + id, true, "case"},
		{"client path checked", "PUT", "/tpa/clients/" + id + "/profile", true, "client"},
		{"adds people", "POST", "/tpa/team", true, ""},
		{"cannot add clients", "POST", "/tpa/clients", false, ""},
		{"cannot move clients between groups", "PUT", "/tpa/clients/" + id + "/group", false, ""},
		{"bulk filing closed", "POST", "/tpa/disputes/bulk", false, ""},
	} {
		allowed, check, _ := tpaScopedDecision(several, x.method, x.path)
		if allowed != x.allowed || (allowed && check != x.check) {
			t.Errorf("%s: got allowed=%v check=%q, want %v %q", x.name, allowed, check, x.allowed, x.check)
		}
	}
	if q := tpaScopeSQL("o.client_id", "$2"); !strings.Contains(q, "string_to_array(substr($2::text, 9), ',')") {
		t.Errorf("the client-list clause is missing: %s", q)
	}
	if strings.Contains(tpaScopeSQL("o.client_id", "$2")+teamInScopeSQL("u", "$2"), "%") {
		t.Error("scope SQL goes inside fmt.Sprintf formats: it must not hold a '%'")
	}
}
