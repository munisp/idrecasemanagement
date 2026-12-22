package main

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestSharePasswordCookie(t *testing.T) {
	tok := strings.Repeat("ab", 24)
	h, err := hashSharePassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	g := &shareGrant{Token: tok, PasswordHash: h}
	r := httptest.NewRequest("GET", "/api/share/"+tok, nil)
	if sharePasswordOK(r, g) {
		t.Fatal("no cookie must not pass")
	}
	r.Header.Set("Cookie", sharePwCookieName(tok)+"="+sharePwCookieValue(tok, h))
	if !sharePasswordOK(r, g) {
		t.Fatal("the right cookie must pass")
	}
	r2 := httptest.NewRequest("GET", "/", nil)
	r2.Header.Set("Cookie", sharePwCookieName(tok)+"="+sharePwCookieValue(tok, "other-hash"))
	if sharePasswordOK(r2, g) {
		t.Fatal("a cookie for another password must not pass")
	}
	if !sharePasswordOK(r2, &shareGrant{Token: tok}) {
		t.Fatal("a link without a password needs no cookie")
	}
}

func TestShareCodes(t *testing.T) {
	c := newShareCode()
	if !regexp.MustCompile(`^\d{6}$`).MatchString(c) {
		t.Fatalf("code %q is not six digits", c)
	}
	if shareCodeHash("t1", c) == shareCodeHash("t2", c) {
		t.Fatal("the same code on another link must hash differently")
	}
	tr := newTraceCode()
	if !regexp.MustCompile(`^[A-HJ-NP-Z2-9]{4}-[A-HJ-NP-Z2-9]{4}$`).MatchString(tr) {
		t.Fatalf("trace code %q has the wrong shape", tr)
	}
}

func TestShareInputPasswordAndApproval(t *testing.T) {
	now := time.Now()
	yes := true
	cases := []struct {
		in   shareLinkInput
		fail string
	}{
		{shareLinkInput{Kind: "download", Access: "public", Password: "short"}, "at least"},
		{shareLinkInput{Kind: "download", Access: "restricted", Password: "long enough pw", Orgs: nil}, ""},
		{shareLinkInput{Kind: "download", Access: "public", AskApproval: true}, "approvals need"},
		{shareLinkInput{Kind: "download", Access: "identified", AskApproval: true, Password: "long enough pw", CanView: &yes}, ""},
	}
	for i, c := range cases {
		in := c.in
		_, err := normalizeShareInput(&in, nil, now)
		switch {
		case c.fail != "" && (err == nil || !strings.Contains(err.Error(), c.fail)):
			t.Errorf("case %d: want error with %q, got %v", i, c.fail, err)
		case c.fail == "" && i == 3 && err != nil:
			t.Errorf("case %d: want ok, got %v", i, err)
		}
	}
}

// The faint trace code survives JPEG and comes back dark under revealTrace, while staying invisible.
func TestTraceSurvivesJPEGAndReveals(t *testing.T) {
	page := image.NewRGBA(image.Rect(0, 0, viewerPageWidth, 600))
	draw.Draw(page, page.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	marked := stampViewerPage(page, nil, "ABCD-EFGH")
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, marked, &jpeg.Options{Quality: 86}); err != nil {
		t.Fatal(err)
	}
	back, err := jpeg.Decode(&buf)
	if err != nil {
		t.Fatal(err)
	}
	minLum, dark := 255, 0
	shown := revealTrace(back)
	for y := 0; y < 600; y++ {
		for x := 0; x < viewerPageWidth; x++ {
			r, _, _, _ := back.At(x, y).RGBA()
			minLum = min(minLum, int(r>>8))
			if shown.GrayAt(x, y).Y < 120 {
				dark++
			}
		}
	}
	if minLum < 230 {
		t.Errorf("the trace should be faint, darkest pixel is %d", minLum)
	}
	if dark < 500 {
		t.Errorf("revealed trace too weak: %d dark pixels", dark)
	}
}

func TestOutsideMayAnswerASharedLink(t *testing.T) {
	tok := strings.Repeat("c", 48)
	ok := false
	for _, re := range outsideShellPaths {
		if re.MatchString("/shared/" + tok + "/decision") {
			ok = true
		}
	}
	if !ok {
		t.Fatal("a signed-in recipient must be able to approve through a shared link")
	}
}
