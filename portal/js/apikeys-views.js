"use strict";
// apikeys-views.js — API keys for TPAs and health plans (api_keys.go), the
// tenant admins' list of every partner key, and the staff API reference.
const ApiKeysViews = (() => {
  const esc = (s) => String(s ?? "").replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c]));
  const can = (...rs) => Auth.can(...rs);
  const when = (d) => (d ? new Date(d).toLocaleString("en-US", { dateStyle: "medium", timeStyle: "short" }) : "—");
  const outside = () => can("TPA", "HEALTH_PLAN") && !can("CASE_MANAGER", "PM", "TENANT_ADMIN", "FEDERAL_ADMIN", "PLATFORM_ADMIN", "FINANCE");
  const orgKind = () => (can("TPA") ? "tpa" : "hp");
  const later = (id, fn) => (async () => {
    for (let i = 0; i < 50 && !document.getElementById(id); i++) await new Promise((r) => setTimeout(r, 100));
    fn();
  })();

  // #/api-keys — an organization's own keys, or (tenant admins) every partner key.
  function page() {
    const staff = !outside();
    const kind = staff ? "staff" : orgKind();
    later("api-keys-box", () => listBox(kind));
    if (!staff) later("webhooks-box", () => hooksBox(kind));
    const docs = kind === "hp" ? "/developers.html#health-plan" : "/developers.html#tpa";
    return `<div class="view-head"><h1>${staff ? "Partner API keys" : "API keys"}</h1>
        ${staff ? "" : `<button onclick="ApiKeysViews.create('${kind}')">New key</button>`}</div>
      <div class="card"><p class="muted">${staff
        ? "Keys that TPAs and health plans use to connect their own systems. Each key acts as a member of its organization, with the same limits as its people. Revoking a key stops it at once."
        : `Connect your ${kind === "tpa" ? "TPA" : "plan"}'s own software to this portal. A key can do what your ${kind === "tpa" ? "staff" : "logins"} can do in the portal, and everything it does shows in your audit log under its name.`}
        <a href="${docs}" target="_blank" rel="noopener">Read the API guide</a>.</p>
        <div id="api-keys-box"><p class="muted">Loading…</p></div></div>
      ${staff ? "" : `<div class="card"><div class="view-head" style="margin:0 0 6px"><h2 style="margin:0">Webhooks</h2>
          <button class="mini" onclick="ApiKeysViews.addHook('${kind}')">Add webhook</button></div>
        <p class="muted">Instead of your system asking for changes, we send it each event about your disputes as it happens: a new document request,
          a status change, an invoice, a letter. Events carry ids only, never patient details. <a href="${docs}" target="_blank" rel="noopener">How to receive and check them</a>.</p>
        <div id="webhooks-box"><p class="muted">Loading…</p></div></div>`}`;
  }

  // ---- Webhooks (webhooks.go) ----
  let hookEvents = [];
  const EVENT_PRESETS = [["*", "Every event"], ["dispute.*", "Disputes: filed, status changes, responses, closings"],
    ["documents.requested,document_request.cancelled,extension.requested,permission.requested", "Requests from the review team"],
    ["invoice.issued,payment.received,payment.refunded", "Invoices and payments"], ["letter.sent", "Letters sent"], ["custom", "Let me list them…"]];
  const hookStatus = (h) => h.active
    ? (h.failing_since ? `<span class="badge s-pending" title="Failing since ${esc(when(h.failing_since))}">Failing</span>` : `<span class="badge s-filed">Active</span>`)
    : `<span class="badge s-rejected">${h.disabled_reason && !/by your organization/.test(h.disabled_reason) ? "Turned off" : "Paused"}</span>${h.disabled_reason ? `<br><span class="muted">${esc(h.disabled_reason)}</span>` : ""}`;

  async function hooksBox(kind) {
    const box = document.getElementById("webhooks-box");
    if (!box) return;
    try {
      const res = await Api.webhooks.list(kind);
      hookEvents = res.events || [];
      const hooks = res.webhooks || [];
      if (!hooks.length) { box.innerHTML = `<p class="muted">No webhooks yet. Add one with <strong>Add webhook</strong>.</p>`; return; }
      box.innerHTML = `<div class="tbl-wrap"><table class="tbl"><thead><tr><th>Address</th><th>Events</th><th>Last 7 days</th><th>Status</th><th></th></tr></thead><tbody>
        ${hooks.map((h) => `<tr>
          <td><span class="mono">${esc(h.url)}</span>${h.description ? `<br><span class="muted">${esc(h.description)}</span>` : ""}</td>
          <td>${(h.events || []).length ? (h.events || []).map((e) => `<code>${esc(e)}</code>`).join(" ") : "every event"}</td>
          <td>${Number(h.delivered_7d || 0)} delivered${Number(h.failed_7d) ? ` · <span class="error">${Number(h.failed_7d)} failed</span>` : ""}${Number(h.pending) ? ` · ${Number(h.pending)} waiting` : ""}
            <br><span class="muted">last delivered ${when(h.last_success_at)}</span></td>
          <td>${hookStatus(h)}</td>
          <td style="white-space:nowrap">
            <button class="mini" onclick="ApiKeysViews.testHook('${kind}','${esc(h.id)}')">Send test</button>
            <button class="mini ghost" onclick="ApiKeysViews.hookDeliveries('${kind}','${esc(h.id)}')">Deliveries</button>
            <button class="mini ghost" onclick="ApiKeysViews.toggleHook('${kind}','${esc(h.id)}',${h.active ? "false" : "true"})">${h.active ? "Pause" : "Turn on"}</button>
            <button class="mini ghost" onclick="ApiKeysViews.rotateHook('${kind}','${esc(h.id)}')">New secret</button>
            <button class="mini danger" onclick="ApiKeysViews.deleteHook('${kind}','${esc(h.id)}')">Delete</button></td></tr>`).join("")}</tbody></table></div>`;
    } catch (e) {
      box.innerHTML = `<p class="muted">${esc(e.status === 403 ? "Only your organization's admins can see and manage webhooks." : e.message)}</p>`;
    }
  }

  const secretModal = (title, secret) => UI.modal({
    title, submitLabel: "I've stored the secret", wide: true,
    html: `<p><strong>Copy the signing secret now.</strong> It is shown only this once. Your system uses it to check each event came from us
        (the <code>X-Idre-Signature</code> header; the API guide shows how).</p>
      <p><code class="mono">${esc(secret)}</code> <button class="mini ghost" type="button" onclick="Views.copyText(${esc(JSON.stringify(secret))}, 'Secret copied')">Copy</button></p>`,
  });

  async function addHook(kind) {
    const v = await UI.modal({
      title: "Add webhook", submitLabel: "Add webhook", fields: [
        { name: "url", label: "Your address", required: true, placeholder: "https://example.com/idre/events", hint: "An https address on the public internet. Answer 2xx within 15 seconds." },
        { name: "preset", label: "Which events", value: "*", options: EVENT_PRESETS },
        { name: "custom", label: "Event types (if you chose to list them)", placeholder: "e.g. dispute.status_changed, invoice.issued",
          hint: hookEvents.length ? "On offer: " + hookEvents.map((e) => e.type).join(", ") : "" },
        { name: "description", label: "Name", placeholder: "e.g. Claims system" },
      ],
    });
    if (!v) return;
    const events = (v.preset === "custom" ? v.custom : v.preset).split(",").map((x) => x.trim()).filter(Boolean);
    try {
      const r = await Api.webhooks.create(kind, { url: v.url.trim(), events: events.length === 1 && events[0] === "*" ? [] : events, description: v.description || "" });
      await secretModal("Webhook added", r.secret);
    } catch (e) { UI.toast(e.message, { kind: "error" }); return; }
    hooksBox(kind);
  }

  async function testHook(kind, id) {
    UI.toast("Sending a test event…");
    try {
      const r = await Api.webhooks.test(kind, id);
      if (r.delivered) UI.toast(`Delivered: your address answered ${r.status}`);
      else UI.toast(`Not delivered: ${r.error}`, { kind: "warn" });
    } catch (e) { UI.toast(e.message, { kind: "error" }); }
    hooksBox(kind);
  }

  async function hookDeliveries(kind, id) {
    let rows = [];
    try { rows = (await Api.webhooks.deliveries(kind, id)).deliveries || []; } catch (e) { UI.toast(e.message, { kind: "error" }); return; }
    const badge = (s) => `<span class="badge ${s === "DELIVERED" ? "s-filed" : s === "FAILED" ? "s-rejected" : "s-pending"}">${esc(s === "PENDING" ? "Waiting" : s === "DELIVERED" ? "Delivered" : "Failed")}</span>`;
    await UI.modal({
      title: "Deliveries", submitLabel: "Close", wide: true,
      html: rows.length ? `<div class="tbl-wrap" style="max-height:60vh;overflow:auto"><table class="tbl"><thead><tr><th>When</th><th>Event</th><th>Dispute</th><th>Result</th><th>Tries</th><th></th></tr></thead><tbody>
        ${rows.map((d) => `<tr><td>${when(d.created_at)}</td><td><code>${esc(d.event_type)}</code></td>
          <td>${esc(((d.payload || {}).data || {}).case_number || "")}</td>
          <td>${badge(d.status)} ${d.last_status ? `answered ${Number(d.last_status)}` : ""}${d.last_error ? `<br><span class="muted">${esc(d.last_error)}</span>` : ""}
            ${d.next_attempt_at ? `<br><span class="muted">next try ${when(d.next_attempt_at)}</span>` : ""}</td>
          <td>${Number(d.attempts || 0)}</td>
          <td>${d.status !== "PENDING" ? `<button class="mini ghost" type="button" onclick="ApiKeysViews.retryDelivery('${kind}','${esc(id)}','${esc(d.id)}', this)">Send again</button>` : ""}</td></tr>`).join("")}
        </tbody></table></div>` : `<p class="muted">Nothing sent yet. Use <strong>Send test</strong> to try your address.</p>`,
    });
  }

  async function retryDelivery(kind, id, did, btn) {
    try { await Api.webhooks.retry(kind, id, did); btn.textContent = "Queued"; btn.disabled = true; UI.toast("It goes again within a few seconds"); }
    catch (e) { UI.toast(e.message, { kind: "error" }); }
  }

  async function toggleHook(kind, id, on) {
    try { await Api.webhooks.update(kind, id, { active: on }); UI.toast(on ? "Webhook turned on" : "Webhook paused"); } catch (e) { UI.toast(e.message, { kind: "error" }); }
    hooksBox(kind);
  }

  async function rotateHook(kind, id) {
    if (!(await UI.confirm("Make a new signing secret?", "The current secret stops working at once: update your system straight after.", "New secret"))) return;
    try { const r = await Api.webhooks.rotate(kind, id); await secretModal("New signing secret", r.secret); } catch (e) { UI.toast(e.message, { kind: "error" }); }
  }

  async function deleteHook(kind, id) {
    if (!(await UI.confirm("Delete this webhook?", "Events stop going to this address, and its waiting deliveries are dropped.", "Delete", true))) return;
    try { await Api.webhooks.remove(kind, id); UI.toast("Webhook deleted"); } catch (e) { UI.toast(e.message, { kind: "error" }); }
    hooksBox(kind);
  }

  async function listBox(kind) {
    const box = document.getElementById("api-keys-box");
    if (!box) return;
    try {
      const res = await Api.apiKeys.list(kind);
      const keys = res.api_keys || [];
      if (!keys.length) {
        box.innerHTML = `<p class="muted">No keys yet.${kind === "staff" ? "" : " Make one with <strong>New key</strong>."}</p>`;
        return;
      }
      box.innerHTML = `<div class="tbl-wrap"><table class="tbl"><thead><tr>
          <th>Name</th>${kind === "staff" ? "<th>Organization</th>" : ""}<th>Client id</th><th>Access</th><th>Last used</th><th>Made by</th><th>Status</th><th></th></tr></thead><tbody>
        ${keys.map((k) => `<tr>
          <td>${esc(k.label)}</td>
          ${kind === "staff" ? `<td>${esc(k.org_name)} <span class="badge">${k.org_kind === "tpa" ? "TPA" : "Health plan"}</span></td>` : ""}
          <td class="mono">${esc(k.client_id)}</td>
          <td>${esc(k.team_role === "FINANCE" ? "Payments only" : k.org_kind === "tpa" ? "Staff" : "Plan")}${k.limited_to_client_name ? ` · ${esc(k.limited_to_client_name)} only` : ""}</td>
          <td>${when(k.last_used_at)}</td>
          <td>${esc(k.created_by)}<br><span class="muted">${when(k.created_at)}</span></td>
          <td>${k.revoked_at ? `<span class="badge s-rejected">Revoked</span>` : `<span class="badge s-filed">Active</span>`}</td>
          <td>${k.revoked_at ? "" : `<button class="mini danger" onclick="ApiKeysViews.revoke('${kind}', '${esc(k.id)}', ${esc(JSON.stringify(k.label))})">Revoke</button>`}</td>
        </tr>`).join("")}</tbody></table></div>`;
    } catch (e) {
      box.innerHTML = `<p class="muted">${esc(e.status === 403 ? (kind === "tpa" ? "Only your TPA's admins can see and manage API keys." : e.message) : e.message)}</p>`;
    }
  }

  async function create(kind) {
    const fields = [{ name: "label", label: "Name", required: true, placeholder: "e.g. Claims system", hint: "So you can tell your keys apart." }];
    if (kind === "tpa") {
      fields.push({ name: "team_role", label: "What it may do", value: "STAFF", options: [["STAFF", "File and follow disputes (staff)"], ["FINANCE", "Payments only (finance)"]] });
      let clients = [];
      try { clients = (await Api.program.tpaClientsAll()).clients || []; } catch { /* keep the whole-TPA option */ }
      fields.push({ name: "client_id", label: "Clients", value: "", options: [["", "All your clients"], ...clients.map((c) => [c.id, `Only ${c.party_name}`])] });
    }
    const v = await UI.modal({ title: "New API key", fields, submitLabel: "Make key" });
    if (!v) return;
    let key;
    try {
      key = await Api.apiKeys.create(kind, { label: v.label.trim(), team_role: v.team_role, client_id: v.client_id || "" });
    } catch (e) {
      UI.toast(e.message, { kind: "error" });
      return;
    }
    const copy = (val, what) => `<button class="mini ghost" type="button" onclick="Views.copyText(${esc(JSON.stringify(val))}, '${what} copied')">Copy</button>`;
    const curl = `curl -s ${key.token_url} \\\n  -d grant_type=client_credentials \\\n  -d client_id=${key.client_id} \\\n  -d client_secret=<secret>`;
    await UI.modal({
      title: "Your new API key", submitLabel: "I've stored the secret", wide: true,
      html: `<p><strong>Copy the secret now.</strong> It is shown only this once; if you lose it, revoke this key and make another.</p>
        <p>Client id<br><code class="mono">${esc(key.client_id)}</code> ${copy(key.client_id, "Client id")}</p>
        <p>Client secret<br><code class="mono">${esc(key.client_secret)}</code> ${copy(key.client_secret, "Secret")}</p>
        <p class="muted">Exchange them for a token (valid 5 minutes), then call <code>${esc(key.api_base)}/…</code> with <code>Authorization: Bearer &lt;token&gt;</code>:</p>
        <pre class="mono" style="white-space:pre-wrap">${esc(curl)}</pre>`,
    });
    listBox(kind);
  }

  async function revoke(kind, id, label) {
    if (!(await UI.confirm("Revoke this key?", `<strong>${esc(label)}</strong> stops working at once. Software using it will be refused.`, "Revoke key", true))) return;
    try {
      await Api.apiKeys.revoke(kind, id);
      UI.toast("Key revoked");
    } catch (e) {
      UI.toast(e.message, { kind: "error" });
    }
    listBox(kind);
  }

  // #/api-reference — every endpoint, for office staff (the internal OpenAPI document).
  function reference() {
    later("api-ref", async () => {
      const box = document.getElementById("api-ref");
      try {
        const [spec] = await Promise.all([Api.apiKeys.internalSpec(), loadRedoc()]);
        box.innerHTML = "";
        window.Redoc.init(spec, {
          expandResponses: "200,201", jsonSampleExpandLevel: 2, hideDownloadButton: false, scrollYOffset: 0,
          theme: { typography: { fontFamily: "inherit", headings: { fontFamily: "inherit" } } },
        }, box);
      } catch (e) {
        box.innerHTML = `<p class="muted">${esc(e.message)}</p>`;
      }
    });
    return `<div class="view-head"><h1>API reference</h1></div>
      <div class="card"><p class="muted">Every endpoint of this portal's API, read from the running service, with each one's implementation notes.
        Partners have their own guides at <a href="/developers.html" target="_blank" rel="noopener">/developers.html</a>${can("TENANT_ADMIN", "PLATFORM_ADMIN", "FEDERAL_ADMIN") ? `, and their keys are under <a href="#/api-keys">Partner API keys</a>` : ""}.</p></div>
      <div id="api-ref" class="api-ref"><p class="muted">Loading…</p></div>`;
  }

  let redocLoading = null;
  function loadRedoc() {
    if (window.Redoc) return Promise.resolve();
    redocLoading = redocLoading || new Promise((resolve, reject) => {
      const s = document.createElement("script");
      s.src = "/js/vendor/redoc-2.1.5.standalone.js";
      s.onload = () => resolve();
      s.onerror = () => reject(new Error("The reference viewer could not be loaded."));
      document.head.appendChild(s);
    });
    return redocLoading;
  }

  return { page, create, revoke, reference, addHook, testHook, hookDeliveries, retryDelivery, toggleHook, rotateHook, deleteHook };
})();
