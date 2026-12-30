package main

// More hand-written API reference entries (2026-12-23): the partner routes that were listed from the live router with
// no guide. Same rules as apidocs_curated.go: names and shapes come from the handlers; apidocs_test.go checks every key
// still names a real route.

var (
	packetRequiredNote = "The filing packet's required answers (when `packet` is sent; the portal and the SDK always send it): " +
		"`details.packet_provider_type`, `details.health_plan`, `details.plan_type`, `details.type_of_service`, `details.claims_submitted` (>= 1), " +
		"`details.packet_documents_submitted` holding claim_forms, denials_eobs, florida_license and final_determination_letter, " +
		"`details.certification_agreed` (true) with `certified_by_name`, `certified_by_title`, `certified_on` (YYYY-MM-DD) and `certified_signature` " +
		"(a data:image/png;base64 URL), `disputed_amount_cents` above zero, and at least one claim with a `claim_number` and its " +
		"`date_of_final_determination` (or `date_of_denial`). A missing one is refused with 400 \"the filing packet is not complete\"; " +
		"the answer's `problems` lists each."

	packetDetailsSchema = map[string]any{"type": "object", "description": "The packet form's answers.",
		"properties": map[string]any{
			"packet_provider_type":       docEnum("Required. With \"Other\", say what in provider_type_other.", packetProviderTypes...),
			"provider_type_other":        docStr("When packet_provider_type is \"Other\"."),
			"health_plan":                docStr("Required. The health plan's name."),
			"plan_type":                  docEnum("Required. With \"Other\", say what in plan_type_other.", packetPlanTypes...),
			"plan_type_other":            docStr("When plan_type is \"Other\"."),
			"type_of_service":            docEnum("Required. With \"Other\", say what in type_of_service_other.", packetServiceTypes...),
			"type_of_service_other":      docStr("When type_of_service is \"Other\"."),
			"claims_submitted":           docInt("Required. Number of claims (>= 1)."),
			"packet_documents_submitted": map[string]any{"type": "array", "items": map[string]string{"type": "string"}, "description": "Required. The documents you are submitting; must include claim_forms, denials_eobs, florida_license and final_determination_letter."},
			"certification_agreed":       map[string]any{"type": "boolean", "description": "Required: true."},
			"certified_by_name":          docStr("Required. Who certifies the filing."),
			"certified_by_title":         docStr("Required. Their title."),
			"certified_on":               docStr("Required. YYYY-MM-DD."),
			"certified_signature":        docStr("Required. The signature image as a data URL (data:image/png;base64,…)."),
		}}

	packetExample = map[string]any{
		"disputed_amount_cents": 125000,
		"claims": []map[string]any{{"claim_number": "4471", "date_of_service": "2026-08-02", "billed_cents": 300000, "paid_cents": 175000,
			"disputed_cents": 125000, "date_of_final_determination": "2026-10-01"}},
		"details": map[string]any{"packet_provider_type": "Physician/Medical Group", "health_plan": "Gulf Health Plan", "plan_type": "Commercial HMO",
			"type_of_service": "Professional", "claims_submitted": 1,
			"packet_documents_submitted": []string{"claim_forms", "denials_eobs", "florida_license", "final_determination_letter"},
			"certification_agreed":       true, "certified_by_name": "Megan Carter", "certified_by_title": "Billing manager", "certified_on": "2026-12-23",
			"certified_signature": "data:image/png;base64,iVBORw0KGgo…"},
	}

	docFileBody  = &apiBody{Multipart: true, Properties: map[string]any{"file": docFile("The file.")}, Required: []string{"file"}}
	docPDFBody   = &apiBody{Multipart: true, Properties: map[string]any{"file": docFile("A PDF.")}, Required: []string{"file"}}
	docCSVRoster = &apiBody{Multipart: true, Properties: map[string]any{"file": docFile("CSV with the header party_name,party_type,contact_email,npi,tin,address; one row per party.")},
		Required: []string{"file"}}
	docZipFolders = &apiBody{Multipart: true, Properties: map[string]any{"file": docFile("A ZIP with one top-level folder per party (named as the party). Inside: the six slot-named PDFs (eob.pdf, itemized_bill.pdf, …) or one merged.pdf.")},
		Required: []string{"file"}}
	docSenderBody = &apiBody{Properties: map[string]any{"email": docStr("The address, e.g. claims@yourcompany.com.")}, Required: []string{"email"},
		Example: map[string]any{"email": "claims@yourcompany.com"}}
	docFeeScope = &apiBody{Properties: map[string]any{
		"case_id": docStr("One dispute."), "client_id": docStr("Every unpaid dispute of one client."), "batch_id": docStr("Every unpaid dispute of one bulk filing."),
		"case_ids": map[string]any{"type": "array", "items": map[string]string{"type": "string"}, "description": "Only these disputes."},
	}, Example: map[string]any{"client_id": "5e2…"}}
	docAuditQuery = []apiParam{{Name: "q", Description: "Search the entries."}, {Name: "views", Description: "1 to include page views (left out by default)."}}
)

func init() {
	packetSchema["description"] = "The filing packet: the claims in dispute and the packet form's answers. " + packetRequiredNote
	packetSchema["properties"].(map[string]any)["details"] = packetDetailsSchema
	for _, a := range []struct{ area, who, party, partyParam string }{{"/tpa", "TPA", "client", "clientId"}, {"/hp", "plan", "party", "partyId"}} {
		m := map[string]apiDoc{
			"GET " + a.area + "/audit": {Summary: "Your organization's audit trail",
				Description: "What your " + a.who + "'s people and keys did, newest first. A login limited to one " + a.party + " sees only entries about it.", Query: docAuditQuery},
			"GET " + a.area + "/authorized-senders": {Summary: "Addresses that may email for you",
				Description: "Besides your registered address and your team, the addresses whose mail the office accepts as yours. `may_edit` says whether you can change them.",
				Response:    map[string]any{"registered": "disputes@yourcompany.com", "senders": []any{}, "may_edit": true}},
			"POST " + a.area + "/authorized-senders":   {Summary: "Add an address that may email for you", Body: docSenderBody},
			"DELETE " + a.area + "/authorized-senders": {Summary: "Remove an address that may email for you", Body: docSenderBody},
			"GET " + a.area + "/disputes/{caseId}/reply-code": {Summary: "A dispute's reply code",
				Description: "Put this code in the subject of mail sent from an address the office doesn't know, so it is filed on the dispute.",
				Response:    map[string]any{"code": "R7K2QX"}},
			"POST " + a.area + "/disputes/{caseId}/documents": {Summary: "Add a document to a dispute you filed",
				Description: "For a dispute filed without its documents (for example `disputes.csv` on its own), also while its fee is unpaid. Not once it is closed (409).",
				Body:        docFileBody, Status: "201"},
			"GET " + a.area + "/documents.zip": {Summary: "Download dispute documents in bulk",
				Description:  "A ZIP of your disputes' documents, and of the office's documents once they were sent to you. Narrow it with the query; with none, every dispute you may see (up to 2 GB).",
				Query:        []apiParam{{Name: "case_id", Description: "A dispute; repeat for several."}, {Name: "client_id", Description: "One " + a.party + "'s disputes."}, {Name: "batch_id", Description: "One bulk filing's disputes."}},
				ResponseType: "application/zip"},
			"GET " + a.area + "/prefill": {Summary: "Filing answers read from a document set",
				Description: "What the documents in a set already say (claims, amounts, the other side), to fill in the filing before you send it.",
				Query:       []apiParam{{Name: "package_id", Description: "The document set.", Required: true}}},
			"GET " + a.area + "/sent-documents/{docId}": {Summary: "Download a document the office sent you", ResponseType: "application/octet-stream"},
			"POST " + a.area + "/fees/checkout/{groupId}/confirm": {Summary: "Settle a payment page you came back from",
				Description: "Call it when the payer returns from the payment page; otherwise the payment settles when the processor tells us. The answer's `status` says where it stands."},
			"POST " + a.area + "/fees/checkout/{groupId}/cancel": {Summary: "Close a payment page that was left",
				Description: "So it can't be paid later by mistake. If it was paid meanwhile, the answer says so.", Response: map[string]any{"status": "CANCELLED"}},
			"POST " + a.area + "/packages/bulk": {Summary: "Upload document sets for many " + a.party + "s in one ZIP",
				Description: "Each folder becomes its own set; the answer reports each folder, so one bad folder never blocks the rest.", Body: docZipFolders, Status: "201"},
		}
		for k, v := range m {
			apiCurated[k] = v
		}
	}
	// Same shape as the TPA's client routes.
	for hp, tpa := range map[string]string{
		"POST /hp/parties/{partyId}/packages": "POST /tpa/clients/{clientId}/packages", "POST /hp/packages/{packageId}/docs": "POST /tpa/packages/{packageId}/docs",
		"POST /hp/packages/{packageId}/merged": "POST /tpa/packages/{packageId}/merged", "GET /hp/packages/{packageId}": "GET /tpa/packages/{packageId}",
		"PUT /hp/parties/{partyId}/profile": "PUT /tpa/clients/{clientId}/profile", "POST /hp/parties/{partyId}/payments": "POST /tpa/clients/{clientId}/payments",
		"GET /hp/disputes/{caseId}/fee": "GET /tpa/disputes/{caseId}/fee",
	} {
		apiCurated[hp] = apiCurated[tpa]
	}

	more := map[string]apiDoc{
		// Shared
		"POST /cases/{caseId}/documents":     {Summary: "Upload a document to a dispute", Body: docFileBody, Status: "201"},
		"GET /notifications":                 {Summary: "Your notifications", Description: "Newest first, up to 50 a call."},
		"GET /notifications/count":           {Summary: "How many notifications are unread"},
		"POST /notifications/read-all":       {Summary: "Mark every notification read"},
		"POST /notifications/{notifId}/read": {Summary: "Mark one notification read"},
		"GET /upload-policy":                 {Summary: "Accepted file types and size limits", Description: "Check a file against these before sending it."},
		"POST /uploads": {Summary: "Start a large upload", Description: "For files too big for one request: start here, send the file in chunks with PATCH, then use the upload id where a file is asked for.",
			Body: &apiBody{Properties: map[string]any{"filename": docStr("The file's name."), "size": docInt("Its size in bytes.")}, Required: []string{"filename", "size"}}, Status: "201"},
		"PATCH /uploads/{uploadId}": {Summary: "Send the next chunk of a large upload",
			Description: "The body is the raw bytes (1 byte to 16 MB); the `Upload-Offset` header says where the chunk starts. A wrong offset gets 409 with the offset to use."},
		"GET /uploads/{uploadId}":    {Summary: "How far a large upload has got"},
		"DELETE /uploads/{uploadId}": {Summary: "Cancel a large upload"},

		// TPA
		"POST /tpa/clients/import":                            {Summary: "Add many clients from a CSV", Description: "Each row is checked on its own; the answer reports every row.", Body: docCSVRoster},
		"GET /tpa/clients/{clientId}/authorization-letter":    {Summary: "Download a client's letter of authorization", ResponseType: "application/pdf"},
		"POST /tpa/clients/{clientId}/authorization-letter":   {Summary: "Upload a client's letter of authorization", Description: "Replaces the current letter.", Body: docPDFBody, Status: "201"},
		"DELETE /tpa/clients/{clientId}/authorization-letter": {Summary: "Remove a client's letter of authorization", Description: "The old letter is kept as history."},
		"PUT /tpa/clients/{clientId}/group": {Summary: "Put a client in a provider group",
			Body: &apiBody{Properties: map[string]any{"group_id": docStr("The group; \"\" for none.")}, Required: []string{"group_id"}}},
		"GET /tpa/clients/{clientId}/payments": {Summary: "A client's saved payment methods (masked)"},
		"POST /tpa/clients/{clientId}/status": {Summary: "Suspend or reactivate a client", Description: "TPA admins.",
			Body: &apiBody{Properties: map[string]any{"status": docEnum("", "ACTIVE", "SUSPENDED")}, Required: []string{"status"}}},
		"GET /tpa/disputes/bulk": {Summary: "Your bulk filings", Description: "Each batch with how far it has got."},
		"PATCH /tpa/disputes/{caseId}": {Summary: "Correct a dispute while its fee is unpaid", Description: "Only the fields sent change.",
			Body: &apiBody{Properties: map[string]any{"client_id": docStr(""), "contact_name": docStr(""), "disputed_amount_cents": docInt(""), "notes": docStr("")}}},
		"GET /tpa/disputes/{caseId}/filing": {Summary: "A dispute's filing in full", Description: "The filing packet as it stands, with its change history."},
		"PUT /tpa/disputes/{caseId}/filing": {Summary: "Edit a dispute's filing while its fee is unpaid",
			Description: "The body is the whole filing packet. Once the fee is paid this answers 409: send a change request instead.\n\n" + packetRequiredNote,
			Body:        &apiBody{Properties: map[string]any{"claims": packetSchema["properties"].(map[string]any)["claims"], "disputed_amount_cents": docInt(""), "details": packetDetailsSchema}, Example: packetExample}},
		"POST /tpa/disputes/{caseId}/change-requests": {Summary: "Ask for a change to a paid dispute",
			Description: "A case manager reviews it. One request at a time: withdraw a waiting one to send another.",
			Body:        &apiBody{Properties: map[string]any{"packet": packetSchema, "reason": docStr("Why the change is needed (up to 2,000 characters).")}, Required: []string{"packet", "reason"}}, Status: "201"},
		"DELETE /tpa/disputes/{caseId}/change-requests/{requestId}": {Summary: "Withdraw your waiting change request"},
		"POST /tpa/disputes/{caseId}/withdraw": {Summary: "Ask to withdraw a dispute", Description: "Any time before it closes; the office confirms it with you.",
			Body: &apiBody{Properties: map[string]any{"reason": docStr("Why (up to 2,000 characters).")}, Required: []string{"reason"}}, Status: "201"},
		"POST /tpa/fees/options": {Summary: "What paying a set of disputes would cost, and how",
			Description: "The total, each client's share with its saved methods, and your own saved methods.", Body: docFeeScope},
		"GET /tpa/fees/runs/{runId}": {Summary: "Each charge of a saved-method payment"},
		"GET /tpa/finance": {Summary: "Invoices and payments", Description: "What your disputes owe and have paid. TPA admins and Finance logins only (a STAFF key gets 403).",
			Query: []apiParam{{Name: "client_id", Description: "One client."}, {Name: "format", Description: "csv for a spreadsheet."}}},
		"GET /tpa/groups": {Summary: "Your provider groups", Description: "Each with how many providers are in it."},
		"POST /tpa/groups": {Summary: "Add a provider group",
			Body: &apiBody{Properties: map[string]any{"name": docStr(""), "tin": docStr(""), "npi": docStr(""), "contact_email": docStr("")}, Required: []string{"name"}}, Status: "201"},
		"PATCH /tpa/groups/{groupId}": {Summary: "Change or suspend a provider group", Description: "Only the fields sent change.",
			Body: &apiBody{Properties: map[string]any{"name": docStr(""), "tin": docStr(""), "npi": docStr(""), "contact_email": docStr(""), "status": docEnum("", "ACTIVE", "SUSPENDED")}}},
		"POST /tpa/invite-code":                        {Summary: "A new code for a colleague to join your TPA", Description: "Replaces any code still pending. People only."},
		"GET /tpa/onboarding":                          {Summary: "Your clients' readiness", Description: "Every client with its three set-up steps."},
		"DELETE /tpa/packages/{packageId}/docs/{slot}": {Summary: "Take a file out of a set not yet filed", Description: "The slot becomes MISSING; the file stays in the set's history."},
		"GET /tpa/payment-methods":                     {Summary: "Saved payment methods", Query: []apiParam{{Name: "client_id", Description: "One client's; leave out for the TPA's own."}}},
		"POST /tpa/payment-methods/setup": {Summary: "Open a page to save a card or bank account",
			Body: &apiBody{Properties: map[string]any{"client_id": docStr("For one client; leave out for the TPA itself."), "label": docStr("")}}, Status: "201"},
		"POST /tpa/payment-methods/setup/{sessionId}/confirm": {Summary: "Finish saving a payment method", Description: "Call it when the payer returns from the page."},
		"DELETE /tpa/payment-methods/{methodId}":              {Summary: "Remove a saved payment method", Description: "It can never be charged again."},
		"GET /tpa/clients/{clientId}/staff-letter":            {Summary: "A client's staff authorization letter", Description: "The current letter's details ({\"letter\": null} when none), or with ?file=1 the PDF. Disputes filed for this client carry it in place of your organization's own letter."},
		"POST /tpa/clients/{clientId}/staff-letter":           {Summary: "Upload a client's staff authorization letter", Description: "Multipart field file, a PDF signed by an officer naming the staff who may act on this client's disputes. Replaces the client's current letter; new disputes for the client carry it."},
		"DELETE /tpa/clients/{clientId}/staff-letter":         {Summary: "Remove a client's staff authorization letter", Description: "Kept as history. New disputes for the client go back to carrying your organization's own letter."},
		"GET /tpa/staff-letter":                               {Summary: "Your staff authorization letter", Description: "The current letter's details (`{\"letter\": null}` when none); `?file=1` for the PDF.", Query: []apiParam{{Name: "file", Description: "1 for the PDF itself."}}},
		"POST /tpa/staff-letter":                              {Summary: "Upload your staff authorization letter", Description: "Replaces the current letter.", Body: docPDFBody, Status: "201"},
		"DELETE /tpa/staff-letter":                            {Summary: "Remove your staff authorization letter", Description: "Kept as history."},
		"GET /tpa/tasks":                                      {Summary: "Your organization's tasks", Description: "status=open (default; soonest due first, with overdue marked) or done (the last 180 days, newest first). Each has who added it and the dispute it is about, if any."},
		"POST /tpa/tasks/{taskId}/reopen":                     {Summary: "Reopen a task", Description: "Puts a done task back on the open list."},
		"POST /tpa/tasks": {Summary: "Add a task for your organization",
			Body: &apiBody{Properties: map[string]any{"subject": docStr("Up to 300 characters."), "due_date": docStr("YYYY-MM-DD."), "case_id": docStr("A dispute you filed (optional).")}, Required: []string{"subject"}}, Status: "201"},
		"POST /tpa/tasks/{taskId}/done": {Summary: "Mark a task done"},
		"POST /tpa/team": {Summary: "Add an employee", Description: "They get a login of their own by e-mail. TPA admins; people only.",
			Body: &apiBody{Properties: map[string]any{"full_name": docStr(""), "email": docStr(""), "team_role": docEnum("", "ADMIN", "STAFF", "FINANCE"), "client_id": docStr("Limit the login to one client; leave out for the whole TPA.")},
				Required: []string{"full_name", "email"}}, Status: "201"},
		"PATCH /tpa/team/{sub}": {Summary: "Change an employee's role or client",
			Body: &apiBody{Properties: map[string]any{"team_role": docEnum("", "ADMIN", "STAFF", "FINANCE"), "client_id": docStr("Leave out to keep it; \"\" for the whole TPA.")}}},
		"DELETE /tpa/team/{sub}": {Summary: "Remove an employee", Description: "Their login is unlinked and disabled."},

		// Health plan
		"GET /hp/onboarding":                                 {Summary: "Your parties' readiness", Description: "Every party with its three set-up steps."},
		"POST /hp/parties":                                   {Summary: "Add a party you file for", Body: &apiBody{Properties: map[string]any{"party_name": docStr(""), "party_type": docEnum("", "PROVIDER", "HEALTH_PLAN"), "contact_email": docStr("")}, Required: []string{"party_name"}}, Status: "201"},
		"POST /hp/parties/import":                            {Summary: "Add many parties from a CSV", Body: docCSVRoster},
		"GET /hp/parties/{partyId}/payments":                 {Summary: "A party's saved payment methods (masked)"},
		"GET /hp/sent-documents":                             {Summary: "Letters and documents the office sent you", Query: []apiParam{{Name: "case_id", Description: "One dispute."}}},
		"GET /hp/responding/{caseId}/documents/{docId}/file": {Summary: "Download a document of a dispute filed against you", ResponseType: "application/octet-stream"},
	}
	for k, v := range more {
		apiCurated[k] = v
	}

	// The filing endpoints: say what the packet must hold.
	for _, k := range []string{"POST /tpa/intake", "POST /hp/intake"} {
		d := apiCurated[k]
		d.Description = docOr(d.Description, "Files one dispute.") + "\n\n" + packetRequiredNote
		if d.Body != nil {
			if d.Body.Example == nil {
				d.Body.Example = map[string]any{"party_id": "5e2…", "disputed_amount_cents": 125000, "other_party_name": "Coral Imaging Center", "other_party_npi": "1234567893"}
			}
			d.Body.Example = mergeExample(d.Body.Example, packetExample)
		}
		apiCurated[k] = d
	}
}

// mergeExample adds the packet to a filing example.
func mergeExample(ex any, packet map[string]any) any {
	m, _ := ex.(map[string]any)
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	out["packet"] = packet
	return out
}
