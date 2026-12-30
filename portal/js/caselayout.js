// caselayout.js — the shape of the case page: a header that says what the dispute is and where it stands, one
// "next step" banner, and tabs by what people come to do. views.js builds the sections; this places them.
//
//   Overview      the steps, deadlines, notes
//   Documents     what was asked for and what arrived
//   Review        eligibility, case information, the summaries and the decision report
//   Letters & email   writing to the parties, generating letters, secure links
//   Billing       invoices, claim lines, money and time
//   Activity      what happened, calls, inquiries, related disputes
//
// A program section says where it goes with data-tab; one without goes to Review. Sections keep their ids, so
// a step button anywhere can open its section (reveal switches to the tab first).
const CaseLayout = (() => {
  const esc = (s) => String(s ?? "").replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c]));
  const fmtDate = (d) => (d ? new Date(/^\d{4}-\d{2}-\d{2}$/.test(d) ? d + "T12:00:00Z" : d).toLocaleDateString("en-US", { dateStyle: "medium" }) : "—");
  const usd = (c) => (c == null ? "—" : (Number(c) / 100).toLocaleString("en-US", { style: "currency", currency: "USD" }));
  const sentence = (s) => { const t = String(s || "").replace(/_/g, " ").toLowerCase(); return t.charAt(0).toUpperCase() + t.slice(1); };
  const TABS = [["overview", "Overview"], ["documents", "Documents"], ["review", "Review"], ["mail", "Letters & email"], ["billing", "Billing"], ["activity", "Activity"]];
  const TAB_KEY = "idre.case.tab";
  const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

  // ---- header ----------------------------------------------------------------------------------------------
  // How a dispute was filed (2026-11-26): the filer's uploaded packet PDF, the packet typed into the online form, or no
  // packet; and how many supporting documents came with the filing. One chip for the intake list and the case page.
  function filedWithChip(src, docs) {
    const n = Number(docs) || 0;
    const main = src === "pdf" ? `<span class="chip chip-pdf" title="The filer uploaded their filled packet PDF; it is kept under Documents › Intake">📎 Uploaded packet PDF</span>`
      : src === "form" ? `<span class="chip chip-form" title="The filer typed the packet into the online form; a PDF of what they entered is kept under Documents › Intake">⌨ Typed on the form</span>`
      : src === "none" ? `<span class="chip chip-none" title="Filed without a filing packet (opened by staff, by e-mail, or before the packet form)">No packet</span>` : "";
    return main + (n ? ` <span class="chip chip-docs" title="Supporting documents sent with the filing (Documents › Intake)">+ ${n} document${n === 1 ? "" : "s"}</span>` : "");
  }

  function header(c, prog, clocks) {
    const d = c.details || {};
    const programmed = !!(prog && prog.config);
    const provider = d.provider_org || (d.filing_party_type !== "HEALTH_PLAN" ? d.requester_org : "") || "Provider not named yet";
    const plan = d.health_plan || (d.filing_party_type === "HEALTH_PLAN" ? d.requester_org : "") || "Health plan not named yet";
    const status = programmed ? (c.internal_status || sentence(c.status)) : sentence(c.status);
    const amount = programmed ? c.disputed_amount_cents : c.qpa_cents;
    const facts = [
      [programmed ? "In dispute" : "QPA", usd(amount)],
      ["Claims", c.num_claims || d.claims_submitted || "—"],
      ...(d.line_of_business ? [["Line of business", d.line_of_business]] : []),
      ["Opened", fmtDate(c.opened_at)],
    ];
    // Running deadlines only: a met step's clock has stopped, and a working target is not a deadline.
    const chips = (clocks || []).filter((cl) => !["done", "met", "met_late"].includes(cl.state) && !cl.target && cl.remaining !== undefined).map((cl) => {
      const late = cl.remaining < 0;
      const txt = late ? `${Math.abs(cl.remaining)} days overdue` : cl.remaining === 0 ? "due today" : `${cl.remaining} days left`;
      return `<span class="case-clock ${late ? "late" : cl.remaining <= 3 ? "soon" : cl.remaining <= 7 ? "week" : "ok"}" title="${esc(cl.cite || "")} — due ${esc(cl.due || "")}">
        <b>${esc(txt)}</b> ${esc(cl.label)}</span>`;
    }).join("");
    return `<header class="case-head">
      <div class="case-head-top">
        <div class="case-title"><h1 class="mono">${esc(c.case_number)}</h1>
          <span class="case-status">${esc(status)}</span>
          ${programmed && c.agency_status ? `<span class="muted" title="What the Agency sees">Agency: ${esc(c.agency_status)}</span>` : ""}</div>
        <!--case-more-->
      </div>
      <p class="case-parties"><b>${esc(provider)}</b> <span class="case-v">v.</span> <b>${esc(plan)}</b>
        ${d.filing_party_type ? `<span class="chip">Filed by the ${d.filing_party_type === "HEALTH_PLAN" ? "health plan" : "provider"}</span>` : ""}
        ${filedWithChip(c.filed_with, c.filing_docs)}</p>
      <div class="case-main">
        <div class="case-main-left">
          <div class="case-story" id="case-story" data-case="${esc(c.id)}" aria-live="polite"><p class="muted">Summarising the case…</p></div>
          <dl class="case-facts">${facts.map(([k, v]) => `<div><dt>${esc(k)}</dt><dd>${esc(v)}</dd></div>`).join("")}</dl>
        </div>
        <aside class="case-team" aria-label="Case team"><h4>Case team</h4>
          <div id="case-assignee" data-case="${esc(c.id)}"><span class="muted">…</span></div></aside>
      </div>
      ${chips ? `<div class="case-clocks">${chips}</div>` : ""}
    </header>`;
  }

  // The case in words (GET /cases/{id}/summary): built from the case's current data each time the page is drawn, so
  // it says what the dispute is and where it stands now -- and, once decided, the result and the money.
  async function story(caseId) {
    const el = document.getElementById("case-story");
    if (!el) return;
    try {
      const s = await Api.cases.summary(caseId);
      const dec = s.decision;
      const pct = s.steps_total ? Math.round(100 * s.steps_done / s.steps_total) : 0;
      const cap = (t) => String(t || "").replace(/^./, (x) => x.toUpperCase());
      // Stage, eligibility and progress on one line.
      const stage = s.decided ? '<span class="case-story-tag done">Decided</span>' : s.closed ? '<span class="case-story-tag">Closed</span>'
        : s.stage ? `<span class="case-story-tag">${esc(s.stage)}</span>` : "";
      const elig = { ELIGIBLE: ["ok", "Eligible"], INELIGIBLE: ["bad", "Ineligible"], HOLD_AOR: ["warn", "On hold — representation"] }[s.eligibility?.result];
      const progress = s.steps_total ? `<span class="case-story-prog" title="${s.steps_done} of ${s.steps_total} steps done">
          <span class="case-story-bar"><span style="width:${pct}%"></span></span>${s.steps_done}/${s.steps_total} steps</span>` : "";
      // The highlighted box: the result once decided, else where the case is now.
      let box = "";
      if (dec) {
        const tiles = [
          ...(dec.awarded_cents != null ? [["Awarded to the provider", usd(dec.awarded_cents)]] : []),
          ...(dec.already_paid_cents ? [["Already paid by the plan", usd(dec.already_paid_cents)]] : []),
          ...(dec.owed_cents != null ? [["Still owed", usd(dec.owed_cents)]] : []),
          ...(dec.review_costs_billed_to ? [["Review costs billed to", cap(dec.review_costs_billed_to.replace(/^the /, ""))]] : []),
        ];
        box = `<div class="case-callout done"><div class="case-callout-head"><span class="case-callout-label">Result</span>
            ${dec.final_order_sent ? `<span class="muted">final order sent ${esc(dec.final_order_sent)}</span>` : ""}</div>
          <p class="case-callout-main">${esc(cap(dec.result || sentence(dec.outcome)))}</p>
          ${tiles.length ? `<dl class="case-callout-tiles">${tiles.map(([k, v]) => `<div><dt>${esc(k)}</dt><dd>${esc(v)}</dd></div>`).join("")}</dl>` : ""}</div>`;
      } else if (s.next?.label) {
        box = `<div class="case-callout"><span class="case-callout-label">Now</span>
          <p class="case-callout-main">${esc(s.next.label)} <span class="chip">${esc(s.next.owner)}</span></p></div>`;
      } else if (s.now) {
        box = `<div class="case-callout"><span class="case-callout-label">Status</span><p class="case-callout-main">${esc(s.now)}</p></div>`;
      }
      // What has been billed and whether it is paid.
      const fees = (s.money || []).length ? `<table class="case-fees" data-nosearch><thead><tr><th>Fee</th><th>Billed to</th><th class="num">Amount</th><th>Status</th></tr></thead><tbody>
          ${s.money.map((m) => `<tr><td>${esc(m.label)}</td><td>${esc(cap((m.party || "").toLowerCase().replace("_", " ")) || "—")}</td>
            <td class="num">${usd(m.amount_cents)}</td>
            <td>${m.status === "PAID" ? `<span class="badge s-paid">Paid</span>${m.paid_on ? ` <span class="muted">${esc(m.paid_on)}</span>` : ""}`
              : m.status === "OPEN" ? `<span class="badge warn">Unpaid</span>${m.due_on ? ` <span class="muted">due ${esc(m.due_on)}</span>` : ""}`
              : `<span class="badge">${esc(sentence(m.status))}</span>`}</td></tr>`).join("")}</tbody>
          ${s.billed_cents ? `<tfoot><tr><td colspan="2">Paid so far</td><td class="num">${usd(s.paid_cents)} of ${usd(s.billed_cents)}</td><td></td></tr></tfoot>` : ""}</table>` : "";
      el.innerHTML = `<div class="case-story-top">${stage}${elig ? `<span class="case-story-elig ${elig[0]}">${esc(elig[1])}</span>` : ""}${progress}</div>
        <p class="case-story-lead">${esc(s.what || (s.story || [])[0] || "")}</p>
        ${s.outcome?.name ? `<p class="case-outcome"><span class="case-callout-label">Outcome</span>${s.outcome.group ? ` <span class="chip">${esc(s.outcome.group)}</span>` : ""} <b>${esc(s.outcome.name)}</b>${s.outcome.definition ? ` — ${esc(s.outcome.definition)}` : ""}${!s.outcome.recorded && !s.outcome.name.startsWith("TBD") ? ' <span class="muted">(from the case; not recorded yet)</span>' : ""}</p>` : ""}
        ${box}
        ${fees}`;
      // A decided or closed case has no deadlines running: its countdowns would only mislead.
      if (s.decided || s.closed) document.querySelector(".case-head .case-clocks")?.remove();
    } catch (e) { el.innerHTML = `<p class="muted">The summary could not be loaded (${esc(e.message)}).</p>`; }
  }

  // The More menu: occasional actions, grouped, each with an icon and a line saying what it does.
  // acts: [label, run, {group, hint, icon}] — the third part is optional (ungrouped, no hint).
  const MORE_ICON = {
    assign: '<path d="M12 12a4 4 0 1 0 0-8 4 4 0 0 0 0 8Z"/><path d="M4 20a8 8 0 0 1 16 0"/>',
    review: '<circle cx="11" cy="11" r="6"/><path d="m20 20-4.5-4.5"/>',
    escalate: '<path d="M5 21V4"/><path d="M5 4h11l-2 4 2 4H5"/>',
    link: '<path d="M10 14a4 4 0 0 0 5.7 0l3-3a4 4 0 0 0-5.7-5.7l-1 1"/><path d="M14 10a4 4 0 0 0-5.7 0l-3 3a4 4 0 0 0 5.7 5.7l1-1"/>',
    withdraw: '<path d="M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4"/><path d="m16 17 5-5-5-5"/><path d="M21 12H9"/>',
    inbox: '<path d="M22 12h-6l-2 3h-4l-2-3H2"/><path d="M5.5 5h13l3.5 7v6a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2v-6Z"/>',
    phone: '<path d="M22 16.9v3a2 2 0 0 1-2.2 2 19.8 19.8 0 0 1-8.6-3.1 19.5 19.5 0 0 1-6-6A19.8 19.8 0 0 1 2.1 4.2 2 2 0 0 1 4.1 2h3a2 2 0 0 1 2 1.7c.1 1 .4 1.9.7 2.8a2 2 0 0 1-.5 2.1L8 9.9a16 16 0 0 0 6 6l1.3-1.3a2 2 0 0 1 2.1-.5c.9.3 1.8.6 2.8.7a2 2 0 0 1 1.7 2Z"/>',
    money: '<path d="M12 2v20"/><path d="M17 5H9.5a3.5 3.5 0 0 0 0 7h5a3.5 3.5 0 0 1 0 7H6"/>',
    transfer: '<path d="M7 17h14"/><path d="m17 13 4 4-4 4"/><path d="M17 7H3"/><path d="m7 3-4 4 4 4"/>',
    letter: '<path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8Z"/><path d="M14 2v6h6"/><path d="M8 13h8M8 17h5"/>',
    dot: '<circle cx="12" cy="12" r="3"/>',
  };
  const moreIcon = (k) => `<svg class="case-more-ico" viewBox="0 0 24 24" aria-hidden="true">${MORE_ICON[k] || MORE_ICON.dot}</svg>`;
  function moreMenu(acts) {
    if (!acts.length) return "";
    const groups = [];
    acts.forEach((a, i) => {
      const meta = a[2] || {};
      const name = meta.group || "";
      let g = groups.find((x) => x.name === name);
      if (!g) groups.push(g = { name, items: [] });
      g.items.push({ i, label: a[0], hint: meta.hint || "", icon: meta.icon || "dot" });
    });
    // The same order for everyone, whichever actions their role has.
    const ORDER = ["Case", "Record what happened", "Money", "Federal IDR"];
    const rank = (n) => (ORDER.includes(n) ? ORDER.indexOf(n) : ORDER.length);
    groups.sort((a, b) => rank(a.name) - rank(b.name));
    const body = groups.map((g) => `<div class="case-more-group" role="group"${g.name ? ` aria-label="${esc(g.name)}"` : ""}>
        ${g.name ? `<div class="case-more-head">${esc(g.name)}</div>` : ""}
        ${g.items.map((it) => `<button type="button" role="menuitem" data-act="${it.i}">${moreIcon(it.icon)}
          <span class="case-more-text"><span class="case-more-label">${esc(it.label)}</span>${it.hint ? `<span class="case-more-hint">${esc(it.hint)}</span>` : ""}</span></button>`).join("")}
      </div>`).join("");
    return `<details class="case-more"><summary class="button" aria-haspopup="menu">More <span class="case-more-caret" aria-hidden="true">▾</span></summary>
      <div class="case-more-menu" role="menu">${body}</div></details>`;
  }

  // ---- next step -------------------------------------------------------------------------------------------
  // note: shown instead of the button (and of "waiting on") when the step can't be taken at all -- the case's
  // workflow has ended.
  function nextStep(steps, next, buttonLabel, note, doc) {
    const box = document.getElementById("case-next");
    if (!box) return;
    const total = steps.length, done = steps.filter((x) => x.state === "done" || x.state === "skipped").length;
    const bar = `<div class="case-progress" role="progressbar" aria-valuemin="0" aria-valuemax="${total}" aria-valuenow="${done}" aria-label="${done} of ${total} steps done"><span style="width:${total ? Math.round(100 * done / total) : 0}%"></span></div>`;
    if (!next) {
      box.innerHTML = `<div class="case-next-body"><div><span class="case-next-label">All steps done</span>
        <span class="muted">Nothing further is due on this case.</span></div></div>${bar}`;
      return;
    }
    // The task to do now is the title; the office document's step it belongs to (one step can hold several
    // tasks, by different roles) is the small heading above it, with its countdown.
    const sameStep = doc && doc.title.trim().toLowerCase() === next.label.trim().toLowerCase();
    box.innerHTML = `<div class="case-next-body">
        <div>${doc ? `<span class="case-next-label">${esc(doc.heading)}${sameStep ? "" : ` · ${esc(doc.title)}`}</span>
          <b class="case-next-title">${esc(next.label)}</b> <span class="chip">${esc(next.owner)}</span> ${doc.clock || ""}`
          : `<span class="case-next-label">Next step · ${done + 1} of ${total}</span>
          <b class="case-next-title">${esc(next.label)}</b> <span class="chip">${esc(next.owner)}</span>`}
          ${next.hint ? `<div class="muted">${esc(next.hint)}</div>` : ""}</div>
        <div class="case-next-act">${note ? `<span class="case-next-note">${esc(note)}</span>` : buttonLabel
          ? `<button type="button" class="primary" onclick="Views.wfAct('${esc(next.key)}')">${esc(buttonLabel)}</button>`
          : `<span class="muted">Waiting on the ${esc(next.owner)}</span>`}
          <a href="javascript:void(0)" onclick="CaseLayout.showSteps()">All steps</a></div>
      </div>${bar}`;
  }
  function showSteps() {
    const el = document.getElementById("wf-steps");
    if (el) { reveal(el); el.classList.add("wf-open"); const d = el.querySelector("details.wf-all"); if (d) d.open = true; el.scrollIntoView({ behavior: "smooth", block: "start" }); }
  }

  // ---- documents -------------------------------------------------------------------------------------------
  const FOLDERS = ["GENERAL", "INTAKE", "EVIDENCE", "CORRESPONDENCE", "OFFERS", "DETERMINATION", "INVOICES", "PARTY_UPLOADS"];
  const folderName = (f) => sentence(f || "GENERAL");
  // Who sent a document, at a glance (2026-11-26): the kind of party as a chip, then the name.
  const WHO_KIND = { "health-plan": "Health plan", tpa: "TPA", provider: "Provider", party: "Party", filer: "Provider (filing form)",
    respondent: "Responding party", sharebox: "Secure upload link", requested: "Secure upload link", auto: "System" };
  function who(by) {
    const b = String(by || "");
    if (!b) return "—";
    const chip = (k, cls) => `<span class="chip who-${cls}">${esc(k)}</span>`;
    if (b.startsWith("lettergen:")) return `${chip("Generated letter", "gen")} <span class="muted">for ${esc(b.slice(10))}</span>`;
    if (UUID.test(b)) return chip("Staff", "staff");
    const m = b.match(/^([a-z-]+):(.*)$/);
    if (m && WHO_KIND[m[1]]) return `${chip(WHO_KIND[m[1]], m[1])}${m[2] ? ` ${esc(m[2])}` : ""}`;
    if (WHO_KIND[b]) return chip(WHO_KIND[b], b);
    return `${chip("Staff", "staff")} ${esc(b)}`;
  }
  // Which side sent a document, from the server's "from" (TPA, HEALTH_PLAN, PROVIDER, OFFICE). When it can't be
  // told (an e-mail or secure link from someone outside the case) the uploader tag says what is known.
  const FROM = { TPA: ["TPA", "tpa"], HEALTH_PLAN: ["Health plan", "health-plan"], PROVIDER: ["Provider", "provider"] };
  function fromCell(d) {
    const b = String(d.uploaded_by || ""), f = d.from || "";
    const rest = b.includes(":") ? b.slice(b.indexOf(":") + 1) : (UUID.test(b) || ["system", "auto"].includes(b) ? "" : b);
    const detail = rest && !UUID.test(rest) && !b.startsWith("lettergen:") && !b.startsWith("sharebox:") ? `<div class="muted">${esc(rest)}</div>` : "";
    if (f === "OFFICE") return `<span class="chip who-staff">${esc(window.APP_BRAND || "Review office")}</span>${detail}`;
    if (FROM[f]) return `<span class="chip who-${FROM[f][1]}">${FROM[f][0]}</span>${detail}`;
    return who(b);
  }
  const size = (n) => (n > 1048576 ? (n / 1048576).toFixed(1) + " MB" : Math.max(1, Math.round(n / 1024)) + " KB");
  function documents(id, docs) {
    const mayMove = Auth.can("CASE_MANAGER", "FEDERAL_ADMIN", "PLATFORM_ADMIN");
    const mayVersion = Auth.can("CASE_MANAGER", "PM", "ATTORNEY", "CODER", "NURSE_PHYSICIAN", "QA", "FINANCE", "TENANT_ADMIN", "FEDERAL_ADMIN", "PLATFORM_ADMIN");
    const mayShare = mayVersion;
    // Who may clear an analysis's findings (doc_review.go docReviewRoles), here on the case as on the Doc review page.
    const mayAck = Auth.can("CASE_MANAGER", "ARBITRATOR", "CODER", "NURSE_PHYSICIAN", "DOCTOR", "FEDERAL_ADMIN", "PLATFORM_ADMIN", "PM", "TENANT_ADMIN");
    const toCheck = docs.filter((d) => d.analysis_status === "ANALYZED_WITH_FINDINGS" && !d.sealed).length; // sharing by secure link sits with the documents, not only under Letters & email
    const byFolder = {};
    docs.forEach((d) => { (byFolder[d.folder || "GENERAL"] = byFolder[d.folder || "GENERAL"] || []).push(d); });
    const analysis = (d) => {
      if (d.sealed) return `<span class="muted">sealed</span>`;
      if (String(d.uploaded_by || "").startsWith("lettergen:")) return `<span class="muted">Generated letter</span>`;
      if (!d.analysis_status) return `<span class="muted">—</span>`;
      if (/^ANALYZED/.test(d.analysis_status)) return `<span class="doc-type">${esc(sentence(d.doc_type || "read"))}</span>${d.analysis_status !== "ANALYZED" ? ` <span class="badge warn" title="Some values need checking">check</span>${mayAck ? ` <button type="button" class="mini" data-ack="${d.doc_id}" title="You checked what was read from it: clears the suggestion to review it" onclick="Views.docAckCase('${id}','${d.doc_id}',this)">Mark reviewed</button>` : ""}` : ""}`;
      return `<span class="muted">${esc(sentence(d.analysis_status))}</span>`;
    };
    const rows = (items) => items.map((d) => `<tr>
      <td><a href="javascript:void(0)" onclick="Views.previewCaseDoc('${id}','${d.doc_id}', this.dataset.name)" data-name="${esc(d.filename || "")}" class="doc-name" title="View it here">${d.sealed ? "🔒 " : ""}${esc(d.filename || d.doc_id.slice(0, 8) + "…")}</a>${(d.version || 1) > 1 ? ` <span class="badge">v${d.version}</span>` : ""}
        <div class="muted">${esc((d.content_type || "").split("/").pop().toUpperCase())} · ${size(d.size_bytes || 0)}${d.scan_status && d.scan_status !== "CLEAN" ? ` · <span class="badge warn">${esc(sentence(d.scan_status))}</span>` : ""}</div></td>
      <td>${fromCell(d)}</td>
      <td>${fmtDate(d.uploaded_at)}</td>
      <td>${analysis(d)}</td>
      <td class="doc-acts"><a href="javascript:void(0)" onclick="Views.downloadDoc('${id}','${d.doc_id}')">Download</a>
        ${mayShare && !d.sealed ? ` · <a href="javascript:void(0)" onclick="Views.shareDocs('${id}','${d.doc_id}')">Share</a>` : ""}
        ${(d.version || 1) > 1 ? ` · <a href="javascript:void(0)" onclick="ShareViews.versions('${id}','${d.doc_id}')">Versions</a>` : ""}
        ${mayVersion && !d.sealed && !String(d.uploaded_by || "").startsWith("lettergen:") ? ` · <label class="linkish" style="cursor:pointer;color:var(--link,#2563eb)">New version<input type="file" hidden onchange="ShareViews.newVersion('${id}','${d.doc_id}',this)"></label>` : ""}
        ${!d.sealed && !String(d.uploaded_by || "").startsWith("lettergen:") ? ` · <a href="javascript:void(0)" onclick="Views.showAnalysis('${id}','${d.doc_id}')">What was read</a>` : ""}
        ${/\.(txt|835|edi|x12)$/i.test(d.filename || "") ? ` · <a href="javascript:void(0)" onclick="Views.era835Fn('${id}','${d.doc_id}')">835 → table</a>` : ""}
        ${mayMove ? `<select class="mini" aria-label="Move to folder" onchange="Views.moveDoc('${id}','${d.doc_id}',this.value,this)"><option value="">Move…</option>
          ${FOLDERS.filter((f) => f !== (d.folder || "GENERAL")).map((f) => `<option value="${f}">${folderName(f)}</option>`).join("")}</select>` : ""}</td></tr>`).join("");
    return `<section class="case-card" id="case-docs">
      <div class="case-card-head"><h3>Documents <span class="muted">${docs.length || ""}</span></h3>
        <div class="actions">${docs.length ? `<button type="button" class="mini" onclick="Views.downloadZip('${id}')">Download all (zip)</button>` : ""}
          ${mayShare && docs.length ? `<button type="button" class="mini" onclick="Views.shareDocs('${id}')">Share by secure link…</button>` : ""}
          ${mayAck && toCheck > 1 ? `<button type="button" class="mini" data-ack-all onclick="Views.docAckAll('${id}', this)">Mark all ${toCheck} checked documents reviewed</button>` : ""}
          <button type="button" class="mini primary" onclick="CaseLayout.toggleUpload()">Upload a document</button></div></div>
      ${mayShare ? `<div id="case-share-out"></div>` : ""}
      <form id="up" class="upload case-upload" hidden>
        <input type="file" name="file" required aria-label="Choose file" />
        <label>Folder <select name="folder">${FOLDERS.map((f) => `<option value="${f}">${folderName(f)}</option>`).join("")}</select></label>
        <label><input type="checkbox" name="sealed" /> Sealed — encrypted, hidden until lawful reveal</label>
        <button>Upload</button></form>
      ${docs.length ? Object.entries(byFolder).map(([folder, items]) => `<details class="doc-folder-sec" open><summary>${esc(folderName(folder))} <span class="muted">${items.length}</span></summary>
        <table class="doc-table" data-nosearch><thead><tr><th>Document</th><th>From</th><th>Added</th><th>Recognised as</th><th></th></tr></thead><tbody>${rows(items)}</tbody></table></details>`).join("")
        : `<p class="muted">No documents yet.</p>`}
      ${mayShare && docs.length ? `<details class="doc-folder-sec" id="case-share-sec" ontoggle="this.open && ShareViews.linksBox('${id}', document.getElementById('case-share-list'))"><summary>Shared by secure link</summary><div id="case-share-list"></div></details>` : ""}
    </section>`;
  }
  function toggleUpload() {
    const f = document.getElementById("up");
    if (f) { f.hidden = !f.hidden; if (!f.hidden) f.querySelector("input[type=file]").focus(); }
  }

  // ---- activity --------------------------------------------------------------------------------------------
  function timeline(activities) {
    if (!activities.length) return `<section class="case-card"><h3>Activity</h3><p class="muted">Nothing has happened on this case yet.</p></section>`;
    const SHOW = 20;
    const row = (a, i) => `<li class="${i >= SHOW ? "tl-more" : ""}"${i >= SHOW ? " hidden" : ""}><span class="tl-type">${esc(sentence(a.type))}</span>
      <span class="tl-body">${esc(a.body)}</span><time class="muted">${fmtDate(a.at)}</time></li>`;
    return `<section class="case-card" id="case-activity"><h3>Activity <span class="muted">${activities.length}</span></h3>
      <ol class="timeline">${activities.map(row).join("")}</ol>
      ${activities.length > SHOW ? `<button type="button" class="mini" onclick="this.previousElementSibling.querySelectorAll('.tl-more').forEach((x) => x.hidden = false); this.remove()">Show all ${activities.length}</button>` : ""}
    </section>`;
  }

  // ---- tabs ------------------------------------------------------------------------------------------------
  function current(id) {
    try { const v = JSON.parse(sessionStorage.getItem(TAB_KEY) || "{}"); return v[id] || "overview"; } catch { return "overview"; }
  }
  function remember(id, tab) {
    try { const v = JSON.parse(sessionStorage.getItem(TAB_KEY) || "{}"); v[id] = tab; sessionStorage.setItem(TAB_KEY, JSON.stringify(v)); } catch { /* private window */ }
  }
  function tabs(id, P, opts) {
    const want = current(id);
    const shown = TABS.filter(([k]) => k !== "billing" || opts.billing || opts.programmed);
    const active = shown.some(([k]) => k === want) ? want : "overview";
    return `<nav class="case-tabs" role="tablist" data-case="${esc(id)}">${shown.map(([k, label]) =>
      `<button type="button" role="tab" data-tab-btn="${k}" aria-selected="${k === active}">${esc(label)}<span class="tab-count" data-count="${k}"></span></button>`).join("")}</nav>
      ${shown.map(([k]) => `<div class="case-pane" role="tabpanel" data-pane="${k}"${k === active ? "" : " hidden"}>${P[k] || ""}</div>`).join("")}`;
  }
  function select(tab) {
    const nav = document.querySelector(".case-tabs");
    if (!nav || !nav.querySelector(`[data-tab-btn="${tab}"]`)) return;
    nav.querySelectorAll("[data-tab-btn]").forEach((b) => b.setAttribute("aria-selected", String(b.dataset.tabBtn === tab)));
    document.querySelectorAll(".case-pane").forEach((p) => { p.hidden = p.dataset.pane !== tab; });
    remember(nav.dataset.case, tab);
  }
  function reveal(el) {
    const pane = el.closest(".case-pane");
    if (pane) select(pane.dataset.pane);
  }
  // The program's sections, rendered off-page, each moved into its tab (order kept).
  function distribute(holder) {
    // Program sections go before what the page already had in each tab, in their own order.
    const firsts = {};
    document.querySelectorAll(".case-pane").forEach((p) => { firsts[p.dataset.pane] = p.firstElementChild; });
    [...holder.children].forEach((el) => {
      const tab = el.dataset.tab || "review";
      const pane = document.querySelector(`.case-pane[data-pane="${tab}"]`) || document.querySelector('.case-pane[data-pane="review"]');
      if (!pane) return;
      if (tab === "overview") {
        const anchor = document.getElementById("case-overview-prog");
        anchor ? anchor.appendChild(el) : pane.prepend(el);
      } else if (tab === "review") {
        const first = pane.querySelector("#case-copilot, #case-checklist");
        first ? pane.insertBefore(el, first) : pane.appendChild(el);
      } else if (tab === "activity") {
        pane.appendChild(el);
      } else {
        const anchor = firsts[pane.dataset.pane];
        anchor && anchor.parentNode === pane ? pane.insertBefore(el, anchor) : pane.appendChild(el);
      }
    });
    markTabs();
  }
  // The tab holding the section of this person's current step gets a dot.
  function markTabs() {
    document.querySelectorAll(".case-pane").forEach((p) => {
      const open = [...p.querySelectorAll("[data-wf]")].some((el) => !el.classList.contains("wf-locked"));
      const c = document.querySelector(`[data-count="${p.dataset.pane}"]`);
      if (c) { c.textContent = open ? "•" : ""; c.title = open ? "Your current step is here" : ""; }
    });
  }
  function bind() {
    const nav = document.querySelector(".case-tabs");
    nav?.addEventListener("click", (ev) => { const b = ev.target.closest("[data-tab-btn]"); if (b) select(b.dataset.tabBtn); });
    // The More menu closes when a choice is made or the click is elsewhere.
    const more = document.querySelector(".case-more");
    if (more) {
      const items = () => [...more.querySelectorAll("[data-act]")];
      more.addEventListener("click", (ev) => { if (ev.target.closest("[data-act]")) more.open = false; });
      document.addEventListener("click", (ev) => { if (!more.contains(ev.target)) more.open = false; }, { capture: true });
      // Opening it puts the first action under the keyboard; arrows move, Esc closes and returns to the button.
      more.addEventListener("toggle", () => { if (more.open) setTimeout(() => items()[0]?.focus(), 0); });
      more.addEventListener("keydown", (ev) => {
        const list = items(), at = list.indexOf(document.activeElement);
        if (ev.key === "Escape" && more.open) { ev.preventDefault(); more.open = false; more.querySelector("summary").focus(); }
        else if ((ev.key === "ArrowDown" || ev.key === "ArrowUp") && more.open && list.length) {
          ev.preventDefault();
          const n = ev.key === "ArrowDown" ? (at + 1) % list.length : (at - 1 + list.length) % list.length;
          list[n].focus();
        } else if ((ev.key === "Home" || ev.key === "End") && more.open && list.length) {
          ev.preventDefault(); list[ev.key === "Home" ? 0 : list.length - 1].focus();
        }
      });
    }
  }

  return { header, filedWithChip, story, moreMenu, nextStep, showSteps, documents, toggleUpload, timeline, tabs, select, reveal, distribute, markTabs, bind, who };
})();
