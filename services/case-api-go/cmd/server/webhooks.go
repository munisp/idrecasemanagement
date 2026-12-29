package main

// webhooks.go — partner webhooks (2026-12-29). A TPA or health plan registers an https address and the events it
// wants; when one happens on its disputes the case-api POSTs a small signed JSON event there:
//
//	{"id": "evt_…", "type": "documents.requested", "created_at": "…", "tenant": "fl",
//	 "data": {"case_id": "…", "case_number": "FL26-001304", "client_id": "…"}}
//
// Ids only, never patient details: the partner reads the rest with the API it already uses.
//
// Where events come from:
//   - every notice to an organization (notifyOrg, org_notify.go) is also an event (webhookTypeFor maps its type);
//   - a watcher (webhookWatch) reads what changed since it last looked: a dispute's status or stage
//     (dispute.status_changed), review invoices issued (invoice.issued) and letters sent (letter.sent).
//
// Delivery: a worker sends due rows of webhook_deliveries, signed with the webhook's secret
// (X-Idre-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, "<t>.<body>")>), and retries a failure after
// 1 min, 5 min, 30 min, 2 h, 12 h and 24 h. A webhook failing for 3 days with nothing delivered is turned off and
// its organization told in the bell. The sender only reaches public addresses over https, never redirects, and
// gives up after 15 s, so a partner address can't be used to reach inside our network.
//
// Routes (TPA admins or whole-organization API keys; any health plan login or key):
//
//	GET    /tpa/webhooks                                   and /hp/… the same
//	POST   /tpa/webhooks                                   {url, events?, description?} → the secret, once
//	PATCH  /tpa/webhooks/{webhookId}                       {url?, events?, description?, active?}
//	DELETE /tpa/webhooks/{webhookId}
//	POST   /tpa/webhooks/{webhookId}/rotate-secret
//	POST   /tpa/webhooks/{webhookId}/test                  sends webhook.test now and says what came back
//	GET    /tpa/webhooks/{webhookId}/deliveries
//	POST   /tpa/webhooks/{webhookId}/deliveries/{deliveryId}/retry

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
)

// ---- Events ----

type webhookEvent struct {
	Type        string `json:"type"`
	For         string `json:"for"` // tpa, plan or both
	Description string `json:"description"`
}

var webhookEvents = []webhookEvent{
	{"dispute.filed_against_you", "plan", "A dispute was filed against your plan."},
	{"dispute.status_changed", "both", "A dispute's status or stage changed (data has status, stage and the previous ones)."},
	{"dispute.closed", "plan", "A dispute against your plan was closed before a response was needed."},
	{"dispute.response_received", "both", "The other side responded on a dispute you filed."},
	{"dispute.opt_out_requested", "both", "The health plan asked to opt out of a dispute you filed."},
	{"documents.requested", "both", "The review team asked you for documents (data has request_id when known)."},
	{"document_request.cancelled", "both", "A document request was withdrawn."},
	{"extension.requested", "both", "An extension was requested on a dispute."},
	{"permission.requested", "both", "Your permission to proceed is needed after a cost estimate."},
	{"payment.received", "both", "A payment you made was received."},
	{"payment.refunded", "both", "A payment was refunded."},
	{"invoice.issued", "both", "A review invoice was issued to you (data has invoice_id, amount_cents, due_date)."},
	{"letter.sent", "both", "A letter on one of your disputes was sent (data has letter: acceptance, rfi, final_order, …)."},
	{"batch.filed", "tpa", "A bulk upload finished filing."},
	{"change_request.updated", "tpa", "A change you asked for on a dispute was approved or declined (data has status)."},
	{"notice.other", "both", "Any other notice shown in your portal's bell (data has notice: its type)."},
	{"webhook.test", "both", "Sent by the test button or POST …/webhooks/{id}/test."},
}

// webhookTypeFor maps a notice type (notifyOrg) to its event type.
func webhookTypeFor(notice string) string {
	switch {
	case notice == "DISPUTE_AGAINST_YOU":
		return "dispute.filed_against_you"
	case notice == "DISPUTE_CLOSED":
		return "dispute.closed"
	case notice == "RESPONDENT_RESPONDED":
		return "dispute.response_received"
	case notice == "PLAN_OPT_OUT_REQUESTED":
		return "dispute.opt_out_requested"
	case notice == "DOCUMENTS_REQUESTED":
		return "documents.requested"
	case notice == "DOCUMENT_REQUEST_CANCELLED":
		return "document_request.cancelled"
	case notice == "EXTENSION_REQUESTED":
		return "extension.requested"
	case notice == "PERMISSION_REQUESTED":
		return "permission.requested"
	case notice == "PAYMENT_RECEIVED":
		return "payment.received"
	case notice == "PAYMENT_REFUNDED":
		return "payment.refunded"
	case notice == "BATCH_FILED":
		return "batch.filed"
	case strings.HasPrefix(notice, "CHANGE_REQUEST_"):
		return "change_request.updated"
	}
	return "notice.other"
}

// webhookWants: does a webhook's event list take this type? Empty or "*" = everything; "dispute.*" = a family.
func webhookWants(events []string, typ string) bool {
	if len(events) == 0 {
		return true
	}
	for _, e := range events {
		if e == "*" || e == typ || (strings.HasSuffix(e, ".*") && strings.HasPrefix(typ, strings.TrimSuffix(e, "*"))) {
			return true
		}
	}
	return false
}

func validWebhookEvent(e string) bool {
	if e == "*" {
		return true
	}
	for _, ev := range webhookEvents {
		if ev.Type == e || (strings.HasSuffix(e, ".*") && strings.HasPrefix(ev.Type, strings.TrimSuffix(e, "*"))) {
			return true
		}
	}
	return false
}

func newEventID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "evt_" + hex.EncodeToString(b)
}

func newWebhookSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return "whsec_" + base64.RawURLEncoding.EncodeToString(b)
}

// ---- Queueing ----

// webhookEmit queues one event for every active webhook of the organization ("tpa:<id>" / "plan:<id>") that wants
// it. eventID makes it idempotent: the same id is queued once per webhook.
func (s *server) webhookEmit(ctx context.Context, tenant, org, typ, eventID string, data map[string]any) {
	if org == "" || strings.HasSuffix(org, ":") {
		return
	}
	rows, err := s.db.Query(ctx, `SELECT id::text, events FROM public.org_webhooks WHERE tenant=$1 AND org=$2 AND active`, tenant, org)
	if err != nil {
		return
	}
	type hook struct {
		id     string
		events []string
	}
	var hooks []hook
	for rows.Next() {
		var h hook
		if rows.Scan(&h.id, &h.events) == nil && webhookWants(h.events, typ) {
			hooks = append(hooks, h)
		}
	}
	rows.Close()
	if len(hooks) == 0 {
		return
	}
	if eventID == "" {
		eventID = newEventID()
	}
	body, _ := json.Marshal(map[string]any{"id": eventID, "type": typ, "created_at": time.Now().UTC().Format(time.RFC3339), "tenant": tenant, "data": data})
	for _, h := range hooks {
		_, _ = s.db.Exec(ctx, `
			INSERT INTO public.webhook_deliveries (tenant, webhook_id, event_id, event_type, payload)
			VALUES ($1,$2::uuid,$3,$4,$5::jsonb) ON CONFLICT (webhook_id, event_id) DO NOTHING`, tenant, h.id, eventID, typ, string(body))
	}
}

// webhookCaseData: the ids a dispute's event carries.
func (s *server) webhookCaseData(ctx context.Context, tenant, caseID string) map[string]any {
	d := map[string]any{}
	if caseID == "" {
		return d
	}
	d["case_id"] = caseID
	var num, client string
	_ = s.db.QueryRow(ctx, fmt.Sprintf(`
		SELECT c.case_number, coalesce((SELECT o.client_id::text FROM public.case_origin o WHERE o.tenant=$1 AND o.case_id=$2),'')
		FROM tenant_%s.cases c WHERE c.id::text=$2`, sanitizeTenant(tenant)), tenant, caseID).Scan(&num, &client)
	if num != "" {
		d["case_number"] = num
	}
	if client != "" {
		d["client_id"] = client
	}
	return d
}

// webhookNotice: a notice to an organization is also its event (called from notifyOrg).
func (s *server) webhookNotice(ctx context.Context, tenant, kind, orgID, caseID, notice string) {
	if notice == "WEBHOOK_DISABLED" {
		return
	}
	typ := webhookTypeFor(notice)
	data := s.webhookCaseData(ctx, tenant, caseID)
	if typ == "notice.other" {
		data["notice"] = notice
	}
	if typ == "change_request.updated" {
		data["status"] = strings.TrimPrefix(notice, "CHANGE_REQUEST_")
	}
	s.webhookEmit(ctx, tenant, kind+":"+orgID, typ, "", data)
}

// ---- Sending ----

var errWebhookAddress = errors.New("that address is not on the public internet")

// webhookPublicIP: an address the sender may reach (not ours, not private, not special-purpose).
func webhookPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, cidr := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "240.0.0.0/4", "64:ff9b::/96", "100::/64", "2001:db8::/32", "fc00::/7"} {
		if _, n, _ := net.ParseCIDR(cidr); n.Contains(ip) {
			return false
		}
	}
	return true
}

// webhookHTTP is the only client that calls partners: every connection is checked at dial time (so a name that
// resolves somewhere private, or changes to, is refused), https only, no proxy, no redirects.
var webhookHTTP = func() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil || !webhookPublicIP(net.ParseIP(host)) {
			return errWebhookAddress
		}
		return nil
	}}
	tr := &http.Transport{Proxy: nil, DialContext: dialer.DialContext, TLSHandshakeTimeout: 5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second, MaxIdleConns: 20, IdleConnTimeout: 60 * time.Second}
	return &http.Client{Transport: tr, Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}()

// checkWebhookURL: what a partner may register. A plain-words reason when not.
func checkWebhookURL(raw string) (string, string) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || raw == "" || len(raw) > 500 {
		return "", "enter the full https address your system receives events at, e.g. https://example.com/idre/events"
	}
	if u.Scheme != "https" {
		return "", "the address must start with https:// (events are only sent encrypted)"
	}
	if u.User != nil || u.Host == "" || u.Fragment != "" {
		return "", "enter a plain https address, without a user name, password or #part"
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		if !webhookPublicIP(ip) {
			return "", "that address is not on the public internet"
		}
	} else {
		if strings.EqualFold(host, "localhost") || !strings.Contains(host, ".") {
			return "", "use your system's public web address"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		cancel()
		if err != nil || len(ips) == 0 {
			return "", "that address doesn't resolve — check the spelling"
		}
		for _, a := range ips {
			if !webhookPublicIP(a.IP) {
				return "", "that address points inside a private network, so it can't receive events from us"
			}
		}
	}
	return u.String(), ""
}

func webhookSignature(secret string, ts int64, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(m, "%d.", ts)
	m.Write(body)
	return fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(m.Sum(nil)))
}

// webhookSend POSTs one event. It returns the answer's status (0 when there was none) and, on failure, why.
func webhookSend(ctx context.Context, target, secret, typ, deliveryID string, body []byte) (int, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, "bad address"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "idre-webhooks/1.0")
	req.Header.Set("X-Idre-Event", typ)
	req.Header.Set("X-Idre-Delivery", deliveryID)
	req.Header.Set("X-Idre-Signature", webhookSignature(secret, time.Now().Unix(), body))
	res, err := webhookHTTP.Do(req)
	if err != nil {
		msg := err.Error()
		switch {
		case errors.Is(err, errWebhookAddress):
			msg = errWebhookAddress.Error()
		case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline"):
			msg = "no answer within 15 seconds"
		case strings.Contains(msg, "certificate") || strings.Contains(msg, "x509"):
			msg = "the address's https certificate isn't valid"
		case strings.Contains(msg, "no such host"):
			msg = "the address doesn't resolve"
		case strings.Contains(msg, "refused"):
			msg = "the connection was refused"
		}
		return 0, msg
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	_ = res.Body.Close()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return res.StatusCode, ""
	}
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		return res.StatusCode, "the address answered with a redirect; give the final address"
	}
	return res.StatusCode, fmt.Sprintf("the address answered %d", res.StatusCode)
}

// webhookBackoff: when a failed delivery is tried again (after attempt n), and when it is given up.
var webhookBackoff = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 12 * time.Hour, 24 * time.Hour}

const webhookOffAfter = 72 * time.Hour

func (s *server) runWebhookSender(stop <-chan struct{}) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		if n := s.sendDueWebhooks(context.Background()); n > 0 {
			slog.Info("webhook deliveries sent", "count", n)
		}
	}
}

func (s *server) sendDueWebhooks(ctx context.Context) int {
	// Lease due rows (another replica skips them) for 2 minutes while they are sent.
	rows, err := s.db.Query(ctx, `
		UPDATE public.webhook_deliveries d SET next_at = now() + interval '2 minutes'
		FROM public.org_webhooks h
		WHERE h.id = d.webhook_id AND d.id IN (
		  SELECT id FROM public.webhook_deliveries WHERE status='PENDING' AND next_at <= now() ORDER BY next_at LIMIT 25 FOR UPDATE SKIP LOCKED)
		RETURNING d.id::text, d.tenant, d.webhook_id::text, d.event_type, d.payload::text, d.attempts, h.url, h.secret, h.active, h.org`)
	if err != nil {
		return 0
	}
	type due struct {
		id, tenant, hook, typ, payload, url, secret, org string
		attempts                                         int
		active                                           bool
	}
	var list []due
	for rows.Next() {
		var d due
		if rows.Scan(&d.id, &d.tenant, &d.hook, &d.typ, &d.payload, &d.attempts, &d.url, &d.secret, &d.active, &d.org) == nil {
			list = append(list, d)
		}
	}
	rows.Close()
	sent := 0
	for _, d := range list {
		if !d.active {
			_, _ = s.db.Exec(ctx, `UPDATE public.webhook_deliveries SET status='FAILED', last_error='the webhook is turned off' WHERE id::text=$1`, d.id)
			continue
		}
		code, why := webhookSend(ctx, d.url, d.secret, d.typ, d.id, []byte(d.payload))
		s.recordWebhookAttempt(ctx, d.tenant, d.org, d.hook, d.id, d.attempts+1, code, why)
		if why == "" {
			sent++
		}
	}
	return sent
}

func (s *server) recordWebhookAttempt(ctx context.Context, tenant, org, hookID, deliveryID string, attempt, code int, why string) {
	var status any
	if code > 0 {
		status = code
	}
	if why == "" {
		_, _ = s.db.Exec(ctx, `UPDATE public.webhook_deliveries SET status='DELIVERED', attempts=$2, last_status=$3, last_error='', delivered_at=now()
			WHERE id::text=$1`, deliveryID, attempt, status)
		_, _ = s.db.Exec(ctx, `UPDATE public.org_webhooks SET last_success_at=now(), failing_since=NULL WHERE id::text=$1`, hookID)
		return
	}
	if attempt > len(webhookBackoff) {
		_, _ = s.db.Exec(ctx, `UPDATE public.webhook_deliveries SET status='FAILED', attempts=$2, last_status=$3, last_error=$4 WHERE id::text=$1`,
			deliveryID, attempt, status, why)
	} else {
		_, _ = s.db.Exec(ctx, `UPDATE public.webhook_deliveries SET attempts=$2, last_status=$3, last_error=$4, next_at=now() + make_interval(secs => $5)
			WHERE id::text=$1`, deliveryID, attempt, status, why, webhookBackoff[attempt-1].Seconds())
	}
	// Failing for 3 days with nothing delivered meanwhile: turn it off and tell the organization.
	var off bool
	_ = s.db.QueryRow(ctx, `
		UPDATE public.org_webhooks SET failing_since = coalesce(failing_since, now()),
		       active = CASE WHEN failing_since < now() - make_interval(secs => $2) THEN false ELSE active END,
		       disabled_reason = CASE WHEN failing_since < now() - make_interval(secs => $2) THEN 'Turned off after 3 days of failed deliveries: ' || $3 ELSE disabled_reason END,
		       updated_at = now()
		WHERE id::text=$1 AND active
		RETURNING NOT active`, hookID, webhookOffAfter.Seconds(), why).Scan(&off)
	if off {
		if kind, id, ok := strings.Cut(org, ":"); ok {
			s.notifyOrg(ctx, tenant, kind, id, "", "WEBHOOK_DISABLED",
				"A webhook was turned off after 3 days of failed deliveries ("+why+"). Fix the address and turn it back on in API keys and webhooks.", "")
		}
	}
}

// ---- Watcher: status changes, invoices, letters ----

// webhookLetters are the letters to parties that become letter.sent.
var webhookLetters = []string{"acceptance", "ineligible", "dismissal", "withdrawal", "plan_opt_out", "rfi", "plan_notification",
	"final_order", "invoice", "estimate_cost", "documentation_not_received", "refund"}

func (s *server) runWebhookWatcher(stop <-chan struct{}) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		s.webhookWatch(context.Background())
	}
}

func (s *server) webhookWatch(ctx context.Context) {
	rows, err := s.db.Query(ctx, `SELECT DISTINCT tenant FROM public.org_webhooks WHERE active`)
	if err != nil {
		return
	}
	var tenants []string
	for rows.Next() {
		var t string
		if rows.Scan(&t) == nil {
			tenants = append(tenants, t)
		}
	}
	rows.Close()
	for _, t := range tenants {
		s.webhookWatchTenant(ctx, t)
	}
}

// webhookCursor: how far the watcher has read; started at now the first time (no events for the past).
func (s *server) webhookCursor(ctx context.Context, tenant, name string) (time.Time, bool) {
	var at time.Time
	if s.db.QueryRow(ctx, `SELECT at FROM public.webhook_cursors WHERE tenant=$1 AND name=$2`, tenant, name).Scan(&at) == nil {
		return at, true
	}
	_, _ = s.db.Exec(ctx, `INSERT INTO public.webhook_cursors (tenant, name, at) VALUES ($1,$2,now()) ON CONFLICT DO NOTHING`, tenant, name)
	return time.Time{}, false
}

func (s *server) setWebhookCursor(ctx context.Context, tenant, name string, at time.Time) {
	_, _ = s.db.Exec(ctx, `UPDATE public.webhook_cursors SET at=$3 WHERE tenant=$1 AND name=$2 AND at < $3`, tenant, name, at)
}

// webhookCaseOrgs: the organizations a dispute's events go to -- whoever filed it, and the health plan it is
// against once that plan has been told of it.
func (s *server) webhookCaseOrgs(ctx context.Context, tenant, caseID string) []string {
	rows, err := s.db.Query(ctx, `
		SELECT 'tpa:' || tpa_id::text FROM public.case_origin WHERE tenant=$1 AND case_id=$2 AND tpa_id IS NOT NULL
		UNION SELECT 'plan:' || health_plan_id::text FROM public.case_origin WHERE tenant=$1 AND case_id=$2 AND health_plan_id IS NOT NULL
		UNION SELECT 'plan:' || plan_id::text FROM public.case_respondents WHERE tenant=$1 AND case_id=$2 AND plan_id IS NOT NULL
		      AND (notified_at IS NOT NULL OR emailed_at IS NOT NULL)`, tenant, caseID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var o string
		if rows.Scan(&o) == nil {
			out = append(out, o)
		}
	}
	return out
}

const webhookOrgCaseSQL = `EXISTS (SELECT 1 FROM public.org_webhooks h WHERE h.tenant=$1 AND h.active AND (
	h.org IN (SELECT 'tpa:' || o.tpa_id::text FROM public.case_origin o WHERE o.tenant=$1 AND o.case_id=c.id::text AND o.tpa_id IS NOT NULL)
	OR h.org IN (SELECT 'plan:' || o.health_plan_id::text FROM public.case_origin o WHERE o.tenant=$1 AND o.case_id=c.id::text AND o.health_plan_id IS NOT NULL)
	OR h.org IN (SELECT 'plan:' || rs.plan_id::text FROM public.case_respondents rs WHERE rs.tenant=$1 AND rs.case_id=c.id::text AND rs.plan_id IS NOT NULL)))`

func (s *server) webhookWatchTenant(ctx context.Context, tenant string) {
	// One replica at a time per tenant.
	conn, err := s.db.Acquire(ctx)
	if err != nil {
		return
	}
	defer conn.Release()
	var locked bool
	if conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtext('webhook-watch:' || $1))`, tenant).Scan(&locked) != nil || !locked {
		return
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtext('webhook-watch:' || $1))`, tenant)
	}()
	t := sanitizeTenant(tenant)

	// Disputes whose status or stage changed.
	if since, ok := s.webhookCursor(ctx, tenant, "cases"); ok {
		rows, err := s.db.Query(ctx, fmt.Sprintf(`
			SELECT c.id::text, c.case_number, coalesce(c.status::text,''), coalesce(c.agency_status,''), c.updated_at,
			       w.case_id IS NOT NULL, coalesce(w.status,''), coalesce(w.stage,'')
			FROM tenant_%s.cases c LEFT JOIN public.webhook_watch w ON w.tenant=$1 AND w.case_id=c.id::text
			WHERE c.updated_at > $2 AND `+webhookOrgCaseSQL+`
			ORDER BY c.updated_at LIMIT 1000`, t), tenant, since)
		if err == nil {
			type chg struct {
				id, num, status, stage, was, wasStage string
				at                                    time.Time
				known                                 bool
			}
			var cs []chg
			for rows.Next() {
				var c chg
				if rows.Scan(&c.id, &c.num, &c.status, &c.stage, &c.at, &c.known, &c.was, &c.wasStage) == nil {
					cs = append(cs, c)
				}
			}
			rows.Close()
			last := since
			for _, c := range cs {
				if c.known && (c.status != c.was || c.stage != c.wasStage) {
					data := s.webhookCaseData(ctx, tenant, c.id)
					data["status"], data["stage"], data["previous_status"], data["previous_stage"] = c.status, c.stage, c.was, c.wasStage
					evt := fmt.Sprintf("evt_status_%s_%d", strings.ReplaceAll(c.id, "-", ""), c.at.UnixMicro())
					for _, org := range s.webhookCaseOrgs(ctx, tenant, c.id) {
						s.webhookEmit(ctx, tenant, org, "dispute.status_changed", evt, data)
					}
				}
				_, _ = s.db.Exec(ctx, `
					INSERT INTO public.webhook_watch (tenant, case_id, status, stage, seen_at) VALUES ($1,$2,$3,$4,now())
					ON CONFLICT (tenant, case_id) DO UPDATE SET status=EXCLUDED.status, stage=EXCLUDED.stage, seen_at=now()`, tenant, c.id, c.status, c.stage)
				if c.at.After(last) {
					last = c.at
				}
			}
			s.setWebhookCursor(ctx, tenant, "cases", last)
		}
	}

	// Review invoices issued (the initial fee is in the filing's own answer).
	if since, ok := s.webhookCursor(ctx, tenant, "invoices"); ok {
		rows, err := s.db.Query(ctx, fmt.Sprintf(`
			SELECT i.id::text, i.case_id, i.party, i.kind, i.amount_cents, coalesce(i.due_date::text,''), i.invoice_no, i.created_at, c.case_number
			FROM public.invoices i JOIN tenant_%s.cases c ON c.id::text=i.case_id
			WHERE i.tenant=$1 AND i.created_at > $2 AND i.kind <> 'INITIAL_FEE' AND `+webhookOrgCaseSQL+`
			ORDER BY i.created_at LIMIT 500`, t), tenant, since)
		if err == nil {
			type inv struct {
				id, caseID, party, kind, due, no, num string
				cents                                 int64
				at                                    time.Time
			}
			var list []inv
			for rows.Next() {
				var x inv
				if rows.Scan(&x.id, &x.caseID, &x.party, &x.kind, &x.cents, &x.due, &x.no, &x.at, &x.num) == nil {
					list = append(list, x)
				}
			}
			rows.Close()
			last := since
			for _, x := range list {
				// Billed to the provider side: the TPA that filed. Billed to the plan: the plan.
				for _, org := range s.webhookCaseOrgs(ctx, tenant, x.caseID) {
					if (x.party == "PROVIDER") != strings.HasPrefix(org, "tpa:") {
						continue
					}
					data := s.webhookCaseData(ctx, tenant, x.caseID)
					data["invoice_id"], data["invoice_no"], data["kind"], data["amount_cents"], data["due_date"] = x.id, x.no, x.kind, x.cents, x.due
					s.webhookEmit(ctx, tenant, org, "invoice.issued", "evt_invoice_"+strings.ReplaceAll(x.id, "-", ""), data)
				}
				if x.at.After(last) {
					last = x.at
				}
			}
			s.setWebhookCursor(ctx, tenant, "invoices", last)
		}
	}

	// Letters sent on its disputes.
	if since, ok := s.webhookCursor(ctx, tenant, "letters"); ok {
		rows, err := s.db.Query(ctx, fmt.Sprintf(`
			SELECT l.id, l.case_id, l.template, l.created_at
			FROM public.correspondence_log l JOIN tenant_%s.cases c ON c.id::text=l.case_id
			WHERE l.tenant=$1 AND l.created_at > $2 AND l.direction='OUT' AND l.delivery_status='SENT' AND l.template = ANY($3)
			  AND `+webhookOrgCaseSQL+`
			ORDER BY l.created_at LIMIT 500`, t), tenant, since, webhookLetters)
		if err == nil {
			type let struct {
				id             int64
				caseID, letter string
				at             time.Time
			}
			var list []let
			for rows.Next() {
				var x let
				if rows.Scan(&x.id, &x.caseID, &x.letter, &x.at) == nil {
					list = append(list, x)
				}
			}
			rows.Close()
			last := since
			for _, x := range list {
				data := s.webhookCaseData(ctx, tenant, x.caseID)
				data["letter"] = x.letter
				for _, org := range s.webhookCaseOrgs(ctx, tenant, x.caseID) {
					s.webhookEmit(ctx, tenant, org, "letter.sent", "evt_letter_"+strconv.FormatInt(x.id, 10), data)
				}
				if x.at.After(last) {
					last = x.at
				}
			}
			s.setWebhookCursor(ctx, tenant, "letters", last)
		}
	}
}

// webhookSeedWatch: what the organization's disputes look like now, so the next change is seen as one.
// Rows left from an earlier webhook are refreshed: nothing watched them while no webhook was on.
func (s *server) webhookSeedWatch(ctx context.Context, tenant, org string) {
	kind, id, _ := strings.Cut(org, ":")
	where := `EXISTS (SELECT 1 FROM public.case_origin o WHERE o.tenant=$1 AND o.case_id=c.id::text AND o.tpa_id::text=$2)`
	if kind == "plan" {
		where = `(EXISTS (SELECT 1 FROM public.case_origin o WHERE o.tenant=$1 AND o.case_id=c.id::text AND o.health_plan_id::text=$2)
			OR EXISTS (SELECT 1 FROM public.case_respondents rs WHERE rs.tenant=$1 AND rs.case_id=c.id::text AND rs.plan_id::text=$2))`
	}
	_, _ = s.db.Exec(ctx, fmt.Sprintf(`
		INSERT INTO public.webhook_watch (tenant, case_id, status, stage)
		SELECT $1, c.id::text, coalesce(c.status::text,''), coalesce(c.agency_status,'') FROM tenant_%s.cases c WHERE `+where+`
		ON CONFLICT (tenant, case_id) DO UPDATE SET status=EXCLUDED.status, stage=EXCLUDED.stage, seen_at=now()`, sanitizeTenant(tenant)), tenant, id)
	for _, name := range []string{"cases", "invoices", "letters"} {
		s.webhookCursor(ctx, tenant, name)
	}
}

// ---- Routes ----

// webhookCallerOrg: the organization whose webhooks the caller manages. TPA: admins, or an API key for the
// whole organization (keys limited to a client or to payments never reach here: tpa_client_scope.go).
func (s *server) webhookCallerOrg(r *http.Request, tenant, kind string) (string, int, string) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if kind == "tpa" {
		if !hasAnyRole(p, tpaRoles...) {
			return "", http.StatusForbidden, "forbidden"
		}
		org, err := s.tpaForPrincipal(r, tenant)
		if err != nil {
			return "", http.StatusNotFound, err.Error()
		}
		if !isAPIKeyPrincipal(p) && !s.tpaTeamAdmin(r, tenant, org.ID) {
			return "", http.StatusForbidden, "only your organization's admins can manage webhooks"
		}
		return "tpa:" + org.ID, 0, ""
	}
	org, err := s.healthPlanForPrincipal(r, tenant)
	if err != nil {
		return "", http.StatusNotFound, err.Error()
	}
	return "plan:" + org.ID, 0, ""
}

const webhookListSQL = `
	SELECT h.id::text AS id, h.url, h.events, h.description, h.active, h.disabled_reason, h.failing_since, h.last_success_at, h.created_at,
	       (SELECT count(*) FROM public.webhook_deliveries d WHERE d.webhook_id=h.id AND d.status='PENDING') AS pending,
	       (SELECT count(*) FROM public.webhook_deliveries d WHERE d.webhook_id=h.id AND d.status='FAILED' AND d.created_at > now() - interval '7 days') AS failed_7d,
	       (SELECT count(*) FROM public.webhook_deliveries d WHERE d.webhook_id=h.id AND d.status='DELIVERED' AND d.created_at > now() - interval '7 days') AS delivered_7d
	FROM public.org_webhooks h`

func (s *server) webhooksList(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenant := r.Context().Value(ctxTenant{}).(string)
		org, code, msg := s.webhookCallerOrg(r, tenant, kind)
		if org == "" {
			writeJSON(w, code, map[string]string{"error": msg})
			return
		}
		rows, err := s.queryRows(r, webhookListSQL+` WHERE h.tenant=$1 AND h.org=$2 ORDER BY h.created_at`, tenant, org)
		if err != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return
		}
		if rows == nil {
			rows = []map[string]any{}
		}
		evs := []webhookEvent{}
		for _, e := range webhookEvents {
			if e.For == "both" || (kind == "tpa") == (e.For == "tpa") {
				evs = append(evs, e)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"webhooks": rows, "events": evs})
	}
}

type webhookInput struct {
	URL         *string   `json:"url"`
	Events      *[]string `json:"events"`
	Description *string   `json:"description"`
	Active      *bool     `json:"active"`
}

func (in webhookInput) check() string {
	if in.Events != nil {
		if len(*in.Events) > 30 {
			return "too many events"
		}
		for _, e := range *in.Events {
			if !validWebhookEvent(e) {
				return "unknown event " + strconv.Quote(e) + " — see the events list in GET …/webhooks"
			}
		}
	}
	if in.Description != nil && len(*in.Description) > 200 {
		return "keep the description under 200 characters"
	}
	return ""
}

func (s *server) webhookCreate(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenant := r.Context().Value(ctxTenant{}).(string)
		p := r.Context().Value(ctxPrincipal{}).(principal)
		org, code, msg := s.webhookCallerOrg(r, tenant, kind)
		if org == "" {
			writeJSON(w, code, map[string]string{"error": msg})
			return
		}
		var in webhookInput
		if json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&in) != nil || in.URL == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": `send JSON: {"url": "https://…", "events": ["dispute.*"]}`})
			return
		}
		if m := in.check(); m != "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": m})
			return
		}
		target, why := checkWebhookURL(*in.URL)
		if why != "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": why})
			return
		}
		var n int
		_ = s.db.QueryRow(r.Context(), `SELECT count(*) FROM public.org_webhooks WHERE tenant=$1 AND org=$2`, tenant, org).Scan(&n)
		if n >= 5 {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "an organization can have up to 5 webhooks; delete one first"})
			return
		}
		events, desc := []string{}, ""
		if in.Events != nil {
			events = *in.Events
		}
		if in.Description != nil {
			desc = strings.TrimSpace(*in.Description)
		}
		secret := newWebhookSecret()
		var id string
		if err := s.db.QueryRow(r.Context(), `
			INSERT INTO public.org_webhooks (tenant, org, url, events, description, secret, created_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id::text`, tenant, org, target, events, desc, secret, p.Subject).Scan(&id); err != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return
		}
		s.webhookSeedWatch(r.Context(), tenant, org)
		s.logAudit(r.Context(), tenant, "", "WEBHOOK_CREATED", map[string]any{"org": org, "by": p.Subject, "webhook_id": id, "url": target, "events": events})
		rows, _ := s.queryRows(r, webhookListSQL+` WHERE h.id::text=$1`, id)
		out := map[string]any{"secret": secret}
		if len(rows) == 1 {
			out["webhook"] = rows[0]
		}
		writeJSON(w, http.StatusCreated, out)
	}
}

// webhookOwned: the webhook in the path, if it is the caller organization's.
func (s *server) webhookOwned(w http.ResponseWriter, r *http.Request, kind string) (tenant, org, id string, ok bool) {
	tenant = r.Context().Value(ctxTenant{}).(string)
	org, code, msg := s.webhookCallerOrg(r, tenant, kind)
	if org == "" {
		writeJSON(w, code, map[string]string{"error": msg})
		return "", "", "", false
	}
	id = chi.URLParam(r, "webhookId")
	var found bool
	_ = s.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM public.org_webhooks WHERE tenant=$1 AND org=$2 AND id::text=$3)`, tenant, org, id).Scan(&found)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such webhook for your organization"})
		return "", "", "", false
	}
	return tenant, org, id, true
}

func (s *server) webhookUpdate(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenant, org, id, ok := s.webhookOwned(w, r, kind)
		if !ok {
			return
		}
		p := r.Context().Value(ctxPrincipal{}).(principal)
		var in webhookInput
		if json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&in) != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "send JSON with url, events, description or active"})
			return
		}
		if m := in.check(); m != "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": m})
			return
		}
		var target any
		if in.URL != nil {
			t, why := checkWebhookURL(*in.URL)
			if why != "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": why})
				return
			}
			target = t
		}
		var events any
		if in.Events != nil {
			events = *in.Events
		}
		var desc any
		if in.Description != nil {
			desc = strings.TrimSpace(*in.Description)
		}
		var active any
		if in.Active != nil {
			active = *in.Active
		}
		// Turning it back on starts afresh: no failing clock, no reason shown.
		if _, err := s.db.Exec(r.Context(), `
			UPDATE public.org_webhooks SET url=coalesce($2,url), events=coalesce($3,events), description=coalesce($4,description),
			       active=coalesce($5,active),
			       failing_since = CASE WHEN $5::boolean IS TRUE THEN NULL ELSE failing_since END,
			       disabled_reason = CASE WHEN $5::boolean IS TRUE THEN '' WHEN $5::boolean IS FALSE THEN 'Turned off by your organization' ELSE disabled_reason END,
			       updated_at=now()
			WHERE id::text=$1`, id, target, events, desc, active); err != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return
		}
		if in.Active != nil && *in.Active {
			s.webhookSeedWatch(r.Context(), tenant, org)
		}
		s.logAudit(r.Context(), tenant, "", "WEBHOOK_UPDATED", map[string]any{"org": org, "by": p.Subject, "webhook_id": id})
		rows, _ := s.queryRows(r, webhookListSQL+` WHERE h.id::text=$1`, id)
		if len(rows) == 1 {
			writeJSON(w, http.StatusOK, rows[0])
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id})
	}
}

func (s *server) webhookDelete(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenant, org, id, ok := s.webhookOwned(w, r, kind)
		if !ok {
			return
		}
		p := r.Context().Value(ctxPrincipal{}).(principal)
		_, _ = s.db.Exec(r.Context(), `DELETE FROM public.org_webhooks WHERE id::text=$1`, id)
		s.logAudit(r.Context(), tenant, "", "WEBHOOK_DELETED", map[string]any{"org": org, "by": p.Subject, "webhook_id": id})
		writeJSON(w, http.StatusOK, map[string]string{"status": "DELETED"})
	}
}

func (s *server) webhookRotate(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenant, org, id, ok := s.webhookOwned(w, r, kind)
		if !ok {
			return
		}
		p := r.Context().Value(ctxPrincipal{}).(principal)
		secret := newWebhookSecret()
		_, _ = s.db.Exec(r.Context(), `UPDATE public.org_webhooks SET secret=$2, updated_at=now() WHERE id::text=$1`, id, secret)
		s.logAudit(r.Context(), tenant, "", "WEBHOOK_SECRET_ROTATED", map[string]any{"org": org, "by": p.Subject, "webhook_id": id})
		writeJSON(w, http.StatusOK, map[string]string{"secret": secret})
	}
}

// webhookTest sends webhook.test now and says what came back (it is kept in the deliveries too).
func (s *server) webhookTest(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenant, org, id, ok := s.webhookOwned(w, r, kind)
		if !ok {
			return
		}
		var target, secret string
		if s.db.QueryRow(r.Context(), `SELECT url, secret FROM public.org_webhooks WHERE id::text=$1`, id).Scan(&target, &secret) != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return
		}
		evt := newEventID()
		body, _ := json.Marshal(map[string]any{"id": evt, "type": "webhook.test", "created_at": time.Now().UTC().Format(time.RFC3339), "tenant": tenant,
			"data": map[string]any{"webhook_id": id, "message": "A test event from the dispute portal. Answer 2xx to show you received it."}})
		var deliveryID string
		if s.db.QueryRow(r.Context(), `
			INSERT INTO public.webhook_deliveries (tenant, webhook_id, event_id, event_type, payload, next_at)
			VALUES ($1,$2::uuid,$3,'webhook.test',$4::jsonb, now() + interval '1 hour') RETURNING id::text`, tenant, id, evt, string(body)).Scan(&deliveryID) != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return
		}
		// Send the stored bytes, exactly what a retry would send.
		var stored string
		_ = s.db.QueryRow(r.Context(), `SELECT payload::text FROM public.webhook_deliveries WHERE id::text=$1`, deliveryID).Scan(&stored)
		code, why := webhookSend(r.Context(), target, secret, "webhook.test", deliveryID, []byte(stored))
		// A test that fails is not retried: mark it FAILED rather than PENDING.
		if why == "" {
			s.recordWebhookAttempt(r.Context(), tenant, org, id, deliveryID, 1, code, "")
		} else {
			_, _ = s.db.Exec(r.Context(), `UPDATE public.webhook_deliveries SET status='FAILED', attempts=1, last_status=$2, last_error=$3 WHERE id::text=$1`,
				deliveryID, map[bool]any{true: code, false: nil}[code > 0], why)
		}
		writeJSON(w, http.StatusOK, map[string]any{"delivered": why == "", "status": code, "error": why, "delivery_id": deliveryID, "event_id": evt})
	}
}

func (s *server) webhookDeliveries(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _, id, ok := s.webhookOwned(w, r, kind)
		if !ok {
			return
		}
		rows, err := s.queryRows(r, `
			SELECT id::text AS id, event_id, event_type, status, attempts, last_status, last_error, created_at, delivered_at,
			       CASE WHEN status='PENDING' THEN next_at END AS next_attempt_at, payload
			FROM public.webhook_deliveries WHERE webhook_id::text=$1 ORDER BY created_at DESC LIMIT 100`, id)
		if err != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return
		}
		if rows == nil {
			rows = []map[string]any{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"deliveries": rows})
	}
}

func (s *server) webhookRetry(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _, id, ok := s.webhookOwned(w, r, kind)
		if !ok {
			return
		}
		tag, err := s.db.Exec(r.Context(), `
			UPDATE public.webhook_deliveries SET status='PENDING', next_at=now(), attempts=0
			WHERE webhook_id::text=$1 AND id::text=$2 AND status <> 'PENDING'`, id, chi.URLParam(r, "deliveryId"))
		if err != nil || tag.RowsAffected() == 0 {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such finished delivery on this webhook"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "PENDING"})
	}
}
