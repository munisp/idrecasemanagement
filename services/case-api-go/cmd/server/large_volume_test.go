package main

import (
	"bytes"
	"net/http/httptest"
	"testing"
)

func TestLargeVolumePolicyServed(t *testing.T) {
	w := httptest.NewRecorder()
	(&server{}).largeVolumePolicy(w, httptest.NewRequest("GET", largeVolumePolicyPath, nil))
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/pdf" || !bytes.HasPrefix(w.Body.Bytes(), []byte("%PDF")) {
		t.Fatalf("policy: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if !registeredFeatures["large_volume_policy"] || featureDefaultOff["large_volume_policy"] {
		t.Fatal("large_volume_policy should be a feature that is on by default")
	}
}

// The health plan's link carries its notice, the response form, the preliminary review letter and the filing
// party's documents -- not the filing party's documents alone.
func TestPlanNotificationSet(t *testing.T) {
	b, ok := letterBundles["plan_notification"]
	if !ok {
		t.Fatal("plan_notification has no document set")
	}
	want := map[string]bool{"plan_notification_letter": false, "fl_plan_packet": false, "acceptance_letter": false,
		"partial_acceptance_letter": false, "ineligible_letter": false}
	filing := false
	for _, p := range b.parts {
		if p == filingPart {
			filing = true
		}
		if _, ok := want[p.tpl]; ok {
			want[p.tpl] = true
		}
	}
	for k, v := range want {
		if !v {
			t.Errorf("set lacks %s", k)
		}
	}
	if !filing {
		t.Error("set lacks the filing party's documents")
	}
}
