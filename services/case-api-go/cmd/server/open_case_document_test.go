package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// oneObject is an object store holding a single object.
type oneObject struct {
	objectStoreAPI
	key  string
	data []byte
}

func (o oneObject) GetObject(_ context.Context, _, key string) (io.ReadCloser, error) {
	if key != o.key {
		return nil, errors.New("no such object")
	}
	return io.NopCloser(bytes.NewReader(o.data)), nil
}

func (o oneObject) GetObjectRange(_ context.Context, _, key string, start, end int64) (io.ReadCloser, error) {
	if key != o.key {
		return nil, errors.New("no such object")
	}
	return io.NopCloser(bytes.NewReader(o.data[start : end+1])), nil
}

// A stand-in vault: the sealed form is "<key>|<plaintext>", and it opens only under the same key, as the real one does.
func keyedVault(t *testing.T) (*server, func(key, pt string) string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in vaultDocReq
		_ = json.NewDecoder(r.Body).Decode(&in)
		ct, _ := b64dec(in.DataB64)
		pt, ok := strings.CutPrefix(string(ct), in.Key+"|")
		if !ok {
			http.Error(w, "refused", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"data_b64": b64enc([]byte(pt))})
	}))
	t.Cleanup(srv.Close)
	return &server{cfg: Config{VaultURL: srv.URL}}, func(key, pt string) string { return key + "|" + pt }
}

// 2026-12-19: every file received by a secure upload link answered "decrypt failed" on the case page.
func TestOpenCaseDocument(t *testing.T) {
	const key = "fl/cases/c1/share-1.enc"
	s, seal := keyedVault(t)
	open := func(object string, parts []partMeta) (*httptest.ResponseRecorder, string, bool) {
		s.docs = &docStore{api: oneObject{key: key, data: []byte(object)}}
		var raw []byte
		if parts != nil {
			raw, _ = json.Marshal(parts)
		}
		w := httptest.NewRecorder()
		pt, ok := s.openCaseDocument(w, httptest.NewRequest(http.MethodGet, "/", nil), "fl", key, raw)
		return w, string(pt), ok
	}
	piece := func(n int, pt string) (string, partMeta) {
		c := seal(key+"#part-"+string(rune('0'+n)), pt)
		return c, partMeta{N: n, PlainBytes: int64(len(pt)), SealedBytes: int64(len(c))}
	}
	a, pa := piece(1, "first piece, ")
	b, pb := piece(2, "second piece")

	for name, c := range map[string]struct {
		object string
		parts  []partMeta
		want   string
	}{
		"an ordinary document":          {seal(key, "whole file"), nil, "whole file"},
		"an ordinary one, empty list":   {seal(key, "whole file"), []partMeta{}, "whole file"},
		"a large link upload, 2 pieces": {a + b, []partMeta{pa, pb}, "first piece, second piece"},
		"a small link upload, 1 piece":  {a, []partMeta{pa}, "first piece, "},
	} {
		if w, got, ok := open(c.object, c.parts); !ok || got != c.want {
			t.Errorf("%s: ok=%v got %q (%d %s)", name, ok, got, w.Code, w.Body)
		}
	}
	// A damaged piece refuses the whole file; nothing partial is sent.
	if w, got, ok := open(a+strings.Repeat("x", len(b)), []partMeta{pa, pb}); ok || got != "" || w.Code != http.StatusBadGateway {
		t.Errorf("damaged: ok=%v got %q code %d", ok, got, w.Code)
	}
}
