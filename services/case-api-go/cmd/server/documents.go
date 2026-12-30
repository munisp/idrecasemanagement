// Author: Patrick Munis at newwave
// documents.go — document lifecycle: encrypted upload, authorized download,
// retention/legal-hold, and analysis-status tracking.
//
// Flow (upload):  multipart -> vault /docs/seal (AES-256-GCM, tenant data key)
//
//	-> MinIO ciphertext object -> metadata row -> Kafka event
//	(doc-intel service consumes and analyzes).
//
// Flow (download): authorize -> sealed-document guard -> MinIO fetch
//
//	-> vault /docs/open -> plaintext stream.
package main

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// The documents bucket and the search-index prefix are per deployment, so two
// deployments sharing one MinIO and one OpenSearch (idre and idre-prod on the
// dev cluster) keep their files and search results apart.
var (
	docBucket      = envOr("DOC_BUCKET", "idre-docs")
	docIndexPrefix = envOr("DOC_INDEX_PREFIX", "idre-docs")
)

const (
	maxDocBytes    = 100 << 20 // 100 MB hard cap
	retentionYears = 6         // federal retention mandate
	// tenantStorageQuota bounds cumulative document bytes per tenant (25 GiB).
	// Deployments can raise it per program; it exists to cap abuse/accident
	// blast radius, not to constrain legitimate dockets.
	tenantStorageQuota = 25 << 30
)

type docStore struct{ api objectStoreAPI }

// newDocStore wires the platform's object storage: the OpenDAL storage
// gateway (STORAGE_GATEWAY_URL) is THE store in every real deployment;
// direct MinIO is the dev fallback when the gateway isn't configured.
func newDocStore(endpoint, user, pass string) (*docStore, error) {
	if gw := strings.TrimSpace(os.Getenv("STORAGE_GATEWAY_URL")); gw != "" {
		g, err := newGatewayStore(gw, os.Getenv("STORAGE_INTERNAL_TOKEN"))
		if err != nil {
			return nil, err
		}
		return &docStore{api: g}, nil
	}
	m, err := newMinioStore(endpoint, user, pass)
	if err != nil {
		return nil, err
	}
	return &docStore{api: m}, nil
}

type vaultDocReq struct {
	Tenant  string `json:"tenant"`
	Key     string `json:"key"`
	DataB64 string `json:"data_b64"`
}

// docFolders are the docket folders staff can file documents into.
var docFolders = map[string]bool{
	"GENERAL": true, "INTAKE": true, "EVIDENCE": true, "CORRESPONDENCE": true,
	"OFFERS": true, "DETERMINATION": true, "INVOICES": true, "PARTY_UPLOADS": true,
}

// tenantStaffRoles are the roles a tenant's own staff hold. A gate that
// names any of them is a tenant-level permission.
var tenantStaffRoles = map[string]bool{
	"CASE_MANAGER": true, "PM": true, "FINANCE": true, "ARBITRATOR": true,
	"ATTORNEY": true, "CODER": true, "NURSE_PHYSICIAN": true, "DOCTOR": true,
	"NURSE": true, "TENANT_ADMIN": true, "QA": true,
}

// hasAnyRole reports whether the principal holds any of the listed roles.
//
// TENANT_ADMIN is the tenant's own super-admin: it passes every gate that
// admits at least one tenant staff role, so it can do anything any staff
// member of its tenant can (tenancy() still confines it to its own tenant).
// It does NOT pass gates made up only of platform roles (FEDERAL_ADMIN,
// PLATFORM_ADMIN, the worker token) -- creating tenants or federal admins --
// nor identity checks on external roles such as hasAnyRole(p, "TPA").
func hasAnyRole(p principal, roles ...string) bool {
	for _, want := range roles {
		if hasRole(p, want) {
			return true
		}
	}
	if contains(p.Roles, "TENANT_ADMIN") {
		for _, want := range roles {
			if tenantStaffRoles[want] {
				return true
			}
		}
	}
	return false
}

// uploadDocument: POST /v1/tenants/{tenant}/cases/{caseId}/documents (multipart)
func (s *server) uploadDocument(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	p := r.Context().Value(ctxPrincipal{}).(principal)
	// RBAC: auditors and external viewers never write to the docket.
	// The PM and the Attorney may file the decision report they edit; a tenant admin has full access in-tenant.
	if !hasAnyRole(p, "PARTY", "CASE_MANAGER", "PM", "ATTORNEY", "ARBITRATOR", "FINANCE", "TENANT_ADMIN", "FEDERAL_ADMIN", "PLATFORM_ADMIN") {
		http.Error(w, `{"error":"role may not upload documents"}`, http.StatusForbidden)
		return
	}

	// Abuse throttle: authenticated uploads were previously unlimited — a
	// compromised or careless account could flood MinIO + the doc-intel queue
	// (every document triggers OCR + VLM work). Per-user ceiling, fail-open
	// only if Redis is down (authenticated surface; ShareBox stays fail-closed).
	if n, err := s.rds.incrExpire(s.cfg.RedisPrefix+":rl:up:"+tenant+":"+p.Subject, 3600); err == nil && n > 120 {
		http.Error(w, `{"error":"upload rate limit exceeded (120/hour) — try again later"}`, http.StatusTooManyRequests)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxDocBytes)
	if err := r.ParseMultipartForm(maxDocBytes); err != nil {
		http.Error(w, `{"error":"file too large or malformed"}`, http.StatusRequestEntityTooLarge)
		return
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		http.Error(w, `{"error":"file field required"}`, http.StatusBadRequest)
		return
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, `{"error":"read failed"}`, http.StatusBadRequest)
		return
	}
	sealedDoc := r.FormValue("sealed") == "true" // offer justifications: sealed until reveal

	// A new version of a document already on the case (doc_versions.go): staff only.
	var prev *docCurrent
	if replaces := strings.TrimSpace(r.FormValue("replaces")); replaces != "" {
		if !hasAnyRole(p, docVersionStaff...) {
			http.Error(w, `{"error":"only the review team may add a new version"}`, http.StatusForbidden)
			return
		}
		var err error
		if prev, err = s.loadDocCurrent(r.Context(), tenant, caseID, replaces); err != nil {
			http.Error(w, `{"error":"the document to replace is not on this case"}`, http.StatusNotFound)
			return
		}
		if prev.Sealed {
			http.Error(w, `{"error":"a sealed document cannot be replaced"}`, http.StatusConflict)
			return
		}
		sealedDoc = false
	}

	// security gate: content policy + ClamAV before anything is sealed/stored
	if err := docPolicy(hdr.Filename, raw); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusUnsupportedMediaType)
		return
	}
	sig, ok := s.scanOrRefuse(w, bytes.NewReader(raw), "file")
	if !ok {
		if sig != "" {
			s.logActivity(r.Context(), tenant, caseID, "MALWARE_BLOCKED",
				fmt.Sprintf("Upload %q rejected — ClamAV signature %s; nothing stored", hdr.Filename, sig))
		}
		return
	}

	// Storage quota: cumulative per-tenant cap stops a slow-bleed fill of
	// object storage that per-request limits alone would miss.
	var used int64
	if err := s.db.QueryRow(r.Context(), fmt.Sprintf(
		"SELECT COALESCE(SUM(size_bytes),0) FROM tenant_%s.documents", sanitizeTenant(tenant))).Scan(&used); err == nil {
		if used+int64(len(raw)) > tenantStorageQuota {
			http.Error(w, `{"error":"tenant document storage quota exceeded — contact your program administrator"}`, http.StatusRequestEntityTooLarge)
			return
		}
	}

	docID := newUUID()
	objectKey := fmt.Sprintf("%s/cases/%s/%s.enc", tenant, caseID, docID)
	if prev != nil {
		docID = prev.ID // the same document, its next version under a new storage key
	}

	// 1. Encrypt through the vault (plaintext never touches disk/object storage).
	ct, err := s.vaultSealDoc(r, tenant, objectKey, raw)
	if err != nil {
		http.Error(w, `{"error":"seal failed"}`, http.StatusBadGateway)
		return
	}

	// 2. Persist ciphertext to MinIO with retention metadata.
	err = s.docs.api.PutObject(r.Context(), docBucket, objectKey,
		bytes.NewReader(ct), int64(len(ct)), putOpts{
			ContentType:  "application/octet-stream",
			UserMetadata: map[string]string{"tenant": tenant, "case": caseID},
			// Legal hold: retention governs object-lock in prod (WORM bucket policy).
		})
	if err != nil {
		http.Error(w, `{"error":"store failed"}`, http.StatusBadGateway)
		return
	}

	// 3. Metadata row + outbox event in one tx.
	folder := r.FormValue("folder")
	if !docFolders[folder] {
		folder = "GENERAL"
	}
	var version int
	if prev != nil {
		folder = prev.Folder
		version, err = s.replaceDocVersion(r.Context(), tenant, prev, caseID, objectKey, hdr.Filename, hdr.Header.Get("Content-Type"), p.Subject, len(raw))
	} else {
		err = s.db.QueryRow(r.Context(), fmt.Sprintf(`
		INSERT INTO tenant_%s.documents
		  (id, case_id, object_key, size_bytes, content_type, sealed, uploaded_by, version, scan_status, filename, folder)
		VALUES ($1,$2,$3,$4,$5,$6,$7,1,'CLEAN',$8,$9) RETURNING version`, sanitizeTenant(tenant)),
			docID, caseID, objectKey, len(raw), hdr.Header.Get("Content-Type"), sealedDoc, p.Subject, hdr.Filename, folder).
			Scan(&version)
	}
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}

	// 4. Event for the doc-intel pipeline (Kafka via outbox relay).
	s.publish(r.Context(), tenant, "documents", map[string]any{
		"type": "doc.uploaded", "tenant": tenant, "case_id": caseID,
		"doc_id": docID, "object_key": objectKey, "content_type": hdr.Header.Get("Content-Type"),
		"sealed": sealedDoc, "at": time.Now().UTC(),
	})

	// 5. Program rules (doc.upload). The file is already stored, so
	// block_request enforces by QUARANTINE (analysis_status=BLOCKED, staff
	// notified) rather than a rejected HTTP status — the bytes exist either
	// way; what matters is whether they enter the review pipeline.
	quarantined := false
	if blocked, msg := s.fireEventRules(r, tenant, "doc.upload", map[string]any{
		"case_id": caseID, "doc_id": docID, "folder": folder, "sealed": sealedDoc,
		"size_bytes": len(raw), "content_type": hdr.Header.Get("Content-Type"),
		"filename": hdr.Filename, "uploaded_by": p.Subject, "tenant": tenant,
	}); blocked {
		quarantined = true
		_, _ = s.db.Exec(r.Context(), fmt.Sprintf(`
			UPDATE tenant_%s.documents SET analysis_status='BLOCKED'
			WHERE id=$1`, sanitizeTenant(tenant)), docID)
		s.logActivity(r.Context(), tenant, caseID, "RULE_BLOCKED",
			fmt.Sprintf("Upload of %q quarantined by program rule: %s", hdr.Filename, msg))
	}

	// 6. Unified timeline entry (visible in caseDetail + account 360 + voice).
	if prev != nil {
		s.logActivity(r.Context(), tenant, caseID, "DOCUMENT_VERSION",
			fmt.Sprintf("Version %d of %q uploaded by %s as %q (version %d kept in the history) — analysis queued",
				version, prev.Filename, displayName(p), hdr.Filename, version-1))
	} else {
		s.logActivity(r.Context(), tenant, caseID, "DOCUMENT_UPLOADED",
			fmt.Sprintf("%s uploaded %q (%d bytes, sealed=%v) by %s — analysis queued",
				hdr.Filename, hdr.Filename, len(raw), sealedDoc, p.Subject))
	}
	analysis := "QUEUED" // doc-intel consumes doc.uploaded
	if quarantined {
		analysis = "BLOCKED"
	}
	// Docs on the docket — checklist items whose predicate is "docs exist"
	// (and any status that follows from them) update themselves.
	s.autoChecklist(r, tenant, caseID)
	s.maybeAdvanceStatus(r, tenant, caseID)
	s.logAudit(r.Context(), tenant, caseID, "DOCUMENT_UPLOADED", map[string]any{
		"by": p.Subject, "doc_id": docID, "filename": hdr.Filename, "folder": folder,
		"sealed": sealedDoc, "bytes": len(raw), "quarantined": quarantined,
	})
	writeJSON(w, http.StatusCreated, map[string]any{
		"doc_id": docID, "version": version, "bytes": len(raw),
		"analysis": analysis,
	})
}

// downloadDocument: GET .../documents/{docId}/download — sealed guard enforced.
func (s *server) downloadDocument(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	docID := chi.URLParam(r, "docId")
	var key, ct, fname string
	var sealed bool
	var parts []byte // set when the file came in sealed pieces (secure upload link)
	// The document must belong to the case in the address: access is checked on that case, so a document of
	// another case is "not found" here (it used to be served to anyone who could see any case). An outside
	// organization never gets the office's internal papers.
	hide := s.outsideDocFilter(r, tenant)
	err := s.db.QueryRow(r.Context(), fmt.Sprintf(`
		SELECT d.object_key, d.content_type, d.sealed, coalesce(d.filename,''), d.parts FROM tenant_%s.documents d WHERE d.id=$1 AND d.case_id::text=$2`+hide,
		sanitizeTenant(tenant)), docID, chi.URLParam(r, "caseId")).Scan(&key, &ct, &sealed, &fname, &parts)
	if err != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	// Double-blind guard: sealed docs (offer justifications) only open after lawful reveal.
	if sealed {
		if !s.revealLawful(r, chi.URLParam(r, "caseId")) {
			http.Error(w, `{"error":"document sealed until lawful offer reveal"}`, http.StatusLocked)
			return
		}
		// RBAC floor (requirePerm below allows everyone when Permify is
		// undeployed): only staff who could plausibly need to see a
		// revealed sealed offer, not every member of the tenant.
		p := r.Context().Value(ctxPrincipal{}).(principal)
		if !hasAnyRole(p, "ARBITRATOR", "CASE_MANAGER", "FEDERAL_ADMIN", "PLATFORM_ADMIN") {
			http.Error(w, `{"error":"forbidden: requires ARBITRATOR, CASE_MANAGER, FEDERAL_ADMIN, or PLATFORM_ADMIN"}`, http.StatusForbidden)
			return
		}
		// ReBAC second gate: only the assigned arbitrator may open revealed offers.
		if !s.requirePerm(w, r, "dispute_case", chi.URLParam(r, "caseId"), "reveal") {
			return
		}
	}
	pt, ok := s.openCaseDocument(w, r, tenant, key, parts)
	if !ok {
		return
	}
	if fname == "" {
		fname = docID
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, fname))
	w.Write(pt)
}

// openCaseDocument decrypts one of a case's documents whole, or answers the request with what went wrong. A file that
// arrived by a secure upload link is sealed piece by piece, each under its own key (sharestream.go); opening it as one
// sealed file always failed ("decrypt failed"), which until 2026-12-19 was every file received by link.
func (s *server) openCaseDocument(w http.ResponseWriter, r *http.Request, tenant, key string, parts []byte) ([]byte, bool) {
	var pt bytes.Buffer
	if err := s.writeDocPlaintext(r, tenant, key, parts, &pt); err != nil {
		slog.Error("document not opened", "tenant", tenant, "object_key", key, "err", err)
		http.Error(w, `{"error":"the document could not be opened"}`, http.StatusBadGateway)
		return nil, false
	}
	return pt.Bytes(), true
}

// moveDocument: PATCH /cases/{caseId}/documents/{docId} — re-file a document
// into another docket folder. Staff roles only (CASE_MANAGER/FEDERAL_ADMIN/
// PLATFORM_ADMIN); parties and auditors cannot reorganize the docket.
func (s *server) moveDocument(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, "CASE_MANAGER", "FEDERAL_ADMIN", "PLATFORM_ADMIN") {
		http.Error(w, `{"error":"role may not re-file documents"}`, http.StatusForbidden)
		return
	}
	var in struct {
		Folder string `json:"folder"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || !docFolders[in.Folder] {
		http.Error(w, `{"error":"unknown folder"}`, http.StatusBadRequest)
		return
	}
	caseID, docID := chi.URLParam(r, "caseId"), chi.URLParam(r, "docId")
	if _, err := s.db.Exec(r.Context(), fmt.Sprintf(`
		UPDATE tenant_%s.documents SET folder=$3 WHERE id=$1 AND case_id=$2`,
		sanitizeTenant(tenant)), docID, caseID, in.Folder); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	s.logActivity(r.Context(), tenant, caseID, "DOCUMENT_MOVED",
		fmt.Sprintf("Document re-filed to %s by %s", in.Folder, p.Subject))
	s.logAudit(r.Context(), tenant, caseID, "DOCUMENT_MOVED", map[string]any{
		"by": p.Subject, "doc_id": docID, "folder": in.Folder,
	})
	writeJSON(w, http.StatusOK, map[string]string{"folder": in.Folder})
}

// outsideCaller: a TPA, health plan or party login with no staff role -- someone outside the office.
func outsideCaller(p principal) bool {
	staff := append(append([]string{}, caseStaffRoles...), "FINANCE", "ARBITRATOR", "STATE_AUDITOR", "TENANT_ADMIN")
	return hasAnyRole(p, "TPA", "HEALTH_PLAN", "PARTY") && !hasAnyRole(p, staff...)
}

// officeDocSQL matches the office's own documents (alias d): the letters it generates and what it files under
// Correspondence and Determination -- the decision report, the cover letter, invoices, AHCA's Final Order.
const officeDocSQL = `(d.uploaded_by LIKE 'lettergen:%%' OR coalesce(d.folder,'') IN ('CORRESPONDENCE','DETERMINATION'))`

var orgRefRe = regexp.MustCompile(`^(tpa|plan):[0-9a-fA-F-]{36}$`)

// outsideDocFilter: what an outside organization's login sees of a case's documents (alias d) -- never the
// office's internal papers, and an office document only once it was sent to that organization (a letter waiting
// in QA, a draft decision report, an invoice to the other side stay the office's). "" for staff.
func (s *server) outsideDocFilter(r *http.Request, tenant string) string {
	if !outsideCaller(r.Context().Value(ctxPrincipal{}).(principal)) {
		return ""
	}
	orgs := []string{}
	for _, kind := range []string{"tpa", "hp"} {
		if py, err := s.payerFor(r, tenant, kind); err == nil && orgRefRe.MatchString(py.org()) {
			orgs = append(orgs, "'"+py.org()+"'")
		}
	}
	sent := "false"
	if len(orgs) > 0 {
		sent = fmt.Sprintf(`d.id IN (SELECT pd.doc_id FROM public.party_documents pd WHERE pd.tenant='%s' AND pd.org IN (%s))`,
			sanitizeTenant(tenant), strings.Join(orgs, ","))
	}
	return " AND NOT " + internalDocSQL + " AND (NOT " + officeDocSQL + " OR " + sent + " OR " + sharedRecordSQL + ")"
}

// sharedRecordSQL matches the two records both sides of a dispute see (alias d): the filing packet as filed and the
// responding party's rebuttal form as submitted. The office keeps them as generated PDFs, so they would otherwise
// count as its own papers. (No "%" in it: it is spliced into fmt format strings.)
const sharedRecordSQL = `(starts_with(coalesce(d.uploaded_by,''), 'lettergen:') AND (starts_with(coalesce(d.filename,''), 'Filing packet as filed ')
	OR starts_with(coalesce(d.filename,''), 'Responding party rebuttal as submitted ')))`

// rebuttalRecordSQL: the responding party's rebuttal record alone (alias d).
const rebuttalRecordSQL = `(starts_with(coalesce(d.uploaded_by,''), 'lettergen:') AND starts_with(coalesce(d.filename,''), 'Responding party rebuttal as submitted '))`

// internalDocSQL matches documents only the office sees (alias d): the platform's own working papers, such as the
// Eligibility Checklist filed with each review (it carries the verdict, the evidence and the reviewer's notes).
// (No "%" in it: it is spliced into fmt format strings.)
const internalDocSQL = `(d.content_type = 'text/html' AND left(coalesce(d.filename,''), 22) = 'Eligibility Checklist ')`

// listDocuments + analysis status. An outside organization's login sees the case's documents less the office's
// internal ones.
func (s *server) listDocuments(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	limit, offset := pageParams(r, 200, 1000)
	t := sanitizeTenant(tenant)
	hide := s.outsideDocFilter(r, tenant)
	var total int
	if err := s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT count(*) FROM tenant_%s.documents d WHERE d.case_id=$1`+hide, t), caseID).Scan(&total); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	rows, err := s.db.Query(r.Context(), fmt.Sprintf(`
		SELECT d.id, d.content_type, d.size_bytes, d.sealed, d.created_at,
		       COALESCE(a.status,'QUEUED'), COALESCE(a.doc_type,''),
		       COALESCE(d.filename,''), COALESCE(d.folder,'GENERAL'),
		       COALESCE(d.scan_status,'PENDING'), COALESCE(d.uploaded_by,''), COALESCE(d.version,1)
		FROM tenant_%s.documents d
		LEFT JOIN public.doc_analysis a ON a.doc_id = d.id
		WHERE d.case_id=$1`+hide+` ORDER BY d.folder, d.created_at DESC, d.id DESC
		LIMIT %d OFFSET %d`, t, limit, offset),
		caseID)
	if err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, ct, status, dtype, fname, folder, scan, by string
		var size, version int
		var sealed bool
		var at time.Time
		if rows.Scan(&id, &ct, &size, &sealed, &at, &status, &dtype, &fname, &folder, &scan, &by, &version) == nil {
			out = append(out, map[string]any{
				"doc_id": id, "content_type": ct, "size_bytes": size, "sealed": sealed,
				"uploaded_at": at, "analysis_status": status, "doc_type": dtype,
				"filename": fname, "folder": folder, "scan_status": scan, "uploaded_by": by, "version": version,
			})
		}
	}
	rows.Close()
	// "from": which side sent each document (TPA, HEALTH_PLAN, PROVIDER, OFFICE, or "" when it can't be told).
	if len(out) > 0 {
		sides := s.caseSidesFor(r.Context(), tenant, caseID)
		for _, d := range out {
			d["from"] = docFromSide(d["uploaded_by"].(string), d["filename"].(string), sides)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// documentAnalysis: full structured result from the PaddleOCR+VLM pipeline.
func (s *server) documentAnalysis(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	var payload, docType, status string
	// The analysis row is keyed by doc_id alone (public.doc_analysis), so it
	// MUST be bound to the document's own case and tenant here -- otherwise a
	// caller authorized on one case could read any document's analysis by id,
	// across cases and across tenants. Bind through tenant_<t>.documents (the
	// authoritative owner of case_id, and never null for a case document),
	// exactly as downloadDocument does; a doc of another case is "not found".
	err := s.db.QueryRow(r.Context(), fmt.Sprintf(`
		SELECT a.status, a.doc_type, COALESCE(a.result::text,'{}')
		FROM public.doc_analysis a
		JOIN tenant_%s.documents d ON d.id = a.doc_id
		WHERE a.doc_id=$1 AND d.case_id::text=$2`, sanitizeTenant(tenant)),
		chi.URLParam(r, "docId"), chi.URLParam(r, "caseId")).Scan(&status, &docType, &payload)
	if err != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"status":%q,"doc_type":%q,"result":%s}`, status, docType, payload)
}

// retryDocumentAnalysis: POST .../documents/{docId}/analysis/retry — re-runs
// the doc-intel pipeline against an already-uploaded document by republishing
// the same doc.uploaded event doc-intel originally consumed. Nothing in
// MinIO/vault changes; doc-intel's own upsert (ON CONFLICT (doc_id) DO
// UPDATE) overwrites the stale/failed public.doc_analysis row in place.
// Exists because viewing analysis is read-only against that stored row —
// there was previously no way to get a fresh pipeline run without a brand
// new upload, which repeatedly looked like "the fix didn't work" when it
// was really just the old failure still sitting in the table.
func (s *server) retryDocumentAnalysis(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID := chi.URLParam(r, "caseId")
	docID := chi.URLParam(r, "docId")
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, "PARTY", "CASE_MANAGER", "ARBITRATOR", "FINANCE", "FEDERAL_ADMIN", "PLATFORM_ADMIN") {
		http.Error(w, `{"error":"role may not retry analysis"}`, http.StatusForbidden)
		return
	}
	var objectKey, contentType string
	var sealed bool
	err := s.db.QueryRow(r.Context(), fmt.Sprintf(`
		SELECT object_key, content_type, sealed FROM tenant_%s.documents
		WHERE id=$1 AND case_id=$2`, sanitizeTenant(tenant)), docID, caseID).
		Scan(&objectKey, &contentType, &sealed)
	if err != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	s.publish(r.Context(), tenant, "documents", map[string]any{
		"type": "doc.uploaded", "tenant": tenant, "case_id": caseID,
		"doc_id": docID, "object_key": objectKey, "content_type": contentType,
		"sealed": sealed, "at": time.Now().UTC(),
	})
	s.logAudit(r.Context(), tenant, caseID, "DOCUMENT_ANALYSIS_RETRIED", map[string]any{
		"by": p.Subject, "doc_id": docID,
	})
	writeJSON(w, http.StatusAccepted, map[string]any{"doc_id": docID, "analysis": "QUEUED"})
}

// submitDocFeedback: POST .../documents/{docId}/analysis/feedback — captures
// a human correction of an extracted field (from the review UI) into
// public.doc_feedback, the training signal for doc-intel's learning loop.
// Corrections are append-only facts; the miner (doc-intel) turns recurring
// corrections into extraction patterns promoted by champion/challenger
// evaluation, so a single bad correction can never change behavior on its own.
func (s *server) submitDocFeedback(w http.ResponseWriter, r *http.Request) {
	tenant := r.Context().Value(ctxTenant{}).(string)
	docID := chi.URLParam(r, "docId")
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, "CASE_MANAGER", "ARBITRATOR", "FINANCE", "FEDERAL_ADMIN", "PLATFORM_ADMIN") {
		http.Error(w, `{"error":"role may not submit analysis feedback"}`, http.StatusForbidden)
		return
	}
	var body struct {
		Field          string `json:"field"`
		ExtractedValue string `json:"extracted_value"`
		CorrectedValue string `json:"corrected_value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid json"}`, http.StatusBadRequest)
		return
	}
	body.Field = strings.TrimSpace(body.Field)
	if body.Field == "" || len(body.Field) > 60 || len(body.CorrectedValue) > 200 {
		http.Error(w, `{"error":"field (<=60 chars) and corrected_value (<=200 chars) required"}`, http.StatusBadRequest)
		return
	}
	// The feedback row references the analysis row (FK) and carries its
	// doc_type so the miner can group corrections per document type without
	// a join back. Analysis must exist — correcting a document that was
	// never analyzed is a client bug.
	var docType string
	err := s.db.QueryRow(r.Context(), `
		SELECT doc_type FROM public.doc_analysis WHERE doc_id=$1 AND tenant=$2`,
		docID, tenant).Scan(&docType)
	if err != nil {
		http.Error(w, `{"error":"no analysis for document"}`, http.StatusNotFound)
		return
	}
	if _, err := s.db.Exec(r.Context(), `
		INSERT INTO public.doc_feedback (tenant, doc_id, doc_type, field, extracted_value, corrected_value, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		tenant, docID, docType, body.Field, body.ExtractedValue, body.CorrectedValue, p.Subject); err != nil {
		http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		return
	}
	s.logAudit(r.Context(), tenant, chi.URLParam(r, "caseId"), "DOC_ANALYSIS_FEEDBACK", map[string]any{
		"by": p.Subject, "doc_id": docID, "field": body.Field,
	})
	writeJSON(w, http.StatusCreated, map[string]any{"doc_id": docID, "field": body.Field, "feedback": "RECORDED"})
}

// ---- vault helpers ---------------------------------------------------------

// vaultHTTP is a dedicated client: http.DefaultClient has NO timeout, so a
// hung vault would pin request goroutines forever. 15s bounds the worst
// case; the vault stays fail-closed (no breaker — it is internal, and
// degraded crypto must surface, not be masked).
var vaultHTTP = &http.Client{Timeout: 15 * time.Second}

// vaultPost calls the vault with the incoming request's context, so the call
// is cancelled with the request and its span joins the request's trace
// (http.Post used context.Background and started a detached trace).
// Every call is counted in idre_vault_call_total: transport failures and
// 5xx count as errors (vault unhealthy); 4xx counts ok (vault answered —
// the refusal is a data problem, not an outage).
func (s *server) vaultPost(r *http.Request, path string, body []byte) (*http.Response, error) {
	ctx := context.Background()
	if r != nil {
		ctx = r.Context()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.VaultURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := os.Getenv("VAULT_INTERNAL_TOKEN"); tok != "" {
		req.Header.Set("X-Internal-Auth", tok)
	}
	resp, err := vaultHTTP.Do(req)
	if err != nil {
		vaultRequests.WithLabelValues("error").Inc()
		return nil, err
	}
	if resp.StatusCode >= 500 {
		vaultRequests.WithLabelValues("error").Inc()
	} else {
		vaultRequests.WithLabelValues("ok").Inc()
	}
	return resp, nil
}

func (s *server) vaultSealDoc(r *http.Request, tenant, key string, pt []byte) ([]byte, error) {
	body, _ := json.Marshal(vaultDocReq{Tenant: tenant, Key: key, DataB64: b64enc(pt)})
	resp, err := s.vaultPost(r, "/docs/seal", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("vault refused to seal the document: HTTP %d", resp.StatusCode)
	}
	var out struct {
		SealedB64 string `json:"sealed_b64"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return b64dec(out.SealedB64)
}

func (s *server) vaultOpenDoc(r *http.Request, tenant, key string, ct []byte) ([]byte, error) {
	body, _ := json.Marshal(vaultDocReq{Tenant: tenant, Key: key, DataB64: b64enc(ct)})
	resp, err := s.vaultPost(r, "/docs/open", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("vault refused to open the document: HTTP %d", resp.StatusCode)
	}
	var out struct {
		DataB64 string `json:"data_b64"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return b64dec(out.DataB64)
}

// revealLawful mirrors the vault's reveal-check for document-level guards.
func (s *server) revealLawful(r *http.Request, caseID string) bool {
	var revealed bool
	tenant := r.Context().Value(ctxTenant{}).(string)
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(
		`SELECT status IN ('OFFERS_REVEALED','DETERMINED','CLOSED_PAID') FROM tenant_%s.cases WHERE id=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&revealed)
	return revealed
}

func newUUID() string { // uuid v4 without an extra dep
	var b [16]byte
	if _, err := crand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func b64enc(b []byte) string          { return base64.StdEncoding.EncodeToString(b) }
func b64dec(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }
