package main

// Version history of case documents (scripts/share_protect_20261222.sql). Uploading with
// replaces=<doc id> makes the new file the document's next version: the documents row is updated
// in place, so every list, bundle and link shows the newest version, and the copy it replaced is
// kept in public.document_versions, where staff can list and download it.

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
)

// docVersionStaff: who may add a version or open an earlier one (outside accounts never).
var docVersionStaff = []string{"CASE_MANAGER", "PM", "ATTORNEY", "CODER", "NURSE_PHYSICIAN", "QA", "FINANCE", "TENANT_ADMIN", "FEDERAL_ADMIN", "PLATFORM_ADMIN"}

type docCurrent struct {
	ID, ObjectKey, Filename, ContentType, UploadedBy, Folder string
	Version                                                 int
	Size                                                    int64
	Parts                                                   []byte
	Sealed                                                  bool
	UploadedAt                                              time.Time
}

func (s *server) loadDocCurrent(ctx context.Context, tenant, caseID, docID string) (*docCurrent, error) {
	var d docCurrent
	err := s.db.QueryRow(ctx, fmt.Sprintf(`
		SELECT d.id::text, d.object_key, coalesce(d.filename,''), coalesce(d.content_type,''), coalesce(d.uploaded_by,''), coalesce(d.folder,''),
		       coalesce(d.version,1), coalesce(d.size_bytes,0), d.parts, d.sealed, d.created_at
		FROM tenant_%s.documents d WHERE d.id::text=$1 AND d.case_id::text=$2`, sanitizeTenant(tenant)), docID, caseID).
		Scan(&d.ID, &d.ObjectKey, &d.Filename, &d.ContentType, &d.UploadedBy, &d.Folder, &d.Version, &d.Size, &d.Parts, &d.Sealed, &d.UploadedAt)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// replaceDocVersion keeps the current copy as an earlier version and points the document at the new
// file. It returns the new version number.
func (s *server) replaceDocVersion(ctx context.Context, tenant string, prev *docCurrent, caseID, objectKey, filename, contentType, by string, size int) (int, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.document_versions (tenant, doc_id, case_id, version, object_key, parts, filename, size_bytes, content_type, uploaded_by, uploaded_at, replaced_by)
		VALUES ($1,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		tenant, prev.ID, caseID, prev.Version, prev.ObjectKey, prev.Parts, prev.Filename, prev.Size, prev.ContentType, prev.UploadedBy, prev.UploadedAt, by); err != nil {
		return 0, err
	}
	var version int
	if err := tx.QueryRow(ctx, fmt.Sprintf(`
		UPDATE tenant_%s.documents SET object_key=$2, filename=$3, content_type=$4, size_bytes=$5, uploaded_by=$6,
		       version=coalesce(version,1)+1, created_at=now(), parts=NULL, scan_status='CLEAN', analysis_status='QUEUED'
		WHERE id::text=$1 RETURNING version`, sanitizeTenant(tenant)),
		prev.ID, objectKey, filename, contentType, size, by).Scan(&version); err != nil {
		return 0, err
	}
	return version, tx.Commit(ctx)
}

// listDocVersions: GET /cases/{caseId}/documents/{docId}/versions -- the newest first.
func (s *server) listDocVersions(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, docVersionStaff...) {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID, docID := chi.URLParam(r, "caseId"), chi.URLParam(r, "docId")
	cur, err := s.loadDocCurrent(r.Context(), tenant, caseID, docID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such document on this case"})
		return
	}
	out := []map[string]any{{"version": cur.Version, "filename": cur.Filename, "size_bytes": cur.Size, "uploaded_by": cur.UploadedBy,
		"uploaded_at": cur.UploadedAt, "current": true}}
	rows, err := s.db.Query(r.Context(), `
		SELECT version, coalesce(filename,''), coalesce(size_bytes,0), coalesce(uploaded_by,''), uploaded_at, coalesce(replaced_by,''), replaced_at
		FROM public.document_versions WHERE tenant=$1 AND doc_id::text=$2 ORDER BY version DESC`, tenant, docID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var v int
			var fn, by, rb string
			var sz int64
			var at *time.Time
			var rat time.Time
			if rows.Scan(&v, &fn, &sz, &by, &at, &rb, &rat) == nil {
				out = append(out, map[string]any{"version": v, "filename": fn, "size_bytes": sz, "uploaded_by": by, "uploaded_at": at,
					"replaced_by": rb, "replaced_at": rat, "current": false})
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"doc_id": docID, "versions": out})
}

// downloadDocVersion: GET /cases/{caseId}/documents/{docId}/versions/{version}/download
func (s *server) downloadDocVersion(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(ctxPrincipal{}).(principal)
	if !hasAnyRole(p, docVersionStaff...) {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return
	}
	tenant := r.Context().Value(ctxTenant{}).(string)
	caseID, docID := chi.URLParam(r, "caseId"), chi.URLParam(r, "docId")
	n, err := strconv.Atoi(chi.URLParam(r, "version"))
	cur, cerr := s.loadDocCurrent(r.Context(), tenant, caseID, docID)
	if err != nil || cerr != nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	if cur.Sealed {
		http.Error(w, `{"error":"earlier versions of a sealed document are not opened here"}`, http.StatusLocked)
		return
	}
	key, parts, fname, ct := cur.ObjectKey, cur.Parts, cur.Filename, cur.ContentType
	if n != cur.Version {
		if s.db.QueryRow(r.Context(), `
			SELECT object_key, parts, coalesce(filename,''), coalesce(content_type,'') FROM public.document_versions
			WHERE tenant=$1 AND doc_id::text=$2 AND version=$3`, tenant, docID, n).Scan(&key, &parts, &fname, &ct) != nil {
			http.Error(w, `{"error":"no such version"}`, http.StatusNotFound)
			return
		}
	}
	pt, ok := s.openCaseDocument(w, r, tenant, key, parts)
	if !ok {
		return
	}
	s.logAudit(r.Context(), tenant, caseID, "DOCUMENT_VERSION_DOWNLOADED", map[string]any{"by": p.Subject, "doc_id": docID, "version": n})
	if fname == "" {
		fname = docID
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="v%d - %s"`, n, fname))
	_, _ = w.Write(pt)
}
