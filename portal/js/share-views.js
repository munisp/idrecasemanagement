"use strict";
// share-views.js — sharing case documents by secure link (share_access.go):
// the Share dialog (who may open it, view / download per organization, expiry,
// watermark), the case's list of links (turn off, change expiry, who opened it),
// and #/shared/<token>, where a signed-in recipient opens a restricted link.
const ShareViews = (() => {
  const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
  // A link works until the end of the chosen day (the server stores 23:59:59 UTC): show that day, not the next one.
  const day = (d) => (d ? new Date(d).toLocaleDateString("en-US", { dateStyle: "medium", timeZone: "UTC" }) : "—");
  const when = (d) => (d ? new Date(d).toLocaleString("en-US", { dateStyle: "medium", timeStyle: "short" }) : "—");
  const iso = (d) => `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`; // local date
  const plus = (days) => iso(new Date(Date.now() + days * 864e5));
  const accessWords = {
    public: "Anyone with the link",
    identified: "Anyone who gives their name and e-mail",
    restricted: "Only signed-in people I choose",
  };

  // The Share dialog. Resolves to the created link ({url, ...}) or null when cancelled.
  async function shareDialog(caseId, docId) {
    const [orgsR, docsR] = await Promise.all([
      Api.program.shareOrgs(caseId).catch(() => ({ orgs: [] })),
      Api.cases.documents(caseId).catch(() => []),
    ]);
    const orgs = orgsR.orgs || [];
    const docs = (docsR.documents || docsR || []).filter((d) => !d.sealed && d.scan_status !== "INFECTED");
    const orgRows = orgs.length
      ? orgs.map((o, i) => `<tr><td>${esc(o.name)} <span class="muted">· ${o.kind === "tpa" ? "TPA" : "Health plan"}, ${esc(o.role)}</span></td>
          <td style="text-align:center"><input type="checkbox" name="ov_${i}" aria-label="${esc(o.name)} may view" checked></td>
          <td style="text-align:center"><input type="checkbox" name="od_${i}" aria-label="${esc(o.name)} may download"></td></tr>`).join("")
      : `<tr><td colspan="3" class="muted">No TPA or health plan is linked to this case yet — only office staff will be able to open a restricted link.</td></tr>`;
    const html = `
      <div class="share-dlg">
      <label class="mfield"><span>What to share</span>
        <select name="what">
          <option value="zip">All of the case's documents (filing party's documentation)</option>
          ${docs.map((d) => `<option value="doc:${esc(d.doc_id || d.id)}"${docId && String(d.doc_id || d.id) === String(docId) ? " selected" : ""}>${esc(d.filename || "document")}</option>`).join("")}
        </select></label>
      <fieldset class="mfield"><legend>Who can open the link</legend>
        ${Object.entries(accessWords).map(([k, v], i) => `<label style="display:flex;align-items:center;gap:8px;margin:6px 0;font-weight:normal"><input type="radio" name="access" value="${k}" ${i === 0 ? "checked" : ""} style="width:auto;margin:0"> <span>${v}</span></label>`).join("")}
      </fieldset>
      <div class="sh-open">
        <label style="display:inline-block;margin-right:16px"><input type="checkbox" name="can_view" checked> Can view in the browser</label>
        <label style="display:inline-block"><input type="checkbox" name="can_download" checked> Can download</label>
      </div>
      <div class="sh-orgs" hidden>
        <p class="muted" style="margin:6px 0">Organizations on this case. Office staff who can see the case can always open it.</p>
        <table class="table compact"><thead><tr><th>Organization</th><th>View</th><th>Download</th></tr></thead><tbody>${orgRows}</tbody></table>
      </div>
      <label class="mfield"><span>Link works until</span>
        <input type="date" name="expires_at" value="${plus(7)}" min="${plus(1)}" max="${plus(365)}" required></label>
      <label style="display:block;margin:8px 0"><input type="checkbox" name="watermark" checked> Watermark every copy with who it was shared with, the case number and the date</label>
      <label class="mfield sh-pw"><span>Password (optional)</span><input type="password" name="password" minlength="8" maxlength="128" autocomplete="new-password" placeholder="At least 8 characters">
        <small class="muted">Give the password to the recipient separately, by phone or another message.</small></label>
      <label class="sh-ask" style="display:block;margin:8px 0"><input type="checkbox" name="ask_approval"> Ask recipients to approve the documents or request changes</label>
      <label class="mfield"><span>Note for your own list (optional)</span><input name="label" maxlength="120" placeholder="e.g. Records for Acme TPA"></label>
      <p class="muted">Recipients get a link, never an attachment. The link page explains how to open it, and you can turn it off at any time.</p>
      </div>`;
    // Show the per-organization table only for restricted links.
    setTimeout(() => {
      const box = document.querySelector(".share-dlg");
      if (!box) return;
      const sync = () => {
        const a = box.querySelector('input[name="access"]:checked')?.value;
        box.querySelector(".sh-orgs").hidden = a !== "restricted";
        box.querySelector(".sh-open").hidden = a === "restricted";
        // .mfield sets its own display, so "hidden" alone would not hide it.
        box.querySelector(".sh-pw").style.display = a === "restricted" ? "none" : "";
        box.querySelector(".sh-ask").style.display = a === "public" ? "none" : "";
      };
      box.addEventListener("change", sync);
      sync();
    }, 0);
    const v = await UI.modal({ title: "Share documents by secure link", html, submitLabel: "Create link", wide: true });
    if (!v) return null;
    const body = {
      kind: "download",
      access: v.access || "public",
      can_view: !!v.can_view,
      can_download: !!v.can_download,
      watermark: !!v.watermark,
      password: v.access === "restricted" ? "" : (v.password || ""),
      ask_approval: v.access !== "public" && !!v.ask_approval,
      expires_at: v.expires_at,
      label: v.label || "",
      max_uses: 0,
    };
    if (v.what === "zip") body.object_key = "zip:case-documents";
    else body.doc_id = String(v.what).slice(4);
    if (body.access === "restricted") {
      body.orgs = orgs.map((o, i) => ({ kind: o.kind, id: o.id, can_view: !!v[`ov_${i}`], can_download: !!v[`od_${i}`] }))
        .filter((o) => o.can_view || o.can_download);
    } else if (!body.can_view && !body.can_download) {
      UI.toast("Allow viewing, downloading or both.", { kind: "warn" });
      return null;
    }
    return Api.program.shareCreate(caseId, body);
  }

  // The case's links: status, who may open them, and the actions.
  async function linksBox(caseId, el) {
    if (!el) return;
    el.innerHTML = `<p class="muted">Loading shared links…</p>`;
    let links = [];
    try { links = (await Api.program.shareLinks(caseId)).links || []; } catch (e) { el.innerHTML = `<p class="muted">${esc(e.message)}</p>`; return; }
    const dl = links.filter((l) => l.kind === "download");
    if (!dl.length) { el.innerHTML = `<p class="muted">No documents shared by link yet.</p>`; return; }
    const who = (l) => {
      if (l.access !== "restricted") {
        const r = [l.can_view && "view", l.can_download && "download"].filter(Boolean).join(" + ");
        return `${esc(accessWords[l.access] || l.access)} <span class="muted">(${r})</span>`;
      }
      const o = l.orgs || [];
      return o.length ? o.map((x) => `${esc(x.name)} <span class="muted">(${[x.can_view && "view", x.can_download && "download"].filter(Boolean).join(" + ")})</span>`).join("<br>")
        : `Office staff only`;
    };
    el.innerHTML = `<table class="table compact share-links"><thead><tr><th>Shared</th><th>Who can open it</th><th>Until</th><th>Use</th><th>Status</th><th></th></tr></thead><tbody>
      ${dl.map((l) => `<tr data-id="${esc(l.id)}">
        <td>${esc(l.label || l.what)}${l.label ? `<br><span class="muted">${esc(l.what)}</span>` : ""}${l.watermark ? `<br><span class="muted">watermarked</span>` : ""}${l.password ? `<br><span class="muted">password</span>` : ""}${l.ask_approval ? `<br><span class="muted">approval requested</span>` : ""}
          ${(l.decisions || []).map((x) => `<br><span class="badge ${x.decision === "APPROVED" ? "ok" : "warn"}">${x.decision === "APPROVED" ? "Approved" : "Changes requested"}</span> <span class="muted">by ${esc(x.by)}${x.org ? `, ${esc(x.org)}` : ""}${x.comment ? `: ${esc(x.comment)}` : ""}</span>`).join("")}</td>
        <td>${who(l)}</td>
        <td>${day(l.expires_at)}</td>
        <td>${l.views} view(s), ${l.uses}/${l.max_uses} download(s)${l.last_visit ? `<br><span class="muted">last ${when(l.last_visit)}</span>` : ""}${l.capture_attempts ? `<br><span class="badge warn">${l.capture_attempts} screenshot/print attempt(s)</span>` : ""}</td>
        <td>${esc(l.status)}${l.revoked_at ? `<br><span class="muted">by ${esc(l.revoked_by)}</span>` : ""}</td>
        <td style="white-space:nowrap">
          ${l.url ? `<button type="button" class="mini ghost sl-copy" data-url="${esc(l.url)}">Copy link</button>` : ""}
          ${l.status !== "revoked" ? `<button type="button" class="mini ghost sl-exp">Change expiry</button>
            <button type="button" class="mini ghost sl-off">Turn off</button>` : ""}
          <button type="button" class="mini ghost sl-who">Who opened it</button></td></tr>`).join("")}
      </tbody></table>
      <p><button type="button" class="mini ghost sl-trace">Trace a leaked copy</button></p>`;
    el.onclick = async (ev) => {
      const b = ev.target.closest("button");
      if (!b) return;
      const id = b.closest("tr")?.dataset.id;
      try {
        if (b.classList.contains("sl-trace")) {
          await traceTool();
        } else if (b.classList.contains("sl-copy")) {
          await navigator.clipboard.writeText(b.dataset.url);
          UI.toast("Link copied");
        } else if (b.classList.contains("sl-off")) {
          if (!(await UI.confirm("Turn this link off?", "Anyone using it will see that it no longer works. This cannot be undone — share again to give access back.", "Turn off", true))) return;
          await Api.program.shareRevoke(caseId, id);
          UI.toast("Link turned off");
          linksBox(caseId, el);
        } else if (b.classList.contains("sl-exp")) {
          const v = await UI.modal({ title: "Change when the link stops working", submitLabel: "Save",
            fields: [{ name: "expires_at", label: "Works until", type: "date", value: plus(7), min: plus(1), max: plus(365), required: true }] });
          if (!v) return;
          await Api.program.shareExpiry(caseId, id, v.expires_at);
          UI.toast("Expiry changed");
          linksBox(caseId, el);
        } else if (b.classList.contains("sl-who")) {
          const r = await Api.program.shareVisits(caseId, id);
          const rows = (r.visits || []).map((x) => `<tr><td>${when(x.at)}</td><td>${esc(x.action)}</td><td>${esc(x.name || "")}${x.email ? ` &lt;${esc(x.email)}&gt;` : ""}${x.org ? ` <span class="muted">${esc(x.org)}</span>` : ""}</td><td class="muted">${esc(x.ip)}</td></tr>`).join("");
          await UI.modal({ title: "Who opened this link", wide: true, submitLabel: "Close",
            html: rows ? `<table class="table compact"><thead><tr><th>When</th><th>What</th><th>Who</th><th>From</th></tr></thead><tbody>${rows}</tbody></table>` : `<p class="muted">Nobody has opened it yet.</p>` });
        }
      } catch (e) { UI.toast(e.message, { kind: "warn" }); }
    };
  }

  // #/shared/<token> — a signed-in recipient opens what was shared with their organization.
  async function page(m) {
    const token = m[1];
    let info;
    try { info = await Api.shared.info(token); } catch (e) {
      return `<div class="view-head"><h1>Shared documents</h1></div>
        <div class="card"><p>${esc(e.message)}</p>
        <p class="muted">If you expected access, ask the person who sent you the link. <a href="/api/share/help" target="_blank" rel="noopener">How shared links work</a></p></div>`;
    }
    const docs = info.documents || [];
    const html = `<div class="view-head"><h1>Shared documents</h1>
        <p class="muted">Case ${esc(info.case_number)} · open until ${day(info.expires_at)} · shared with ${esc(info.viewer)}</p></div>
      <div class="card">
        ${docs.length ? `<table class="table compact"><thead><tr><th>Document</th><th></th></tr></thead><tbody>
          ${docs.map((d) => `<tr data-doc="${esc(d.id)}"><td>${esc(d.name)}</td><td style="white-space:nowrap">
            ${info.can_view ? `<button type="button" class="mini ghost sh-view">View</button>` : ""}
            ${info.can_download ? `<button type="button" class="mini ghost sh-dl">Download</button>` : ""}</td></tr>`).join("")}
          </tbody></table>` : `<p class="muted">${esc(info.error || "The documents for this link are not available yet.")}</p>`}
        ${info.can_download && docs.length > 1 ? `<p><button type="button" class="sh-all">Download all (zip)</button></p>` : ""}
        ${!info.can_download ? `<p class="muted">Your organization may view these documents; downloading is turned off.</p>` : ""}
        ${info.watermark ? `<p class="muted">Each copy is marked with your name, the case number and the date.</p>` : ""}
        <p class="muted">Opening and downloading are recorded on the case. <a href="/api/share/help" target="_blank" rel="noopener">How shared links work</a></p>
        ${info.ask_approval ? `<div class="sh-decide" style="margin-top:12px;padding:12px;border:1px solid var(--line,#e5e7eb);border-radius:8px">
          <strong>The sender asked you to review these documents.</strong>
          ${info.my_decision ? `<p class="muted">You answered: ${info.my_decision === "APPROVED" ? "approved" : "changes requested"}${info.my_comment ? ` (${esc(info.my_comment)})` : ""}. You can answer again.</p>` : ""}
          <textarea name="comment" rows="2" maxlength="2000" placeholder="Comment (needed when you request changes)" style="width:100%;margin:8px 0"></textarea>
          <button type="button" class="mini primary sh-approve">Approve</button>
          <button type="button" class="mini ghost sh-changes">Request changes</button></div>` : ""}
        <div id="sh-viewer"></div>
      </div>`;
    const wire = () => {
      const box = document.querySelector(".card");
      box?.addEventListener("click", async (ev) => {
        const b = ev.target.closest("button");
        if (!b) return;
        const doc = b.closest("tr")?.dataset.doc || "";
        try {
          if (b.classList.contains("sh-view")) {
            const f = await Api.shared.view(token, doc);
            const url = URL.createObjectURL(f.blob);
            const isImg = (f.blob.type || "").startsWith("image/");
            // A view-only link answers with page pictures in a plain page: show it in a frame that may run nothing.
            const isPage = (f.blob.type || "").startsWith("text/html");
            document.getElementById("sh-viewer").innerHTML = isImg
              ? `<img src="${url}" alt="${esc(f.name)}" style="max-width:100%;margin-top:12px;border:1px solid var(--line,#e5e7eb)">`
              : `<iframe src="${url}" title="${esc(f.name)}"${isPage ? ' sandbox="allow-scripts"' : ""} style="width:100%;height:75vh;margin-top:12px;border:1px solid var(--line,#e5e7eb)"></iframe>`;
          } else if (b.classList.contains("sh-approve") || b.classList.contains("sh-changes")) {
            const comment = box.querySelector(".sh-decide textarea")?.value.trim() || "";
            const decision = b.classList.contains("sh-approve") ? "APPROVED" : "CHANGES_REQUESTED";
            if (decision === "CHANGES_REQUESTED" && comment.length < 3) { UI.toast("Say what should change.", { kind: "warn" }); return; }
            await Api.shared.decide(token, { decision, comment });
            UI.toast(decision === "APPROVED" ? "Approval sent" : "Change request sent");
            App.rerender();
          } else if (b.classList.contains("sh-dl")) {
            await Api.shared.download(token, doc);
          } else if (b.classList.contains("sh-all")) {
            await Api.shared.download(token, "");
          }
        } catch (e) { UI.toast(e.message, { kind: "warn" }); }
      });
    };
    return { html, wire };
  }

  // Find who a leaked screenshot or code came from (share_protect.go).
  async function traceTool() {
    const html = `<p class="muted">Every view-only page carries a faint code. Upload a screenshot to bring it out, then type the code to see who opened that copy.</p>
      <p><input type="file" accept="image/png,image/jpeg,image/webp,image/gif" class="tr-file"> <button type="button" class="mini tr-reveal">Bring out the code</button></p>
      <div class="tr-img"></div>
      <p><input class="tr-code" placeholder="e.g. ABCD-EFGH" maxlength="9" style="width:12em"> <button type="button" class="mini tr-look">Look up</button></p>
      <div class="tr-out"></div>`;
    setTimeout(() => {
      const box = document.querySelector(".tr-file")?.closest("form, .modal, div");
      if (!box) return;
      box.addEventListener("click", async (ev) => {
        const b = ev.target.closest("button");
        if (!b) return;
        try {
          if (b.classList.contains("tr-reveal")) {
            const f = box.querySelector(".tr-file").files[0];
            if (!f) { UI.toast("Choose a screenshot first.", { kind: "warn" }); return; }
            const blob = await Api.program.shareTraceReveal(f);
            box.querySelector(".tr-img").innerHTML = `<img src="${URL.createObjectURL(blob)}" alt="Screenshot with the code brought out" style="max-width:100%;border:1px solid var(--line,#e5e7eb)">`;
          } else if (b.classList.contains("tr-look")) {
            const code = box.querySelector(".tr-code").value.trim();
            const r = await Api.program.shareTrace(code);
            box.querySelector(".tr-out").innerHTML = `<table class="table compact"><tbody>
              <tr><th>Who</th><td>${esc(r.name || (r.email ? "" : r.viewer || "someone with the link"))}${r.email ? ` &lt;${esc(r.email)}&gt;` : ""}${r.org ? ` · ${esc(r.org)}` : ""}</td></tr>
              <tr><th>When</th><td>${when(r.viewed_at)}</td></tr><tr><th>From</th><td>${esc(r.ip || "")}</td></tr>
              <tr><th>Document</th><td>${esc(r.document || "")}</td></tr><tr><th>Case</th><td>${esc(r.case_number || "")}</td></tr>
              <tr><th>Link</th><td>${esc(r.link || "")}</td></tr></tbody></table>`;
          }
        } catch (e) { UI.toast(e.message, { kind: "warn" }); }
      });
    }, 0);
    await UI.modal({ title: "Trace a leaked copy", html, wide: true, submitLabel: "Close" });
  }

  // Document versions (doc_versions.go): list old copies, upload a new one.
  async function versions(caseId, docId) {
    try {
      const r = await Api.cases.docVersions(caseId, docId);
      const rows = (r.versions || []).map((v) => `<tr><td>v${v.version}${v.current ? " (current)" : ""}</td><td>${esc(v.filename || "")}</td><td>${typeof CaseLayout !== "undefined" ? CaseLayout.who(v.uploaded_by) : esc(v.uploaded_by || "")}<div class="muted">${when(v.uploaded_at)}</div></td>
        <td>${v.current ? "" : `<button type="button" class="mini ghost" onclick="ShareViews.versionDownload('${caseId}','${docId}',${v.version},'${esc(v.filename || "document")}')">Download</button>`}</td></tr>`).join("");
      await UI.modal({ title: "Versions", wide: true, submitLabel: "Close",
        html: `<table class="table compact"><thead><tr><th>Version</th><th>File</th><th>Uploaded</th><th></th></tr></thead><tbody>${rows}</tbody></table>` });
    } catch (e) { UI.toast(e.message, { kind: "warn" }); }
  }
  async function versionDownload(caseId, docId, n, name) {
    try { await Api.cases.docVersionDownload(caseId, docId, n, name); } catch (e) { UI.toast(e.message, { kind: "warn" }); }
  }
  async function newVersion(caseId, docId, input) {
    const f = input.files[0];
    if (!f) return;
    try { await Api.cases.uploadVersion(caseId, docId, f); UI.toast("New version uploaded"); App.rerender(); }
    catch (e) { UI.toast(e.message, { kind: "warn" }); input.value = ""; }
  }

  return { shareDialog, linksBox, page, traceTool, versions, versionDownload, newVersion };
})();
