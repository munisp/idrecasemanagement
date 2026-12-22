package main

// Secure links, second round (scripts/share_protect_20261222.sql):
//   - a link may carry a password, asked before anything else;
//   - a name-and-email visitor confirms the e-mail with a one-time code before anything opens, so
//     the watermark names a checked person;
//   - every view-only page carries a hidden trace code, and staff can bring it out of a leaked
//     screenshot and look up who it was shown to;
//   - the viewer page hides itself when it loses focus and on screen-capture keys, and reports them;
//   - the link's creator is alerted when it is opened, approved, or used unusually;
//   - recipients may approve a shared document or ask for changes through the link.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"
	_ "golang.org/x/image/webp"
)

const (
	shareCodeTTL      = 10 * time.Minute
	shareCodeAttempts = 5
	sharePasswordMin  = 8
)

// ---- link password --------------------------------------------------------------------------------

func hashSharePassword(pw string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	return string(b), err
}

func sharePwCookieName(token string) string { return "idre_sharepw_" + token[:16] }

// sharePwCookieValue proves the password was given without keeping it: only someone who knows the
// stored hash (the server) can produce it.
func sharePwCookieValue(token, hash string) string {
	sum := sha256.Sum256([]byte("share-pw:" + token + ":" + hash))
	return hex.EncodeToString(sum[:])
}

func sharePasswordOK(r *http.Request, g *shareGrant) bool {
	if g.PasswordHash == "" {
		return true
	}
	c, err := r.Cookie(sharePwCookieName(g.Token))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(sharePwCookieValue(g.Token, g.PasswordHash))) == 1
}

// sharePassword checks a link's password and sets the cookie that remembers it until the link expires.
func (s *server) sharePassword(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	if !s.shareThrottle(w, r, token) {
		return
	}
	g, err := s.peekShare(r, token)
	if err != nil || g.PasswordHash == "" {
		http.Redirect(w, r, "/api/share/"+token, http.StatusSeeOther)
		return
	}
	// Ten tries per address per quarter hour: enough for typos, too few to guess.
	if n, err := s.rds.incrExpire(s.cfg.RedisPrefix+":rl:sharepw:"+token[:16]+":"+clientIP(r), 900); err == nil && n > 10 {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, sharePage("Too many tries", `<p>Too many wrong passwords. Wait fifteen minutes, or ask the sender for the password again.</p>`, ""))
		return
	}
	_ = r.ParseForm()
	if bcrypt.CompareHashAndPassword([]byte(g.PasswordHash), []byte(r.PostFormValue("password"))) != nil {
		s.recordShareVisitDetail(r, g, "password_failed", shareViewer{}, "", "")
		http.Redirect(w, r, "/api/share/"+token+"?pw=wrong", http.StatusSeeOther)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: sharePwCookieName(token), Value: sharePwCookieValue(token, g.PasswordHash),
		Path: "/api/share/" + token, Expires: g.ExpiresAt, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/api/share/"+token, http.StatusSeeOther)
}

func sharePasswordForm(token string, wrong bool) string {
	msg := ""
	if wrong {
		msg = `<p style="color:#b91c1c"><b>That password is not right.</b> Check it and try again.</p>`
	}
	return fmt.Sprintf(`<p>This link is protected with a password. The sender gives it to you separately from the link.</p>%s
		<form method="post" action="/api/share/%s/password">
		  <p><label>Password<br><input name="password" type="password" required autocomplete="off" style="width:100%%;padding:10px"></label></p>
		  <button type="submit">Open</button></form>`, msg, escHTML(token))
}

// ---- name and e-mail, confirmed with a one-time code ----------------------------------------------

func newShareCode() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(1000000))
	return fmt.Sprintf("%06d", n.Int64())
}

func shareCodeHash(token, code string) string {
	sum := sha256.Sum256([]byte("share-code:" + token + ":" + code))
	return hex.EncodeToString(sum[:])
}

// emailShareCode sends the one-time code to the address the visitor gave.
func (s *server) emailShareCode(g *shareGrant, name, email, code, caseNumber string) error {
	body := fmt.Sprintf("Hello %s,\n\nYour code to open the documents shared with you for case %s is:\n\n    %s\n\n"+
		"It works for 10 minutes. If you did not ask for it, ignore this e-mail: nothing opens without the code.\n", name, caseNumber, code)
	return s.sendMail(g.Tenant, []string{email}, nil, "Your code to open shared documents ("+caseNumber+")", body)
}

// identifiedVisit reads the visitor's cookie: the visit, and whether its e-mail is confirmed.
func (s *server) identifiedVisit(r *http.Request, g *shareGrant) (id, name, email string, verified, ok bool) {
	c, err := r.Cookie(shareCookieName(g.Token))
	if err != nil {
		return
	}
	vid, secret, found := strings.Cut(c.Value, ".")
	if !found || len(secret) < 32 {
		return
	}
	var hash string
	var at *time.Time
	if s.db.QueryRow(r.Context(), `
		SELECT coalesce(name,''), coalesce(email,''), coalesce(secret_hash,''), verified_at FROM public.share_link_visits
		WHERE id::text=$1 AND token=$2 AND action='identify'`, vid, g.Token).Scan(&name, &email, &hash, &at) != nil {
		return
	}
	sum := sha256.Sum256([]byte(secret))
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(hash)) != 1 {
		return
	}
	return vid, name, email, at != nil, true
}

// shareVerify checks the one-time code and, when right, opens the link for this visitor.
func (s *server) shareVerify(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	if !s.shareThrottle(w, r, token) {
		return
	}
	g, err := s.peekShare(r, token)
	if err != nil || g.Access != shareAccessIdentified || !sharePasswordOK(r, g) {
		http.Redirect(w, r, "/api/share/"+token, http.StatusSeeOther)
		return
	}
	vid, name, email, verified, ok := s.identifiedVisit(r, g)
	if !ok || verified {
		http.Redirect(w, r, "/api/share/"+token, http.StatusSeeOther)
		return
	}
	_ = r.ParseForm()
	code := strings.TrimSpace(r.PostFormValue("code"))
	var hash string
	var expires *time.Time
	var tries int
	_ = s.db.QueryRow(r.Context(), `SELECT coalesce(code_hash,''), code_expires, code_attempts FROM public.share_link_visits WHERE id::text=$1`, vid).
		Scan(&hash, &expires, &tries)
	switch {
	case tries >= shareCodeAttempts:
		http.Redirect(w, r, "/api/share/"+token+"?code=locked", http.StatusSeeOther)
		return
	case expires == nil || time.Now().After(*expires):
		http.Redirect(w, r, "/api/share/"+token+"?code=expired", http.StatusSeeOther)
		return
	case subtle.ConstantTimeCompare([]byte(shareCodeHash(token, code)), []byte(hash)) != 1:
		_, _ = s.db.Exec(r.Context(), `UPDATE public.share_link_visits SET code_attempts = code_attempts + 1 WHERE id::text=$1`, vid)
		http.Redirect(w, r, "/api/share/"+token+"?code=wrong", http.StatusSeeOther)
		return
	}
	_, _ = s.db.Exec(r.Context(), `UPDATE public.share_link_visits SET verified_at = now(), code_hash = NULL WHERE id::text=$1`, vid)
	v := shareViewer{Label: fmt.Sprintf("%s (%s)", name, email), Name: name, Email: email}
	s.logActivity(r.Context(), g.Tenant, g.CaseID, "SHARE_VERIFIED",
		fmt.Sprintf("%s (%s) confirmed their e-mail with a one-time code and opened a secure link", name, email))
	s.shareAlert(r, g, "opened", v, "")
	http.Redirect(w, r, "/api/share/"+token, http.StatusSeeOther)
}

func shareCodeForm(token, email, state string) string {
	msg := map[string]string{
		"wrong":   `<p style="color:#b91c1c"><b>That code is not right.</b> Check the e-mail and try again.</p>`,
		"expired": `<p style="color:#b91c1c"><b>That code has expired.</b> Ask for a new one below.</p>`,
		"locked":  `<p style="color:#b91c1c"><b>Too many wrong codes.</b> Ask for a new one below.</p>`,
	}[state]
	return fmt.Sprintf(`<p>We sent a six-digit code to <b>%s</b>. Enter it to open the documents.</p>%s
		<form method="post" action="/api/share/%s/verify">
		  <p><label>Code<br><input name="code" inputmode="numeric" pattern="[0-9]{6}" maxlength="6" required autocomplete="one-time-code" style="width:100%%;padding:10px;font-size:20px;letter-spacing:4px"></label></p>
		  <button type="submit">Open documents</button></form>
		<p class="muted">No e-mail after a few minutes? Check your spam folder, or <a href="/api/share/%s?again=1">enter your details again</a> for a new code.</p>`,
		escHTML(email), msg, escHTML(token), escHTML(token))
}

// ---- access alerts ---------------------------------------------------------------------------------

// kcUserEmail: a staff member's e-mail address, for alerts.
func (s *server) kcUserEmail(ctx context.Context, userID string) string {
	if userID == "" || userID == "system" || strings.Contains(userID, ":") {
		return ""
	}
	tok, err := s.kcAdminToken(ctx)
	if err != nil {
		return ""
	}
	resp, err := s.kcDo(ctx, http.MethodGet, "/admin/realms/idre/users/"+userID, tok, nil)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var u struct {
		Email string `json:"email"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&u) != nil {
		return ""
	}
	return u.Email
}

// shareAlert tells the link's creator what happened: in the portal at once, and by e-mail.
// "opened" alerts once a day per visitor; approvals, capture attempts and unusual use always do
// (capped). Several addresses or many downloads in an hour also alert the whole case team.
func (s *server) shareAlert(r *http.Request, g *shareGrant, what string, v shareViewer, detail string) {
	ctx := r.Context()
	var creator, label string
	_ = s.db.QueryRow(ctx, `SELECT coalesce(created_by,''), coalesce(label,'') FROM public.share_links WHERE token=$1`, g.Token).Scan(&creator, &label)
	who := v.Label
	if who == "" {
		who = "someone with the link"
	}
	window, limit := 3600, int64(20)
	if what == "opened" || what == "downloaded" {
		window, limit = 86400, 1
	}
	sumWho := sha256.Sum256([]byte(who))
	key := fmt.Sprintf("%s:sharealert:%s:%s:%s", s.cfg.RedisPrefix, g.Token[:16], what, hex.EncodeToString(sumWho[:6]))
	caseNumber := s.shareCaseNumber(ctx, g)
	linkName := label
	if linkName == "" {
		linkName = shareWhat(g.ObjectKey)
	}
	body := fmt.Sprintf("%s %s a secure link on case %s (%s)", who, what, caseNumber, linkName)
	if detail != "" {
		body += ": " + detail
	}
	if n, err := s.rds.incrExpire(key, window); err != nil || n <= limit {
		s.sendShareAlert(r, g, creator, shareAlertType(what), body)
	}
	// Unusual use: five or more addresses, or ten or more downloads, within the hour.
	var ips, downloads int
	_ = s.db.QueryRow(ctx, `
		SELECT count(DISTINCT ip), count(*) FILTER (WHERE action='download')
		FROM public.share_link_visits WHERE token=$1 AND created_at > now() - interval '1 hour'`, g.Token).Scan(&ips, &downloads)
	if ips >= 5 || downloads >= 10 {
		if n, err := s.rds.incrExpire(s.cfg.RedisPrefix+":sharealert:unusual:"+g.Token[:16], 3600); err == nil && n == 1 {
			msg := fmt.Sprintf("Unusual use of a secure link on case %s (%s): %d different addresses and %d downloads in the last hour. Consider turning it off.",
				caseNumber, linkName, ips, downloads)
			s.logActivity(ctx, g.Tenant, g.CaseID, "SHARE_UNUSUAL", msg)
			s.caseAlertAll(r, g.Tenant, g.CaseID, "SHARE_UNUSUAL", msg, "")
			s.sendShareAlert(r, g, creator, "SHARE_UNUSUAL", msg)
		}
	}
}

// shareAlertType: the notification type for an alert's wording.
func shareAlertType(what string) string {
	switch {
	case what == "opened":
		return "SHARE_OPENED"
	case what == "downloaded":
		return "SHARE_DOWNLOADED"
	case strings.Contains(what, "captured"):
		return "SHARE_CAPTURE"
	case strings.Contains(what, "approved"):
		return "SHARE_APPROVED"
	case strings.Contains(what, "changes"):
		return "SHARE_CHANGES_REQUESTED"
	}
	return "SHARE_ALERT"
}

func (s *server) sendShareAlert(r *http.Request, g *shareGrant, creator, typ, body string) {
	if creator == "" || creator == "system" {
		s.caseAlert(r, g.Tenant, g.CaseID, typ, body, "", "CASE_MANAGER")
		return
	}
	s.notify(r, g.Tenant, creator, typ, body, "#/cases/"+g.CaseID)
	tenant, caseLink := g.Tenant, strings.TrimRight(s.cfg.PortalBaseURL, "/")+"/app.html#/cases/"+g.CaseID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if to := s.kcUserEmail(ctx, creator); to != "" {
			_ = s.sendMail(tenant, []string{to}, nil, "Secure link activity: "+truncate(body, 90),
				body+".\n\nOpen the case: "+caseLink+"\n\nYou get this because you created the link.")
		}
	}()
}

// ---- visits with trace codes, and capture events ---------------------------------------------------

const traceAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

func newTraceCode() string {
	b := make([]byte, 8)
	for i := range b {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(traceAlphabet))))
		b[i] = traceAlphabet[n.Int64()]
	}
	return string(b[:4]) + "-" + string(b[4:])
}

// recordShareVisitDetail is recordShareVisit with what happened in words and, for a view, its trace code.
func (s *server) recordShareVisitDetail(r *http.Request, g *shareGrant, action string, v shareViewer, detail, trace string) {
	_, _ = s.db.Exec(r.Context(), `
		INSERT INTO public.share_link_visits (token, tenant, case_id, action, name, email, user_sub, org, ip, user_agent, detail, trace_code)
		VALUES ($1,$2,$3,$4,nullif($5,''),nullif($6,''),nullif($7,''),nullif($8,''),$9,left($10,300),nullif($11,''),nullif($12,''))`,
		g.Token, g.Tenant, g.CaseID, action, v.Name, v.Email, v.Sub, v.Org, clientIP(r), r.UserAgent(), detail, trace)
	if action == "view" {
		_, _ = s.db.Exec(r.Context(), `UPDATE public.share_links SET views = views + 1 WHERE token=$1`, g.Token)
	}
}

var captureKinds = map[string]string{
	"printscreen": "the Print Screen key",
	"capture":     "a screenshot shortcut",
	"print":       "printing",
	"devtools":    "the browser's developer tools",
}

// shareEvent: the viewer page reports a likely capture attempt. Keyed by the view's trace code,
// so it needs no session and works from the portal's sandboxed frame.
func (s *server) shareEvent(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Trace string `json:"trace"`
		Kind  string `json:"kind"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 512)).Decode(&in)
	what, known := captureKinds[in.Kind]
	if !known || len(in.Trace) != 9 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if n, err := s.rds.incrExpire(s.cfg.RedisPrefix+":rl:shareevent:"+in.Trace, 3600); err == nil && n > 20 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var token, name, email, sub, org, doc string
	if s.db.QueryRow(r.Context(), `
		SELECT token, coalesce(name,''), coalesce(email,''), coalesce(user_sub,''), coalesce(org,''), coalesce(detail,'')
		FROM public.share_link_visits WHERE trace_code=$1 AND action='view'`, in.Trace).Scan(&token, &name, &email, &sub, &org, &doc) != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	g, err := s.grantAny(r.Context(), token)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	v := shareViewer{Name: name, Email: email, Sub: sub, Org: org, Label: shareVisitWho(name, email, sub, org)}
	s.recordShareVisitDetail(r, g, "capture", v, in.Kind+" · "+doc, in.Trace)
	msg := fmt.Sprintf("Possible screen capture: %s used %s while viewing %q (view-only, ref %s)", v.Label, what, doc, in.Trace)
	s.logActivity(r.Context(), g.Tenant, g.CaseID, "SHARE_CAPTURE", msg)
	s.shareAlert(r, g, "may have captured a page from", v, fmt.Sprintf("%s on %q (ref %s)", what, doc, in.Trace))
	w.WriteHeader(http.StatusNoContent)
}

// grantAny reads a link whatever its state (a capture report can arrive just after it expires).
func (s *server) grantAny(ctx context.Context, token string) (*shareGrant, error) {
	return scanShareGrant(s.db.QueryRow(ctx, `SELECT `+shareGrantCols+` FROM public.share_links WHERE token=$1`, token))
}

func shareVisitWho(name, email, sub, org string) string {
	switch {
	case name != "" && email != "":
		return fmt.Sprintf("%s (%s)", name, email)
	case sub != "":
		return "signed-in user " + sub + map[bool]string{true: " · " + org, false: ""}[org != ""]
	}
	return "someone with the link"
}

// ---- staff: trace a leaked copy --------------------------------------------------------------------

// shareTraceLookup: who a trace code was shown to, when, from where, through which link.
func (s *server) shareTraceLookup(w http.ResponseWriter, r *http.Request) {
	if !shareStaff(w, r) {
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	code := strings.ToUpper(strings.TrimSpace(chi.URLParam(r, "code")))
	if len(code) == 8 {
		code = code[:4] + "-" + code[4:]
	}
	var caseID, name, email, sub, org, ip, ua, doc, label, caseNumber string
	var at time.Time
	err := s.db.QueryRow(r.Context(), fmt.Sprintf(`
		SELECT v.case_id, coalesce(v.name,''), coalesce(v.email,''), coalesce(v.user_sub,''), coalesce(v.org,''), coalesce(v.ip,''),
		       coalesce(v.user_agent,''), coalesce(v.detail,''), coalesce(l.label,''), v.created_at, coalesce(c.case_number,'')
		FROM public.share_link_visits v JOIN public.share_links l ON l.token=v.token
		LEFT JOIN tenant_%s.cases c ON c.id::text=v.case_id
		WHERE v.trace_code=$1 AND v.tenant=$2 AND v.action='view'`, sanitizeTenant(tenant)), code, tenant).
		Scan(&caseID, &name, &email, &sub, &org, &ip, &ua, &doc, &label, &at, &caseNumber)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no view has that reference code"})
		return
	}
	p := r.Context().Value(ctxPrincipal{}).(principal)
	s.logAudit(r.Context(), tenant, caseID, "SHARE_TRACE_LOOKUP", map[string]any{"by": p.Subject, "code": code})
	writeJSON(w, http.StatusOK, map[string]any{"code": code, "case_id": caseID, "case_number": caseNumber, "viewer": shareVisitWho(name, email, sub, org),
		"name": name, "email": email, "org": org, "ip": ip, "user_agent": ua, "document": doc, "link": label, "viewed_at": at})
}

// shareTraceReveal: a screenshot in, the same picture with its faint marks made dark, out.
func (s *server) shareTraceReveal(w http.ResponseWriter, r *http.Request) {
	if !shareStaff(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 20<<20)
	if err := r.ParseMultipartForm(20 << 20); err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "send one picture up to 20 MB"})
		return
	}
	f, _, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "file field required"})
		return
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "send a PNG, JPEG, GIF or WebP picture"})
		return
	}
	if b := img.Bounds(); b.Dx()*b.Dy() > 40_000_000 {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "the picture is too large"})
		return
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, revealTrace(img)); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not process the picture"})
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

// ---- approvals through a link ----------------------------------------------------------------------

type shareDecisionIn struct {
	Decision string `json:"decision"`
	Comment  string `json:"comment"`
	Doc      string `json:"doc"`
}

func (s *server) recordShareDecision(r *http.Request, g *shareGrant, v shareViewer, in shareDecisionIn) error {
	in.Decision = strings.ToUpper(strings.TrimSpace(in.Decision))
	if in.Decision != "APPROVED" && in.Decision != "CHANGES_REQUESTED" {
		return fmt.Errorf("choose approve or request changes")
	}
	in.Comment = strings.TrimSpace(in.Comment)
	if in.Decision == "CHANGES_REQUESTED" && len(in.Comment) < 3 {
		return fmt.Errorf("say what needs to change")
	}
	if len(in.Comment) > 4000 {
		in.Comment = in.Comment[:4000]
	}
	if _, err := s.db.Exec(r.Context(), `
		INSERT INTO public.share_link_decisions (token, tenant, case_id, decision, comment, doc_name, name, email, user_sub, org, ip)
		VALUES ($1,$2,$3,$4,nullif($5,''),nullif($6,''),nullif($7,''),nullif($8,''),nullif($9,''),nullif($10,''),$11)`,
		g.Token, g.Tenant, g.CaseID, in.Decision, in.Comment, in.Doc, v.Name, v.Email, v.Sub, v.Org, clientIP(r)); err != nil {
		return fmt.Errorf("could not record your answer, try again")
	}
	word := map[string]string{"APPROVED": "approved", "CHANGES_REQUESTED": "asked for changes to"}[in.Decision]
	what := in.Doc
	if what == "" {
		what = "the shared documents"
	}
	msg := fmt.Sprintf("%s %s %s", v.Label, word, what)
	if in.Comment != "" {
		msg += ": " + in.Comment
	}
	s.logActivity(r.Context(), g.Tenant, g.CaseID, "SHARE_"+in.Decision, msg)
	s.caseAlertAll(r, g.Tenant, g.CaseID, "SHARE_"+in.Decision, msg+" (secure link)", "")
	s.shareAlert(r, g, word, v, in.Comment)
	return nil
}

// shareDecision: a name-and-email recipient answers through the public page.
func (s *server) shareDecision(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	if !s.shareThrottle(w, r, token) {
		return
	}
	g, err := s.peekShare(r, token)
	if err != nil || !g.AskApproval {
		http.Redirect(w, r, "/api/share/"+token, http.StatusSeeOther)
		return
	}
	v, need := s.publicViewer(r, g)
	if need != "" || v.Email == "" {
		http.Redirect(w, r, "/api/share/"+token, http.StatusSeeOther)
		return
	}
	_ = r.ParseForm()
	in := shareDecisionIn{Decision: r.PostFormValue("decision"), Comment: r.PostFormValue("comment"), Doc: r.PostFormValue("doc")}
	if err := s.recordShareDecision(r, g, v, in); err != nil {
		http.Redirect(w, r, "/api/share/"+token+"?decision=error", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/api/share/"+token+"?decision=done", http.StatusSeeOther)
}

// sharedDecision: a signed-in recipient (restricted link) answers from the portal.
func (s *server) sharedDecision(w http.ResponseWriter, r *http.Request) {
	g, v, ok := s.signedInShare(w, r)
	if !ok {
		return
	}
	if !g.AskApproval {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "this link does not ask for approval"})
		return
	}
	var in shareDecisionIn
	_ = json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&in)
	if err := s.recordShareDecision(r, g, v, in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// lastShareDecision: this recipient's latest answer on the link, if any.
func (s *server) lastShareDecision(ctx context.Context, token string, v shareViewer) (string, string) {
	var d, c string
	_ = s.db.QueryRow(ctx, `
		SELECT decision, coalesce(comment,'') FROM public.share_link_decisions
		WHERE token=$1 AND ((email IS NOT NULL AND email=nullif($2,'')) OR (user_sub IS NOT NULL AND user_sub=nullif($3,'')))
		ORDER BY created_at DESC LIMIT 1`, token, v.Email, v.Sub).Scan(&d, &c)
	return d, c
}

func shareDecisionForm(token, last, state string) string {
	head := `<h2 style="font-size:17px;margin-top:28px">Your answer</h2><p>The sender asked you to approve these documents, or say what needs to change.</p>`
	switch {
	case state == "done":
		head = `<h2 style="font-size:17px;margin-top:28px">Thank you</h2><p>Your answer is recorded on the case and the sender has been told.</p>`
	case state == "error":
		head += `<p style="color:#b91c1c"><b>Your answer was not recorded.</b> To ask for changes, say what needs to change.</p>`
	case last == "APPROVED":
		head += `<p class="muted">You approved earlier. You can change your answer.</p>`
	case last == "CHANGES_REQUESTED":
		head += `<p class="muted">You asked for changes earlier. You can change your answer.</p>`
	}
	return head + fmt.Sprintf(`<form method="post" action="/api/share/%s/decision">
		<p><label>Comment (needed when asking for changes)<br><textarea name="comment" rows="3" maxlength="4000" style="width:100%%;padding:10px"></textarea></label></p>
		<p><button type="submit" name="decision" value="APPROVED">Approve</button>
		   <button type="submit" name="decision" value="CHANGES_REQUESTED" style="background:#7c2d12">Request changes</button></p></form>`, escHTML(token))
}
