package main

// apidocs_webhooks.go — the reference entries for partner webhooks (webhooks.go), the same for /tpa and /hp.

func webhookDocs(area, who string) map[string]apiDoc {
	manage := map[string]string{"/tpa": "Your TPA's admins, or an API key for the whole TPA.", "/hp": "Any of your plan's logins or API keys."}[area]
	hook := map[string]any{"id": "7f3a…", "url": "https://example.com/idre/events", "events": []string{"dispute.*", "invoice.issued"},
		"description": "Claims system", "active": true, "disabled_reason": "", "failing_since": nil, "last_success_at": "2026-12-29T15:02:11Z",
		"created_at": "2026-12-29T15:00:00Z", "pending": 0, "failed_7d": 0, "delivered_7d": 12}
	body := &apiBody{Properties: map[string]any{
		"url":         docStr("Your https address that receives events. It must be on the public internet; redirects aren't followed."),
		"events":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Event types, or families like `dispute.*`; leave out or `[\"*\"]` for every event."},
		"description": docStr("A name you'll recognize, up to 200 characters."),
	}, Required: []string{"url"}, Example: map[string]any{"url": "https://example.com/idre/events", "events": []string{"dispute.*", "invoice.issued", "documents.requested"}, "description": "Claims system"}}
	return map[string]apiDoc{
		"GET " + area + "/webhooks": {Summary: "Your webhooks and the events on offer",
			Description: "Your " + who + "'s webhooks with their last week's deliveries, and every event type you can subscribe to. " + manage,
			Response: map[string]any{"webhooks": []any{hook}, "events": []any{
				map[string]any{"type": "dispute.status_changed", "for": "both", "description": "A dispute's status or stage changed (data has status, stage and the previous ones)."}}}},
		"POST " + area + "/webhooks": {Summary: "Add a webhook",
			Description: "Up to 5 per organization. The answer holds the signing `secret` once: keep it, you need it to check each event's signature. " + manage,
			Body:        body, Status: "201", Response: map[string]any{"secret": "whsec_…", "webhook": hook}},
		"PATCH " + area + "/webhooks/{webhookId}": {Summary: "Change a webhook",
			Description: "Any of url, events, description; `active: false` pauses it, `active: true` turns it back on (after it was turned off for failing too).",
			Body: &apiBody{Properties: map[string]any{"url": docStr(""), "events": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"description": docStr(""), "active": map[string]any{"type": "boolean"}}, Example: map[string]any{"active": true}},
			Response: hook},
		"DELETE " + area + "/webhooks/{webhookId}": {Summary: "Delete a webhook", Description: "Its queued deliveries are dropped.", Response: map[string]any{"status": "DELETED"}},
		"POST " + area + "/webhooks/{webhookId}/rotate-secret": {Summary: "Get a new signing secret",
			Description: "The old secret stops signing at once, so update your system straight after.", Response: map[string]any{"secret": "whsec_…"}},
		"POST " + area + "/webhooks/{webhookId}/test": {Summary: "Send a test event now",
			Description: "Sends `webhook.test` to the address and tells you what came back. A failed test isn't retried.",
			Response:    map[string]any{"delivered": true, "status": 200, "error": "", "delivery_id": "c41b…", "event_id": "evt_…"}},
		"GET " + area + "/webhooks/{webhookId}/deliveries": {Summary: "What was sent, and what came back",
			Description: "The last 100 deliveries, newest first: PENDING (waiting for its next try), DELIVERED or FAILED, with the last answer.",
			Response: map[string]any{"deliveries": []any{map[string]any{"id": "c41b…", "event_id": "evt_…", "event_type": "invoice.issued", "status": "DELIVERED",
				"attempts": 1, "last_status": 200, "last_error": "", "created_at": "2026-12-29T15:02:10Z", "delivered_at": "2026-12-29T15:02:11Z", "next_attempt_at": nil,
				"payload": map[string]any{"id": "evt_…", "type": "invoice.issued", "data": map[string]any{"case_number": "FL26-001304"}}}}}},
		"POST " + area + "/webhooks/{webhookId}/deliveries/{deliveryId}/retry": {Summary: "Send a delivery again",
			Description: "For a DELIVERED or FAILED one, e.g. after fixing your receiver. It goes within a few seconds.", Response: map[string]any{"status": "PENDING"}},
	}
}
