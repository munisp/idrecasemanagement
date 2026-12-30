package main

// Document sharing controls for secure download links (Dec 2026, for TPAs and health plans).
//
//   - Access: a link is public (anyone holding it), identified (anyone who first gives a
//     name and e-mail, which is recorded), or restricted (only signed-in office staff who may
//     see the case, and signed-in users of the TPAs / health plans the link names).
//   - View and download are separate rights: per link for public/identified links, per
//     organization for restricted ones. Viewing never spends a use; downloading does.
//   - Expiry can be changed and a link can be turned off at any time (revoked).
//   - Watermark: every copy is stamped with who it was shared with, the case and the date.
//   - Every identify / view / download is recorded (share_link_visits) and shown to staff.
//
// Upload links are unchanged: they stay public, as before. Existing download links default
// to public + download allowed + no watermark, which is exactly how they behaved.

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"net/http"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

const (
	shareAccessPublic     = "public"
	shareAccessIdentified = "identified"
	shareAccessRestricted = "restricted"
	// The most a viewed or watermarked document may be: it is read whole into memory.
	shareInlineMax = 60 << 20
)

var shareTokenOnly = regexp.MustCompile(`^[0-9a-f]{48}$`)

// shareOrg is one organization a restricted link is shared with.
type shareOrg struct {
	Kind        string `json:"kind"` // tpa | plan
	ID          string `json:"id"`
	Name        string `json:"name"`
	CanView     bool   `json:"can_view"`
	CanDownload bool   `json:"can_download"`
	Role        string `json:"role,omitempty"` // filer | respondent (caseShareOrgs only)
}

// shareViewer is who is using a link, as far as the link needs to know.
type shareViewer struct {
	Label       string // for the watermark and the log: "Jane Doe (jane@x.com)", "jdoe · Acme TPA"
	Name, Email string
	Sub, Org    string
	CanView     bool
	CanDownload bool
}

// ---- staff: the organizations on a case, creating, listing, revoking ---------------------------

// caseShareOrgs: the TPAs and health plans associated with a case -- who filed it and who responds.
func (s *server) caseShareOrgs(ctx context.Context, tenant, caseID string) []shareOrg {
	out := []shareOrg{}
	seen := map[string]bool{}
	add := func(kind, id, name, role string) {
		if id == "" || seen[kind+id] {
			return
		}
		seen[kind+id] = true
		out = append(out, shareOrg{Kind: kind, ID: id, Name: name, Role: role})
	}
	rows, err := s.db.Query(ctx, `
		SELECT 'tpa', t.id::text, t.name, 'filer' FROM public.case_origin o JOIN public.tpas t ON t.id = o.tpa_id
		 WHERE o.tenant=$1 AND o.case_id::text=$2
		UNION ALL
		SELECT 'plan', h.id::text, h.name, 'filer' FROM public.case_origin o JOIN public.health_plans h ON h.id = o.health_plan_id
		 WHERE o.tenant=$1 AND o.case_id::text=$2
		UNION ALL
		SELECT 'plan', h.id::text, h.name, 'respondent' FROM public.case_respondents r JOIN public.health_plans h ON h.id = r.plan_id
		 WHERE r.tenant=$1 AND r.case_id::text=$2
		UNION ALL
		SELECT 'tpa', t.id::text, t.name, 'respondent' FROM public.case_respondents r JOIN public.tpas t ON t.id = r.tpa_id
		 WHERE r.tenant=$1 AND r.case_id::text=$2`, tenant, caseID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var kind, id, name, role string
		if rows.Scan(&kind, &id, &name, &role) == nil {
			add(kind, id, name, role)
		}
	}
	return out
}

func (s *server) getCaseShareOrgs(w http.ResponseWriter, r *http.Request) {
	if !shareStaff(w, r) {
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	writeJSON(w, http.StatusOK, map[string]any{"orgs": s.caseShareOrgs(r.Context(), tenant, chi.URLParam(r, "caseId"))})
}

func shareStaff(w http.ResponseWriter, r *http.Request) bool {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, "CASE_MANAGER", "PM", "QA", "CODER", "NURSE_PHYSICIAN", "ATTORNEY", "FEDERAL_ADMIN", "PLATFORM_ADMIN", serviceRole) {
		http.Error(w, `{"error":"forbidden: requires case staff role"}`, http.StatusForbidden)
		return false
	}
	return true
}

// shareLinkInput is what staff choose when they share.
type shareLinkInput struct {
	Kind        string     `json:"kind"`
	DaysTTL     int        `json:"days_ttl"`
	ExpiresAt   string     `json:"expires_at"` // a date (2026-12-31) or an RFC 3339 time; wins over days_ttl
	MaxUses     int        `json:"max_uses"`
	ObjectKey   string     `json:"object_key"`
	DocID       string     `json:"doc_id"` // one document of the case, by its id (the portal's document list)
	Access      string     `json:"access"`
	CanView     *bool      `json:"can_view"`
	CanDownload *bool      `json:"can_download"`
	Watermark   *bool      `json:"watermark"` // left out: on for a download (audit 2026-12-23: API links went out unstamped)
	Label       string     `json:"label"`
	Orgs        []shareOrg `json:"orgs"`
	Password    string     `json:"password"`     // optional; told to the recipient separately from the link
	AskApproval bool       `json:"ask_approval"` // recipients approve or ask for changes through the link
}

// parseShareExpiry turns a date or time into an expiry: a bare date means the end of that day (UTC).
func parseShareExpiry(v string, now time.Time) (time.Time, error) {
	v = strings.TrimSpace(v)
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return checkShareExpiry(t, now)
	}
	if d, err := time.Parse("2006-01-02", v); err == nil {
		return checkShareExpiry(d.Add(24*time.Hour-time.Second), now)
	}
	return time.Time{}, errors.New("expires_at must be a date like 2026-12-31")
}

func checkShareExpiry(t, now time.Time) (time.Time, error) {
	if !t.After(now) {
		return time.Time{}, errors.New("the expiry must be in the future")
	}
	if t.After(now.AddDate(1, 0, 0)) {
		return time.Time{}, errors.New("a link can stay open for at most one year")
	}
	return t, nil
}

// normalizeShareInput validates the sharing choices and fills the defaults; orgs on the case are given.
func normalizeShareInput(in *shareLinkInput, caseOrgs []shareOrg, now time.Time) (time.Time, error) {
	if in.Kind != "upload" && in.Kind != "download" {
		return time.Time{}, errors.New("kind must be upload or download")
	}
	if in.Watermark == nil {
		wm := in.Kind == "download"
		in.Watermark = &wm
	}
	if in.Access == "" {
		in.Access = shareAccessPublic
	}
	if in.Kind == "upload" && in.Access != shareAccessPublic {
		return time.Time{}, errors.New("upload links are always open to whoever holds them; access controls apply to shared documents")
	}
	switch in.Access {
	case shareAccessPublic, shareAccessIdentified, shareAccessRestricted:
	default:
		return time.Time{}, errors.New("access must be public, identified or restricted")
	}
	expires := now.Add(time.Duration(maxInt(in.DaysTTL, 0)) * 24 * time.Hour)
	if in.DaysTTL <= 0 {
		expires = now.Add(7 * 24 * time.Hour)
	}
	if in.ExpiresAt != "" {
		t, err := parseShareExpiry(in.ExpiresAt, now)
		if err != nil {
			return time.Time{}, err
		}
		expires = t
	}
	in.Label = strings.TrimSpace(in.Label)
	if len(in.Label) > 120 {
		in.Label = in.Label[:120]
	}
	if in.Access == shareAccessRestricted {
		onCase := map[string]shareOrg{}
		for _, o := range caseOrgs {
			onCase[o.Kind+":"+o.ID] = o
		}
		seen := map[string]bool{}
		var orgs []shareOrg
		for _, o := range in.Orgs {
			c, ok := onCase[o.Kind+":"+o.ID]
			if !ok {
				return time.Time{}, fmt.Errorf("%s %s is not associated with this case", o.Kind, o.ID)
			}
			if seen[o.Kind+o.ID] || (!o.CanView && !o.CanDownload) {
				continue
			}
			seen[o.Kind+o.ID] = true
			orgs = append(orgs, shareOrg{Kind: o.Kind, ID: o.ID, Name: c.Name, CanView: o.CanView, CanDownload: o.CanDownload})
		}
		in.Orgs = orgs // none = office staff only
	} else {
		in.Orgs = nil
	}
	view, dl := true, true
	if in.CanView != nil {
		view = *in.CanView
	}
	if in.CanDownload != nil {
		dl = *in.CanDownload
	}
	if in.Kind == "download" && in.Access != shareAccessRestricted && !view && !dl {
		return time.Time{}, errors.New("allow viewing, downloading or both")
	}
	in.CanView, in.CanDownload = &view, &dl
	if in.Password != "" {
		if in.Access == shareAccessRestricted || in.Kind != "download" {
			return time.Time{}, errors.New("a password is for links opened without signing in")
		}
		if len(in.Password) < sharePasswordMin || len(in.Password) > 128 {
			return time.Time{}, fmt.Errorf("a link password needs at least %d characters", sharePasswordMin)
		}
	}
	if in.AskApproval && (in.Kind != "download" || in.Access == shareAccessPublic) {
		return time.Time{}, errors.New("approvals need to know who answers: use a name-and-email link or a sign-in link")
	}
	if in.MaxUses <= 0 && in.Kind == "download" && in.Access != shareAccessPublic {
		in.MaxUses = 100 // several people at an organization may each download
	}
	in.MaxUses = shareLinkUses(in.Kind, in.MaxUses)
	return expires, nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// createShareLink mints a link with the chosen access, rights, expiry and watermark.
func (s *server) createShareLink(w http.ResponseWriter, r *http.Request) {
	if !shareStaff(w, r) {
		return
	}
	p := r.Context().Value(ctxPrincipal{}).(principal)
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	var in shareLinkInput
	_ = json.NewDecoder(r.Body).Decode(&in)
	expires, err := normalizeShareInput(&in, s.caseShareOrgs(r.Context(), tenant, caseID), time.Now())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if in.DocID != "" {
		var sealed, internal bool
		if err := s.db.QueryRow(r.Context(), fmt.Sprintf(`
			SELECT d.object_key, d.sealed, `+internalDocSQL+` FROM tenant_%s.documents d WHERE d.id::text=$1 AND d.case_id::text=$2`,
			sanitizeTenant(tenant)), in.DocID, caseID).Scan(&in.ObjectKey, &sealed, &internal); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "no such document on this case"})
			return
		}
		if sealed || internal {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "sealed and internal documents are never shared outside the review team"})
			return
		}
	}
	pwHash := ""
	if in.Password != "" {
		if pwHash, err = hashSharePassword(in.Password); err != nil {
			http.Error(w, `{"error":"password"}`, http.StatusInternalServerError)
			return
		}
	}
	buf := make([]byte, 24)
	_, _ = rand.Read(buf)
	token := hex.EncodeToString(buf)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	defer tx.Rollback(r.Context())
	var id string
	if err := tx.QueryRow(r.Context(), `
		INSERT INTO public.share_links (token, tenant, case_id, kind, object_key, expires_at, max_uses, max_files, created_by,
		                                access, can_view, can_download, watermark, label, password_hash, ask_approval)
		VALUES ($1,$2,$3,$4, nullif($5,''), $6, $7, $7, $8, $9, $10, $11, $12, nullif($13,''), nullif($14,''), $15)
		RETURNING id::text`,
		token, tenant, caseID, in.Kind, in.ObjectKey, expires, in.MaxUses, p.Subject,
		in.Access, *in.CanView, *in.CanDownload, *in.Watermark, in.Label, pwHash, in.AskApproval).Scan(&id); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	for _, o := range in.Orgs {
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO public.share_link_orgs (token, org_kind, org_id, org_name, can_view, can_download)
			VALUES ($1,$2,$3::uuid,$4,$5,$6)`, token, o.Kind, o.ID, o.Name, o.CanView, o.CanDownload); err != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	s.logActivity(r.Context(), tenant, caseID, "SHARE_LINK",
		fmt.Sprintf("Secure %s link created by %s: %s, expires %s", in.Kind, displayName(p), shareAccessWords(in.Access, in.Orgs, *in.CanView, *in.CanDownload, *in.Watermark), expires.Format("Jan 2, 2006")))
	// The token is a bearer credential -- never written to the audit payload.
	s.logAudit(r.Context(), tenant, caseID, "SHARE_LINK_CREATED", map[string]any{
		"by": p.Subject, "link_id": id, "kind": in.Kind, "expires_at": expires.Format(time.RFC3339), "max_uses": in.MaxUses,
		"object_key": in.ObjectKey, "access": in.Access, "can_view": *in.CanView, "can_download": *in.CanDownload,
		"watermark": *in.Watermark, "orgs": in.Orgs, "password": in.Password != "", "ask_approval": in.AskApproval,
	})
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "token": token, "path": "/api/share/" + token, "kind": in.Kind,
		"url": strings.TrimRight(s.cfg.PortalBaseURL, "/") + "/s/" + token, "access": in.Access, "expires_at": expires.Format(time.RFC3339)})
}

// shareAccessWords describes a link's settings in a sentence for the case timeline.
func shareAccessWords(access string, orgs []shareOrg, view, dl, wm bool) string {
	var b strings.Builder
	switch access {
	case shareAccessIdentified:
		b.WriteString("anyone who gives their name and e-mail")
	case shareAccessRestricted:
		names := []string{}
		for _, o := range orgs {
			rights := "view"
			if o.CanDownload && o.CanView {
				rights = "view + download"
			} else if o.CanDownload {
				rights = "download"
			}
			names = append(names, o.Name+" ("+rights+")")
		}
		if len(names) == 0 {
			b.WriteString("signed-in office staff only")
		} else {
			b.WriteString("signed-in users of " + strings.Join(names, ", ") + " and office staff")
		}
	default:
		b.WriteString("anyone with the link")
	}
	if access != shareAccessRestricted {
		switch {
		case view && dl:
			b.WriteString(", view and download")
		case dl:
			b.WriteString(", download only")
		default:
			b.WriteString(", view only")
		}
	}
	if wm {
		b.WriteString(", watermarked")
	}
	return b.String()
}

// listShareLinks: the case's links, newest first, with their settings and use.
func (s *server) listShareLinks(w http.ResponseWriter, r *http.Request) {
	if !shareStaff(w, r) {
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	// The document's own file name for a one-document link; the storage key ends in an id.
	rows, err := s.db.Query(r.Context(), fmt.Sprintf(`
		SELECT l.id::text, l.token, l.kind, l.access, l.can_view, l.can_download, l.watermark, coalesce(l.label,''),
		       coalesce(l.object_key,''), l.created_at, coalesce(l.created_by,''), l.expires_at, l.revoked_at, coalesce(l.revoked_by,''),
		       l.uses, l.max_uses, l.views,
		       coalesce((SELECT json_agg(json_build_object('kind',o.org_kind,'id',o.org_id,'name',o.org_name,
		                 'can_view',o.can_view,'can_download',o.can_download)) FROM public.share_link_orgs o WHERE o.token=l.token), '[]'),
		       (SELECT max(v.created_at) FROM public.share_link_visits v WHERE v.token=l.token),
		       coalesce((SELECT d.filename FROM tenant_%[1]s.documents d WHERE d.object_key=l.object_key LIMIT 1),
		                (SELECT d.filename FROM public.document_versions v JOIN tenant_%[1]s.documents d ON d.id=v.doc_id
		                 WHERE v.object_key=l.object_key AND v.tenant=l.tenant LIMIT 1),''),
		       l.password_hash IS NOT NULL, l.ask_approval,
		       coalesce((SELECT json_agg(json_build_object('decision',x.decision,'comment',x.comment,'by',coalesce(x.name||' ('||x.email||')', x.user_sub),
		                 'org',x.org,'doc',x.doc_name,'at',x.created_at) ORDER BY x.created_at DESC)
		                 FROM public.share_link_decisions x WHERE x.token=l.token), '[]'),
		       (SELECT count(*) FROM public.share_link_visits v WHERE v.token=l.token AND v.action='capture')
		FROM public.share_links l WHERE l.tenant=$1 AND l.case_id=$2
		ORDER BY l.created_at DESC LIMIT 200`, sanitizeTenant(tenant)), tenant, caseID)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	base := strings.TrimRight(s.cfg.PortalBaseURL, "/")
	now := time.Now()
	out := []map[string]any{}
	for rows.Next() {
		var id, token, kind, access, label, key, by, revokedBy string
		var view, dl, wm bool
		var created, expires time.Time
		var revoked, lastVisit *time.Time
		var uses, maxUses, views int
		var orgs []byte
		var filename string
		var hasPw, askApproval bool
		var decisions []byte
		var captures int
		if rows.Scan(&id, &token, &kind, &access, &view, &dl, &wm, &label, &key, &created, &by, &expires, &revoked, &revokedBy,
			&uses, &maxUses, &views, &orgs, &lastVisit, &filename, &hasPw, &askApproval, &decisions, &captures) != nil {
			continue
		}
		what := shareWhat(key)
		if filename != "" {
			what = filename
		}
		status := "active"
		switch {
		case revoked != nil:
			status = "revoked"
		case !expires.After(now):
			status = "expired"
		case uses >= maxUses:
			status = "used up"
		}
		item := map[string]any{"id": id, "kind": kind, "access": access, "can_view": view, "can_download": dl, "watermark": wm,
			"label": label, "what": what, "created_at": created, "created_by": by, "expires_at": expires,
			"revoked_at": revoked, "revoked_by": revokedBy, "uses": uses, "max_uses": maxUses, "views": views,
			"orgs": json.RawMessage(orgs), "last_visit": lastVisit, "status": status,
			"password": hasPw, "ask_approval": askApproval, "decisions": json.RawMessage(decisions), "capture_attempts": captures}
		if status == "active" {
			item["url"] = base + "/s/" + token
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"links": out})
}

func shareWhat(objectKey string) string {
	switch {
	case objectKey == "":
		return "latest document"
	case objectKey == caseZipKey:
		return "all case documents"
	case strings.HasPrefix(objectKey, caseSetPrefix):
		return "document set " + strings.TrimPrefix(objectKey, caseSetPrefix)
	}
	return strings.TrimSuffix(objectKey[strings.LastIndex(objectKey, "/")+1:], ".enc")
}

// revokeShareLink turns a link off at once. It cannot be turned back on: share again instead.
func (s *server) revokeShareLink(w http.ResponseWriter, r *http.Request) {
	if !shareStaff(w, r) {
		return
	}
	p := r.Context().Value(ctxPrincipal{}).(principal)
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID, id := chi.URLParam(r, "caseId"), chi.URLParam(r, "linkId")
	tag, err := s.db.Exec(r.Context(), `
		UPDATE public.share_links SET revoked_at = now(), revoked_by = $4
		WHERE tenant=$1 AND case_id=$2 AND id::text=$3 AND revoked_at IS NULL`, tenant, caseID, id, displayName(p))
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	if tag.RowsAffected() == 0 {
		http.Error(w, `{"error":"no such active link on this case"}`, http.StatusNotFound)
		return
	}
	s.logActivity(r.Context(), tenant, caseID, "SHARE_LINK", fmt.Sprintf("Secure link turned off by %s", displayName(p)))
	s.logAudit(r.Context(), tenant, caseID, "SHARE_LINK_REVOKED", map[string]any{"by": p.Subject, "link_id": id})
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true})
}

// updateShareLink changes a link's expiry (earlier or later).
func (s *server) updateShareLink(w http.ResponseWriter, r *http.Request) {
	if !shareStaff(w, r) {
		return
	}
	p := r.Context().Value(ctxPrincipal{}).(principal)
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID, id := chi.URLParam(r, "caseId"), chi.URLParam(r, "linkId")
	var in struct {
		ExpiresAt string `json:"expires_at"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	t, err := parseShareExpiry(in.ExpiresAt, time.Now())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	tag, err := s.db.Exec(r.Context(), `
		UPDATE public.share_links SET expires_at = $4
		WHERE tenant=$1 AND case_id=$2 AND id::text=$3 AND revoked_at IS NULL`, tenant, caseID, id, t)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	if tag.RowsAffected() == 0 {
		http.Error(w, `{"error":"no such link on this case, or it was turned off"}`, http.StatusNotFound)
		return
	}
	s.logActivity(r.Context(), tenant, caseID, "SHARE_LINK",
		fmt.Sprintf("Secure link expiry changed to %s by %s", t.Format("Jan 2, 2006"), displayName(p)))
	s.logAudit(r.Context(), tenant, caseID, "SHARE_LINK_EXPIRY", map[string]any{"by": p.Subject, "link_id": id, "expires_at": t.Format(time.RFC3339)})
	writeJSON(w, http.StatusOK, map[string]any{"expires_at": t})
}

// listShareVisits: who identified, viewed and downloaded through a link.
func (s *server) listShareVisits(w http.ResponseWriter, r *http.Request) {
	if !shareStaff(w, r) {
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID, id := chi.URLParam(r, "caseId"), chi.URLParam(r, "linkId")
	rows, err := s.db.Query(r.Context(), `
		SELECT v.action, coalesce(v.name,''), coalesce(v.email,''), coalesce(v.org,''), coalesce(v.ip,''), v.created_at
		FROM public.share_link_visits v JOIN public.share_links l ON l.token = v.token
		WHERE l.tenant=$1 AND l.case_id=$2 AND l.id::text=$3 ORDER BY v.created_at DESC LIMIT 500`, tenant, caseID, id)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var action, name, email, org, ip string
		var at time.Time
		if rows.Scan(&action, &name, &email, &org, &ip, &at) == nil {
			out = append(out, map[string]any{"action": action, "name": name, "email": email, "org": org, "ip": ip, "at": at})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"visits": out})
}

// ---- who may use a link ------------------------------------------------------------------------

func shareCookieName(token string) string { return "idre_share_" + token[:16] }

// identifiedViewer reads the name/e-mail cookie an identified link sets: "<visit id>.<secret>".
func (s *server) identifiedViewer(r *http.Request, g *shareGrant) (shareViewer, bool) {
	_, name, email, verified, ok := s.identifiedVisit(r, g)
	if !ok || !verified {
		return shareViewer{}, false
	}
	return shareViewer{Label: fmt.Sprintf("%s (%s)", name, email), Name: name, Email: email,
		CanView: g.CanView, CanDownload: g.CanDownload}, true
}

// publicViewer decides a no-session request: public links by their own rights, identified links by
// the cookie, restricted links never (the recipient signs in through the portal instead).
func (s *server) publicViewer(r *http.Request, g *shareGrant) (shareViewer, string) {
	if g.Access != shareAccessRestricted && !sharePasswordOK(r, g) {
		return shareViewer{}, "password"
	}
	switch g.Access {
	case shareAccessIdentified:
		v, ok := s.identifiedViewer(r, g)
		if !ok {
			return shareViewer{}, "identify"
		}
		return v, ""
	case shareAccessRestricted:
		return shareViewer{}, "sign-in"
	}
	label := g.Label
	if label == "" {
		label = "the holder of a secure link"
	}
	return shareViewer{Label: label, CanView: g.CanView, CanDownload: g.CanDownload}, ""
}

// restrictedViewer decides a signed-in request: office staff who may see the case, or a user of an
// organization the link names (a TPA login limited to one client only for that client's cases).
func (s *server) restrictedViewer(r *http.Request, p principal, tenant string, g *shareGrant) (shareViewer, bool) {
	who := displayName(p)
	if !isExternalOnly(p) {
		if !s.caseVisible(r.Context(), p, tenant, g.CaseID) {
			return shareViewer{}, false
		}
		return shareViewer{Label: who + " (office staff)", Sub: p.Subject, Org: "staff", CanView: true, CanDownload: true}, true
	}
	if g.Access != shareAccessRestricted {
		// A public or identified link opened by a signed-in outside user: the link's own rights.
		return shareViewer{Label: who, Sub: p.Subject, CanView: g.CanView, CanDownload: g.CanDownload}, true
	}
	var kind, orgID, orgName, clientScope string
	switch {
	case hasRole(p, "TPA"):
		// clientScope: the login's scope key (tpa_client_scope.go) -- one client, a provider group, or a list of clients.
		var oneClient, group, several string
		if s.db.QueryRow(r.Context(), `
			SELECT 'tpa', t.id::text, t.name, coalesce(u.client_id::text,''), coalesce(u.group_id::text,''), coalesce(array_to_string(u.client_ids, ','),'')
			FROM public.tpa_users u JOIN public.tpas t ON t.id=u.tpa_id
			WHERE u.tenant=$1 AND u.user_sub=$2`, tenant, p.Subject).Scan(&kind, &orgID, &orgName, &oneClient, &group, &several) != nil {
			return shareViewer{}, false
		}
		clientScope = scopeKey(oneClient, group, splitIDs(several))
	case hasRole(p, "HEALTH_PLAN"):
		if s.db.QueryRow(r.Context(), `
			SELECT 'plan', h.id::text, h.name FROM public.health_plan_users u JOIN public.health_plans h ON h.id=u.plan_id
			WHERE u.tenant=$1 AND u.user_sub=$2`, tenant, p.Subject).Scan(&kind, &orgID, &orgName) != nil {
			return shareViewer{}, false
		}
	default:
		return shareViewer{}, false
	}
	var view, dl bool
	if s.db.QueryRow(r.Context(), `
		SELECT can_view, can_download FROM public.share_link_orgs WHERE token=$1 AND org_kind=$2 AND org_id::text=$3`,
		g.Token, kind, orgID).Scan(&view, &dl) != nil {
		return shareViewer{}, false
	}
	if clientScope != "" {
		var ok bool
		_ = s.db.QueryRow(r.Context(), `
			SELECT EXISTS(SELECT 1 FROM public.case_origin WHERE tenant=$1 AND case_id::text=$2 AND client_id IS NOT NULL AND `+tpaScopeSQL("client_id", "$3")+`)
			    OR EXISTS(SELECT 1 FROM public.case_respondents WHERE tenant=$1 AND case_id::text=$2 AND client_id IS NOT NULL AND `+tpaScopeSQL("client_id", "$3")+`)`,
			tenant, g.CaseID, clientScope).Scan(&ok)
		if !ok {
			return shareViewer{}, false
		}
	}
	return shareViewer{Label: who + " · " + orgName, Sub: p.Subject, Org: kind + ":" + orgID, CanView: view, CanDownload: dl}, true
}

func (s *server) recordShareVisit(r *http.Request, g *shareGrant, action string, v shareViewer) {
	s.recordShareVisitDetail(r, g, action, v, "", "")
	switch action {
	case "view":
		s.shareAlert(r, g, "opened", v, "")
	case "download":
		s.shareAlert(r, g, "downloaded", v, "")
	}
}

// ---- the recipient side: identify, view, download -----------------------------------------------

// shareIdentify records a name and e-mail for an identified link and sets the cookie that opens it.
func (s *server) shareIdentify(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	if !s.shareThrottle(w, r, token) {
		return
	}
	g, err := s.peekShare(r, token)
	if err != nil || g.Kind != "download" || g.Access != shareAccessIdentified {
		http.Error(w, `{"error":"link expired or invalid"}`, http.StatusGone)
		return
	}
	if !sharePasswordOK(r, g) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "enter the link's password first", "need": "password"})
		return
	}
	// A new code at most five times an hour per link and address.
	if n, err := s.rds.incrExpire(s.cfg.RedisPrefix+":rl:sharecode:"+token[:16]+":"+clientIP(r), 3600); err == nil && n > 5 {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many codes asked for — wait an hour or contact the sender"})
		return
	}
	var in struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in)
	} else {
		_ = r.ParseForm()
		in.Name, in.Email = r.PostFormValue("name"), r.PostFormValue("email")
	}
	in.Name, in.Email = strings.TrimSpace(in.Name), strings.TrimSpace(in.Email)
	addr, perr := mail.ParseAddress(in.Email)
	if len(in.Name) < 2 || len(in.Name) > 120 || perr != nil || addr.Address != in.Email || len(in.Email) > 200 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "enter your full name and a valid e-mail address"})
		return
	}
	if !shareRecipientOK(g, in.Email) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "this link opens only for the people it was sent to: use the address the message came to, or ask the sender for your own link"})
		return
	}
	secretB := make([]byte, 24)
	_, _ = rand.Read(secretB)
	secret := hex.EncodeToString(secretB)
	sum := sha256.Sum256([]byte(secret))
	code := newShareCode()
	var id string
	if err := s.db.QueryRow(r.Context(), `
		INSERT INTO public.share_link_visits (token, tenant, case_id, action, name, email, ip, user_agent, secret_hash, code_hash, code_expires)
		VALUES ($1,$2,$3,'identify',$4,$5,$6,left($7,300),$8,$9,$10) RETURNING id::text`,
		g.Token, g.Tenant, g.CaseID, in.Name, in.Email, clientIP(r), r.UserAgent(), hex.EncodeToString(sum[:]),
		shareCodeHash(token, code), time.Now().Add(shareCodeTTL)).Scan(&id); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	if err := s.emailShareCode(g, in.Name, in.Email, code, s.shareCaseNumber(r.Context(), g)); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "the code could not be e-mailed — check the address and try again"})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: shareCookieName(token), Value: id + "." + secret, Path: "/api/share/" + token,
		Expires: g.ExpiresAt, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	s.logActivity(r.Context(), g.Tenant, g.CaseID, "SHARE_IDENTIFY",
		fmt.Sprintf("%s (%s) asked to open a secure link; a one-time code was e-mailed to them", in.Name, in.Email))
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	http.Redirect(w, r, "/api/share/"+token, http.StatusSeeOther)
}

// shareDocs: the documents a download link covers, and the zip name when it is more than one.
func (s *server) shareDocs(ctx context.Context, g *shareGrant) ([]bundleDoc, string, error) {
	tbl := sanitizeTenant(g.Tenant)
	var caseNumber string
	_ = s.db.QueryRow(ctx, fmt.Sprintf(`SELECT case_number FROM tenant_%s.cases WHERE id::text=$1`, tbl), g.CaseID).Scan(&caseNumber)
	key := g.ObjectKey
	switch {
	case key == caseZipKey:
		rows, err := s.db.Query(ctx, fmt.Sprintf(`
			SELECT d.id::text, d.object_key, coalesce(d.filename, d.id::text), d.parts, coalesce(d.size_bytes,0)
			FROM tenant_%s.documents d WHERE d.case_id=$1 AND d.scan_status='CLEAN' AND NOT d.sealed
			  AND coalesce(d.folder,'') NOT IN ('CORRESPONDENCE','DETERMINATION') AND NOT `+internalDocSQL+`
			ORDER BY d.folder, d.created_at DESC`, tbl), g.CaseID)
		if err != nil {
			return nil, "", err
		}
		defer rows.Close()
		var docs []bundleDoc
		for rows.Next() {
			var d bundleDoc
			if rows.Scan(&d.id, &d.key, &d.name, &d.parts, &d.size) == nil {
				docs = append(docs, d)
			}
		}
		return docs, fmt.Sprintf("Filing party dispute documentation %s.zip", caseNumber), nil
	case strings.HasPrefix(key, caseSetPrefix):
		set := strings.TrimPrefix(key, caseSetPrefix)
		return s.bundleDocs(ctx, g.Tenant, g.CaseID, set), s.bundleName(ctx, g.Tenant, g.CaseID, set), nil
	}
	q := fmt.Sprintf(`
		SELECT d.id::text, d.object_key, coalesce(d.filename, ''), d.parts, coalesce(d.size_bytes,0), d.sealed, `+internalDocSQL+`
		FROM tenant_%s.documents d WHERE `, tbl)
	var row = s.db.QueryRow(ctx, q+`(d.object_key=$1 OR d.id = (SELECT v.doc_id FROM public.document_versions v WHERE v.object_key=$1 LIMIT 1)) AND d.case_id::text=$2`, key, g.CaseID)
	if key == "" {
		row = s.db.QueryRow(ctx, q+`d.case_id=$1 AND NOT d.sealed AND NOT `+internalDocSQL+` ORDER BY d.created_at DESC LIMIT 1`, g.CaseID)
	}
	var d bundleDoc
	var sealed, internal bool
	if err := row.Scan(&d.id, &d.key, &d.name, &d.parts, &d.size, &sealed, &internal); err != nil {
		return nil, "", errors.New("no document attached to this link")
	}
	if sealed {
		return nil, "", errors.New("document is sealed")
	}
	if internal {
		return nil, "", errors.New("this document is not shared outside the review team")
	}
	if d.name == "" {
		d.name = strings.TrimSuffix(d.key[strings.LastIndex(d.key, "/")+1:], ".enc")
	}
	return []bundleDoc{d}, "", nil
}

// sharedDocBytes reads one document whole, stamped when the link says so.
func (s *server) sharedDocBytes(r *http.Request, g *shareGrant, d bundleDoc, v shareViewer, caseNumber string) ([]byte, error) {
	if d.size > shareInlineMax {
		return nil, errors.New("this document is too large to open here; ask your case coordinator for a download")
	}
	var buf bytes.Buffer
	if err := s.writeDocPlaintext(r, g.Tenant, d.key, d.parts, &buf); err != nil {
		return nil, err
	}
	if !g.Watermark {
		return buf.Bytes(), nil
	}
	return applyWatermark(r.Context(), d.name, buf.Bytes(), watermarkText(v.Label, caseNumber, time.Now().Format("Jan 2, 2006")))
}

// sharedDocPlain reads one document whole, never stamped (the view-only pictures carry their own marks).
func (s *server) sharedDocPlain(r *http.Request, g *shareGrant, d bundleDoc) ([]byte, error) {
	if d.size > shareInlineMax {
		return nil, errors.New("this document is too large to open here; ask your case coordinator for a download")
	}
	var buf bytes.Buffer
	if err := s.writeDocPlaintext(r, g.Tenant, d.key, d.parts, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// pickShareDoc finds ?doc=<id> among the link's documents (the only one when the link has one).
func pickShareDoc(docs []bundleDoc, want string) (bundleDoc, bool) {
	if want == "" && len(docs) == 1 {
		return docs[0], true
	}
	for _, d := range docs {
		if d.id == want {
			return d, true
		}
	}
	return bundleDoc{}, false
}

func (s *server) shareCaseNumber(ctx context.Context, g *shareGrant) string {
	var n string
	_ = s.db.QueryRow(ctx, fmt.Sprintf(`SELECT case_number FROM tenant_%s.cases WHERE id::text=$1`, sanitizeTenant(g.Tenant)), g.CaseID).Scan(&n)
	return n
}

// serveSharedView writes one document inline for the browser to show (never spends a use).
func (s *server) serveSharedView(w http.ResponseWriter, r *http.Request, g *shareGrant, v shareViewer) {
	if !v.CanView {
		http.Error(w, `{"error":"this link does not allow viewing"}`, http.StatusForbidden)
		return
	}
	docs, _, err := s.shareDocs(r.Context(), g)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	d, ok := pickShareDoc(docs, r.URL.Query().Get("doc"))
	if !ok {
		http.Error(w, `{"error":"no such document on this link"}`, http.StatusNotFound)
		return
	}
	raw, err := s.sharedDocBytes(r, g, d, v, s.shareCaseNumber(r.Context(), g))
	if errors.Is(err, errNoWatermark) {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "this file type cannot be watermarked, so it cannot be shown through this link — ask your case coordinator for a PDF"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	ct := http.DetectContentType(raw)
	if !strings.HasPrefix(ct, "application/pdf") && !strings.HasPrefix(ct, "image/") && !strings.HasPrefix(ct, "text/plain") {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "this file cannot be shown in the browser" + map[bool]string{true: " — download it instead", false: ""}[v.CanDownload]})
		return
	}
	// View only: show page pictures, never the file itself (a browser's PDF viewer offers Download and Print).
	if !v.CanDownload && strings.HasPrefix(ct, "application/pdf") {
		// Drawn from the unstamped file: the identity goes on every picture, tiled, with a trace code.
		plain, err := s.sharedDocPlain(r, g, d)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		caseNumber := s.shareCaseNumber(r.Context(), g)
		trace := newTraceCode()
		var identity []string
		if g.Watermark {
			identity = []string{v.Label, fmt.Sprintf("Case %s · %s UTC · IP %s", caseNumber, time.Now().UTC().Format("2 Jan 2006 15:04"), clientIP(r))}
		}
		pages, total, err := renderPDFPages(plain, func(im image.Image) image.Image { return stampViewerPage(im, identity, trace) })
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "the document could not be shown: " + err.Error()})
			return
		}
		s.recordShareVisitDetail(r, g, "view", v, d.name, trace)
		s.shareAlert(r, g, "opened", v, "")
		s.logActivity(r.Context(), g.Tenant, g.CaseID, "SHARE_VIEW", fmt.Sprintf("%q viewed (view only, ref %s) through a secure link by %s", d.name, trace, v.Label))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self' "+strings.TrimRight(s.cfg.PortalBaseURL, "/")+"; frame-ancestors 'self'")
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write([]byte(viewOnlyPage(d.name, caseNumber, pages, total, trace, strings.TrimRight(s.cfg.PortalBaseURL, "/")+"/api/share/event")))
		return
	}
	s.recordShareVisit(r, g, "view", v)
	s.logActivity(r.Context(), g.Tenant, g.CaseID, "SHARE_VIEW", fmt.Sprintf("%q viewed through a secure link by %s", d.name, v.Label))
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", d.name))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(raw)
}

// serveSharedDownload sends the link's document (or its documents as a zip), stamped when asked; spends a use.
func (s *server) serveSharedDownload(w http.ResponseWriter, r *http.Request, g *shareGrant, v shareViewer) {
	if !v.CanDownload {
		http.Error(w, `{"error":"this link allows viewing only, not downloading"}`, http.StatusForbidden)
		return
	}
	docs, zipName, err := s.shareDocs(r.Context(), g)
	if err != nil || len(docs) == 0 {
		msg := "the documents for this link are not filed yet — contact your case coordinator"
		if err != nil {
			msg = err.Error()
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": msg})
		return
	}
	// One document of a bundle, when ?doc= names it.
	if want := r.URL.Query().Get("doc"); want != "" {
		d, ok := pickShareDoc(docs, want)
		if !ok {
			http.Error(w, `{"error":"no such document on this link"}`, http.StatusNotFound)
			return
		}
		docs, zipName = []bundleDoc{d}, ""
	}
	if _, err := s.consumeShare(r, g.Token, "download"); err != nil {
		http.Error(w, `{"error":"link expired or invalid"}`, http.StatusGone)
		return
	}
	s.recordShareVisit(r, g, "download", v)
	if zipName == "" {
		d := docs[0]
		s.logCorrespondence(r, g.Tenant, g.CaseID, "OUT", "sharebox_download",
			fmt.Sprintf("Document downloaded via secure link: %s", d.name), "", nil, nil, "sharebox:"+g.Token[:8])
		s.logActivity(r.Context(), g.Tenant, g.CaseID, "SHARE_DOWNLOAD",
			fmt.Sprintf("Document %q downloaded via secure link by %s (use %d/%d)", d.name, v.Label, g.Uses+1, g.MaxUses))
		if !g.Watermark {
			var parts []partMeta
			_ = json.Unmarshal(d.parts, &parts)
			s.streamDocRange(w, r, g.Tenant, d.key, parts, d.size, d.name)
			return
		}
		raw, err := s.sharedDocBytes(r, g, d, v, s.shareCaseNumber(r.Context(), g))
		if errors.Is(err, errNoWatermark) {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "this file type cannot be watermarked, so it cannot be shared through this link — ask your case coordinator for a PDF"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", http.DetectContentType(raw))
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", d.name))
		w.Header().Set("Cache-Control", "private, no-store")
		_, _ = w.Write(raw)
		return
	}
	s.logCorrespondence(r, g.Tenant, g.CaseID, "OUT", "sharebox_download",
		fmt.Sprintf("%s (%d documents) downloaded via secure link", zipName, len(docs)), "", nil, nil, "sharebox:"+g.Token[:8])
	s.logActivity(r.Context(), g.Tenant, g.CaseID, "SHARE_DOWNLOAD",
		fmt.Sprintf("%s (%d documents) downloaded via secure link by %s (use %d/%d)", zipName, len(docs), v.Label, g.Uses+1, g.MaxUses))
	if !g.Watermark {
		s.writeDocsZip(w, r, g.Tenant, zipName, docs)
		return
	}
	s.writeWatermarkedZip(w, r, g, v, zipName, docs)
}

// writeWatermarkedZip: each document stamped; ones that cannot carry a watermark are left out and named in a note.
func (s *server) writeWatermarkedZip(w http.ResponseWriter, r *http.Request, g *shareGrant, v shareViewer, zipName string, docs []bundleDoc) {
	caseNumber := s.shareCaseNumber(r.Context(), g)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", zipName))
	zw := zip.NewWriter(w)
	used := map[string]int{}
	var left []string
	for _, d := range docs {
		raw, err := s.sharedDocBytes(r, g, d, v, caseNumber)
		if err != nil {
			left = append(left, d.name)
			continue
		}
		name := d.name
		if n := used[name]; n > 0 {
			name = fmt.Sprintf("%d-%s", n, d.name)
		}
		used[d.name]++
		if e, err := zw.Create(name); err == nil {
			_, _ = e.Write(raw)
		}
	}
	if len(left) > 0 {
		if e, err := zw.Create("NOT INCLUDED.txt"); err == nil {
			fmt.Fprintf(e, "These documents could not be watermarked, so they are not in this download.\r\n"+
				"Ask your case coordinator for them as PDF files:\r\n\r\n%s\r\n", strings.Join(left, "\r\n"))
		}
	}
	_ = zw.Close()
}

// ---- signed-in recipients: /v1/tenants/{tenant}/shared/{token} -----------------------------------

func (s *server) signedInShare(w http.ResponseWriter, r *http.Request) (*shareGrant, shareViewer, bool) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	tenant := r.Context().Value(ctxTenant{}).(string)
	token := chi.URLParam(r, "token")
	g, err := s.peekShare(r, token)
	if !shareTokenOnly.MatchString(token) || err != nil || g.Kind != "download" || g.Tenant != tenant {
		http.Error(w, `{"error":"this link has expired, been turned off, or never existed"}`, http.StatusGone)
		return nil, shareViewer{}, false
	}
	v, ok := s.restrictedViewer(r, p, tenant, g)
	if !ok {
		s.logAudit(r.Context(), tenant, g.CaseID, "ACCESS_DENIED", map[string]any{"by": p.Subject, "path": "shared link", "reason": "not shared with this account"})
		http.Error(w, `{"error":"this document was not shared with your account — ask the sender to share it with your organization"}`, http.StatusForbidden)
		return nil, shareViewer{}, false
	}
	return g, v, true
}

// sharedInfo: what a signed-in recipient sees before opening anything.
func (s *server) sharedInfo(w http.ResponseWriter, r *http.Request) {
	g, v, ok := s.signedInShare(w, r)
	if !ok {
		return
	}
	docs, _, err := s.shareDocs(r.Context(), g)
	list := []map[string]any{}
	for _, d := range docs {
		list = append(list, map[string]any{"id": d.id, "name": d.name, "size": d.size, "can_watermark": !g.Watermark || canWatermark(d.name, nil)})
	}
	out := map[string]any{"case_number": s.shareCaseNumber(r.Context(), g), "documents": list, "can_view": v.CanView,
		"can_download": v.CanDownload, "watermark": g.Watermark, "expires_at": g.ExpiresAt, "viewer": v.Label,
		"downloads_left": g.MaxUses - g.Uses, "ask_approval": g.AskApproval}
	if g.AskApproval {
		out["my_decision"], out["my_comment"] = s.lastShareDecision(r.Context(), g.Token, v)
	}
	if err != nil {
		out["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) sharedView(w http.ResponseWriter, r *http.Request) {
	if g, v, ok := s.signedInShare(w, r); ok {
		s.serveSharedView(w, r, g, v)
	}
}

func (s *server) sharedDownload(w http.ResponseWriter, r *http.Request) {
	if g, v, ok := s.signedInShare(w, r); ok {
		s.serveSharedDownload(w, r, g, v)
	}
}

// ---- the recipient's pages ------------------------------------------------------------------------

// downloadLanding is the page a download link opens: what it carries, and the steps its access mode asks for.
func (s *server) downloadLanding(r *http.Request, g *shareGrant, caseNumber string) string {
	tok := escHTML(g.Token)
	head := fmt.Sprintf(`<h1>Shared case documents</h1>
		<p class="muted">Case <b>%s</b> · link open until %s</p>`, escHTML(caseNumber), g.ExpiresAt.Format("Jan 2, 2006"))
	help := `<p class="fine">New to secure links? <a href="/api/share/help" target="_blank" rel="noopener">How to open a shared document</a> (one minute).</p>`
	q := r.URL.Query()
	if g.Access != shareAccessRestricted && !sharePasswordOK(r, g) {
		return head + sharePasswordForm(g.Token, q.Get("pw") == "wrong") + help
	}
	switch g.Access {
	case shareAccessRestricted:
		return head + fmt.Sprintf(`
			<p>These documents were shared only with named organizations. Sign in with your portal account to open them.</p>
			<p><a class="btn" href="/app.html#/shared/%s">Sign in to open</a></p>
			<p class="muted">No account, or a "not shared with your account" message? Ask the person who sent you this link.</p>`, tok) + help
	case shareAccessIdentified:
		if _, ok := s.identifiedViewer(r, g); !ok {
			if _, _, email, verified, ok := s.identifiedVisit(r, g); ok && !verified && q.Get("again") == "" {
				return head + shareCodeForm(g.Token, email, q.Get("code")) + help
			}
			return head + fmt.Sprintf(`
				<p>Before opening these documents, tell us who you are. We e-mail you a one-time code to confirm the address; your name and e-mail are recorded on the case.</p>
				<form method="post" action="/api/share/%s/identify">
				  <p><label>Full name<br><input name="name" required minlength="2" maxlength="120" autocomplete="name" style="width:100%%;padding:10px"></label></p>
				  <p><label>E-mail<br><input name="email" type="email" required maxlength="200" autocomplete="email" style="width:100%%;padding:10px"></label></p>
				  <button type="submit">Continue</button>
				</form>`, tok) + help
		}
	}
	docs, _, err := s.shareDocs(r.Context(), g)
	if err != nil || len(docs) == 0 {
		return head + `<p class="muted">The documents for this link are not available yet. Contact your case coordinator.</p>` + help
	}
	var b strings.Builder
	b.WriteString(head)
	b.WriteString(`<ul style="padding-left:18px">`)
	for _, d := range docs {
		b.WriteString(`<li style="margin:6px 0">` + escHTML(d.name))
		if g.CanView && viewableName(d.name) {
			fmt.Fprintf(&b, ` · <a href="/api/share/%s/view?doc=%s" target="_blank" rel="noopener">View</a>`, tok, escHTML(d.id))
		}
		if g.CanDownload && len(docs) > 1 {
			fmt.Fprintf(&b, ` · <a href="/api/share/%s/download?doc=%s">Download</a>`, tok, escHTML(d.id))
		}
		b.WriteString(`</li>`)
	}
	b.WriteString(`</ul>`)
	if g.CanDownload {
		label := "Download"
		if len(docs) > 1 {
			label = "Download all (zip)"
		}
		fmt.Fprintf(&b, `<p><a class="btn" href="/api/share/%s/download">%s</a></p>
			<p class="muted">%d download(s) left on this link.</p>`, tok, label, g.MaxUses-g.Uses)
	} else {
		b.WriteString(`<p class="muted">This link lets you view the documents in your browser; downloading is turned off.</p>`)
	}
	if g.Watermark {
		b.WriteString(`<p class="muted">Each copy is marked with who it was shared with, the case number and the date.</p>`)
	}
	if g.AskApproval && g.Access == shareAccessIdentified {
		if v, ok := s.identifiedViewer(r, g); ok {
			last, _ := s.lastShareDecision(r.Context(), g.Token, v)
			b.WriteString(shareDecisionForm(g.Token, last, q.Get("decision")))
		}
	}
	b.WriteString(`<p class="fine">Opening and downloading are recorded on the case.</p>`)
	if g.Access == shareAccessPublic {
		b.WriteString(shareChatSection(g.Token))
	}
	return b.String() + help
}

// viewableName: what a browser shows by itself (PDFs, pictures, text).
func viewableName(name string) bool {
	n := strings.ToLower(name)
	for _, ext := range []string{".pdf", ".png", ".jpg", ".jpeg", ".gif", ".webp", ".txt"} {
		if strings.HasSuffix(n, ext) {
			return true
		}
	}
	return false
}

// shareHelp is the short guide for people who receive a secure link.
func (s *server) shareHelp(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	fmt.Fprint(w, sharePage("How to open a shared document", `
<h1>How to open a shared document</h1>
<p class="muted">Documents for a dispute are sent as a secure link, not as an e-mail attachment. Here is how to open one.</p>
<ol>
  <li><b>Click the link in the e-mail.</b> It opens a page that says which case the documents belong to and until when the link works.</li>
  <li><b>If the page asks for your name and e-mail,</b> fill them in and press Continue. They are recorded on the case so the office knows who opened the documents.</li>
  <li><b>If the page shows "Sign in to open",</b> press it and sign in with your portal account. Only the organizations the documents were shared with can open them. If you see "not shared with your account", ask the sender to share it with your organization.</li>
  <li><b>Press View</b> to read a document in your browser, or <b>Download</b> to save it. A link may allow only one of the two.</li>
  <li><b>Watermarks:</b> a shared copy may carry a red line across each page with your name, the case number and the date. This is normal.</li>
</ol>
<h2 style="font-size:17px">If the link does not work</h2>
<ul>
  <li>"Link expired or invalid" means the link has run out, was used up, or was turned off by the sender. Ask your case coordinator for a new link.</li>
  <li>Links are personal to the people they were sent to. Please do not forward them.</li>
  <li>PDFs open in any modern browser. On a phone, Download saves the file to your Files or Downloads app.</li>
</ul>`, ""))
}
