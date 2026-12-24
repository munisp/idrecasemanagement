package main

import (
	"strings"
	"testing"
	"time"
)

func TestShareInputRules(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	orgs := []shareOrg{{Kind: "tpa", ID: "11111111-1111-1111-1111-111111111111", Name: "Acme TPA"},
		{Kind: "plan", ID: "22222222-2222-2222-2222-222222222222", Name: "Blue Plan"}}
	f, tr := false, true

	// Old callers (kind + days only) keep today's behaviour: public, view + download, one use.
	in := shareLinkInput{Kind: "download", DaysTTL: 3}
	exp, err := normalizeShareInput(&in, orgs, now)
	if err != nil || in.Access != "public" || !*in.CanView || !*in.CanDownload || in.MaxUses != 1 || !exp.Equal(now.Add(72*time.Hour)) {
		t.Fatalf("default link changed: %+v %v %v", in, exp, err)
	}
	// Upload links cannot be restricted.
	if _, err := normalizeShareInput(&shareLinkInput{Kind: "upload", Access: "restricted"}, orgs, now); err == nil {
		t.Fatal("restricted upload link accepted")
	}
	// An organization that is not on the case is refused.
	in = shareLinkInput{Kind: "download", Access: "restricted", Orgs: []shareOrg{{Kind: "tpa", ID: "33333333-3333-3333-3333-333333333333", CanView: true}}}
	if _, err := normalizeShareInput(&in, orgs, now); err == nil {
		t.Fatal("org not on the case accepted")
	}
	// Restricted: names come from the case, orgs with no right are dropped, more than one use by default.
	in = shareLinkInput{Kind: "download", Access: "restricted", Orgs: []shareOrg{
		{Kind: "tpa", ID: orgs[0].ID, Name: "spoofed", CanView: true},
		{Kind: "plan", ID: orgs[1].ID}}}
	if _, err := normalizeShareInput(&in, orgs, now); err != nil || len(in.Orgs) != 1 || in.Orgs[0].Name != "Acme TPA" || in.Orgs[0].CanDownload || in.MaxUses != 100 {
		t.Fatalf("restricted orgs: %+v %v", in, err)
	}
	// Public/identified need at least one right.
	in = shareLinkInput{Kind: "download", Access: "identified", CanView: &f, CanDownload: &f}
	if _, err := normalizeShareInput(&in, orgs, now); err == nil {
		t.Fatal("link with no rights accepted")
	}
	in = shareLinkInput{Kind: "download", Access: "identified", CanView: &tr, CanDownload: &f}
	if _, err := normalizeShareInput(&in, orgs, now); err != nil || *in.CanDownload || in.MaxUses != 100 {
		t.Fatalf("view-only identified: %+v %v", in, err)
	}
	if _, err := normalizeShareInput(&shareLinkInput{Kind: "download", Access: "everyone"}, orgs, now); err == nil {
		t.Fatal("unknown access accepted")
	}
}

func TestShareExpiry(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	got, err := parseShareExpiry("2026-12-31", now)
	if err != nil || got.Format(time.RFC3339) != "2026-12-31T23:59:59Z" {
		t.Fatalf("date expiry: %v %v", got, err)
	}
	for _, bad := range []string{"2026-12-21", "2028-01-01", "next week", ""} {
		if _, err := parseShareExpiry(bad, now); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	in := shareLinkInput{Kind: "download", DaysTTL: 30, ExpiresAt: "2027-01-05"}
	exp, err := normalizeShareInput(&in, nil, now)
	if err != nil || exp.Format("2006-01-02") != "2027-01-05" {
		t.Fatalf("expires_at should win over days_ttl: %v %v", exp, err)
	}
}

func TestShareWords(t *testing.T) {
	w := shareAccessWords("restricted", []shareOrg{{Name: "Acme TPA", CanView: true}, {Name: "Blue Plan", CanView: true, CanDownload: true}}, true, true, true)
	for _, want := range []string{"Acme TPA (view)", "Blue Plan (view + download)", "watermarked"} {
		if !strings.Contains(w, want) {
			t.Fatalf("%q missing from %q", want, w)
		}
	}
	if w := shareAccessWords("identified", nil, true, false, false); !strings.Contains(w, "name and e-mail") || !strings.Contains(w, "view only") {
		t.Fatalf("identified words: %q", w)
	}
}

func TestSharedPathIsOutsideShell(t *testing.T) {
	tok := strings.Repeat("ab", 24)
	for _, p := range []string{"/shared/" + tok, "/shared/" + tok + "/view", "/shared/" + tok + "/download"} {
		ok := false
		for _, re := range outsideShellPaths {
			ok = ok || re.MatchString(p)
		}
		if !ok {
			t.Fatalf("%s not open to outside accounts", p)
		}
	}
	for _, p := range []string{"/shared/" + tok + "/x", "/shared/abc", "/shared/" + tok + "/../cases"} {
		for _, re := range outsideShellPaths {
			if re.MatchString(p) {
				t.Fatalf("%s should not match", p)
			}
		}
	}
	// A client-scoped TPA login reaches it too (the handler checks the client).
	if ok, _, _ := tpaScopedDecision(tpaLogin{ClientID: "c1", Role: "STAFF"}, "GET", "/shared/"+tok+"/view"); !ok {
		t.Fatal("client-scoped TPA login blocked from a shared link")
	}
}

func TestPickShareDoc(t *testing.T) {
	one := []bundleDoc{{id: "a", name: "x.pdf"}}
	if d, ok := pickShareDoc(one, ""); !ok || d.id != "a" {
		t.Fatal("single doc without ?doc=")
	}
	two := append(one, bundleDoc{id: "b"})
	if _, ok := pickShareDoc(two, ""); ok {
		t.Fatal("a bundle needs ?doc=")
	}
	if _, ok := pickShareDoc(two, "zzz"); ok {
		t.Fatal("unknown doc accepted")
	}
}

// A download link made without saying is watermarked; an upload link is not; an explicit choice is kept.
func TestShareWatermarkDefault(t *testing.T) {
	now := time.Now()
	in := shareLinkInput{Kind: "download"}
	if _, err := normalizeShareInput(&in, nil, now); err != nil || in.Watermark == nil || !*in.Watermark {
		t.Fatalf("download without watermark: %v %v", err, in.Watermark)
	}
	in = shareLinkInput{Kind: "upload"}
	if _, err := normalizeShareInput(&in, nil, now); err != nil || in.Watermark == nil || *in.Watermark {
		t.Fatalf("upload: %v %v", err, in.Watermark)
	}
	off := false
	in = shareLinkInput{Kind: "download", Watermark: &off}
	if _, err := normalizeShareInput(&in, nil, now); err != nil || *in.Watermark {
		t.Fatalf("explicit off not kept: %v", err)
	}
}
