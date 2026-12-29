package main

import (
	"strings"
	"testing"
)

func TestCurlSample(t *testing.T) {
	op := map[string]any{"requestBody": (&apiBody{Example: map[string]any{"note": "it's paid"}}).openAPI()}
	got := curlSample("POST", "/v1/tenants/{tenant}/tpa/disputes/{caseId}/pay", op, "https://x.test")
	for _, want := range []string{`curl -X POST "https://x.test/v1/tenants/fl/tpa/disputes/$CASE_ID/pay"`, `-H "Authorization: Bearer $TOKEN"`,
		`-H "Content-Type: application/json"`, `'\''s paid`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in\n%s", want, got)
		}
	}
	mp := map[string]any{"requestBody": (&apiBody{Multipart: true, Properties: map[string]any{"file": docFile("x"), "label": docStr("y")}}).openAPI()}
	got = curlSample("POST", "/v1/tenants/{tenant}/hp/responding/{caseId}/documents", mp, "https://x.test")
	if !strings.Contains(got, `-F "file=@document.pdf"`) || !strings.Contains(got, `-F "label=…"`) {
		t.Fatalf("multipart: %s", got)
	}
	if g := curlSample("GET", "/v1/tenants/{tenant}/tpa/me", map[string]any{}, "https://x.test"); g != "curl \"https://x.test/v1/tenants/fl/tpa/me\" \\\n  -H \"Authorization: Bearer $TOKEN\"" {
		t.Fatalf("get: %q", g)
	}
}
