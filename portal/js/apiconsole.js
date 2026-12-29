// Try it, Swagger-style: an Authorize button in the header, and a "Try it" button on every request in the reference that
// opens a form, a Run button and the answer right under that request (2026-12-29).
// The key's secret goes only to the sign-in service, from this browser, and is not kept. The token stays for this tab
// (sessionStorage) until it runs out.
(function () {
  "use strict";
  var spec = null, byId = {}, token = sessionStorage.getItem("idre.try.token") || "", tokenExp = Number(sessionStorage.getItem("idre.try.exp") || 0);
  var PROD = /idre-prod/.test(location.hostname);
  var $ = function (id) { return document.getElementById(id); };
  var el = function (tag, attrs, html) {
    var e = document.createElement(tag);
    Object.keys(attrs || {}).forEach(function (k) { if (k === "class") e.className = attrs[k]; else e.setAttribute(k, attrs[k]); });
    if (html != null) e.innerHTML = html;
    return e;
  };
  var esc = function (s) { return String(s == null ? "" : s).replace(/[&<>"']/g, function (c) { return { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]; }); };
  var shellVar = function (n) { return "$" + n.replace(/([a-z0-9])([A-Z])/g, "$1_$2").toUpperCase(); };

  function tokenURL() {
    var k = spec && spec.components && spec.components.securitySchemes && spec.components.securitySchemes.apiKey;
    return k && k.flows && k.flows.clientCredentials && k.flows.clientCredentials.tokenUrl;
  }

  // ---- Authorize ----
  function setToken(t, expiresIn, note) {
    token = t || ""; tokenExp = token && expiresIn ? Date.now() + expiresIn * 1000 : 0;
    if (token) { sessionStorage.setItem("idre.try.token", token); sessionStorage.setItem("idre.try.exp", String(tokenExp)); }
    else { sessionStorage.removeItem("idre.try.token"); sessionStorage.removeItem("idre.try.exp"); }
    $("try-token").value = token;
    $("try-token-state").textContent = note || (token ? "Authorized." : "Not authorized yet.");
    authLabel();
  }
  function authLabel() {
    var b = $("auth-btn"); if (!b) return;
    if (token && tokenExp && Date.now() > tokenExp) { b.textContent = "Authorize (token ran out)"; b.classList.remove("on"); return; }
    if (token) {
      var mins = tokenExp ? Math.max(0, Math.round((tokenExp - Date.now()) / 60000)) : null;
      b.textContent = "Authorized" + (mins != null ? " · " + mins + " min left" : ""); b.classList.add("on");
    } else { b.textContent = "Authorize"; b.classList.remove("on"); }
  }
  function openAuth() {
    var d = $("auth-dialog");
    $("try-token-url").textContent = tokenURL() || "";
    if (typeof d.showModal === "function") { if (!d.open) d.showModal(); } else d.setAttribute("open", "");
    $("try-client-id").focus();
  }
  function getToken(e) {
    e.preventDefault();
    var id = $("try-client-id").value.trim(), secret = $("try-client-secret").value;
    if (!id || !secret) { $("try-token-state").textContent = "Enter the key's client id and secret."; return; }
    $("try-token-state").textContent = "Getting a token…";
    fetch(tokenURL(), { method: "POST", body: new URLSearchParams({ grant_type: "client_credentials", client_id: id, client_secret: secret }) })
      .then(function (r) { return r.json().then(function (j) { return { ok: r.ok, j: j }; }); })
      .then(function (x) {
        $("try-client-secret").value = "";
        if (!x.ok || !x.j.access_token) { setToken("", 0, "The sign-in service refused the key: " + (x.j.error_description || x.j.error || "check the id and secret") + "."); return; }
        setToken(x.j.access_token, x.j.expires_in || 300, "Authorized for " + Math.round((x.j.expires_in || 300) / 60) + " minutes. Authorize again when requests answer 401.");
        setTimeout(function () { $("auth-dialog").close(); }, 700);
      })
      .catch(function () {
        $("try-client-secret").value = "";
        setToken("", 0, "This browser couldn't reach the sign-in service with this key. Run the token command from \"2. Get a token\" in a terminal and paste the access_token below.");
      });
  }

  // ---- The reference's requests ----
  function load(doc) {
    return fetch("/api/public/docs/" + doc + ".json").then(function (r) { return r.json(); }).then(function (s) {
      spec = s; byId = {};
      Object.keys(s.paths).forEach(function (p) {
        Object.keys(s.paths[p]).forEach(function (m) { var o = s.paths[p][m]; if (o.operationId) byId[o.operationId] = { path: p, method: m.toUpperCase(), op: o }; });
      });
      decorate();
    });
  }
  function bodyKind(o) {
    var c = o.op.requestBody && o.op.requestBody.content;
    if (!c) return "";
    return c["multipart/form-data"] ? "multipart" : "json";
  }

  // A "Try it" button under each request's heading in the reference.
  function decorate() {
    if (!spec) return;
    document.querySelectorAll('#redoc [data-section-id^="operation/"]').forEach(function (sec) {
      if (sec.dataset.tryit) return;
      var id = sec.getAttribute("data-section-id").slice("operation/".length), o = byId[id];
      var h = sec.querySelector("h2");
      if (!o || !h) return;
      sec.dataset.tryit = "1";
      var bar = el("div", { class: "tr-bar" });
      var btn = el("button", { type: "button", class: "tr-open", "aria-expanded": "false" }, "Try it");
      bar.appendChild(btn);
      h.parentNode.insertBefore(bar, h.nextSibling);
      var panel = null;
      btn.addEventListener("click", function () {
        if (!panel) { panel = runner(o); bar.parentNode.insertBefore(panel, bar.nextSibling); }
        var open = panel.hidden;
        panel.hidden = !open; btn.setAttribute("aria-expanded", String(open)); btn.textContent = open ? "Close" : "Try it";
        if (open) { var f = panel.querySelector("input,textarea,select,button.tr-run"); if (f) f.focus(); }
      });
    });
  }

  // One request's form, Run button and answer.
  function runner(o) {
    var root = el("form", { class: "tr-panel", novalidate: "" });
    var q = function (s) { return root.querySelector(s); }, qa = function (s) { return root.querySelectorAll(s); };
    var ids = (o.path.match(/\{[^}]+\}/g) || []).map(function (x) { return x.slice(1, -1); });
    var query = (o.op.parameters || []).filter(function (p) { return p.in === "query"; });
    var html = "";
    if (ids.length || query.length) {
      html += '<h4>Parameters</h4><div class="tr-grid">';
      ids.forEach(function (n) {
        html += '<label>' + esc(n) + ' <span class="tr-req">required</span><input data-path="' + esc(n) + '" value="' + (n === "tenant" ? "fl" : "") + '" spellcheck="false" /></label>';
      });
      query.forEach(function (p) {
        var en = p.schema && p.schema.enum;
        html += '<label>' + esc(p.name) + (p.required ? ' <span class="tr-req">required</span>' : ' <span class="tr-muted">optional</span>') +
          (en ? '<select data-query="' + esc(p.name) + '"><option value=""></option>' + en.map(function (v) { return "<option>" + esc(v) + "</option>"; }).join("") + "</select>"
              : '<input data-query="' + esc(p.name) + '" placeholder="' + esc(p.description || "") + '" spellcheck="false" />') + "</label>";
      });
      html += "</div>";
    }
    var kind = bodyKind(o);
    if (kind === "json") {
      var ex = o.op.requestBody.content["application/json"].example, txt = JSON.stringify(ex == null ? {} : ex, null, 2);
      html += '<h4>Request body</h4><textarea class="tr-body" rows="' + Math.min(18, Math.max(4, txt.split("\n").length + 1)) + '" spellcheck="false" aria-label="Request body (JSON)">' + esc(txt) + "</textarea>";
    } else if (kind === "multipart") {
      var props = (o.op.requestBody.content["multipart/form-data"].schema || {}).properties || {};
      html += '<h4>Form fields</h4><div class="tr-grid">' + Object.keys(props).map(function (k) {
        var pr = props[k], label = '<label>' + esc(k) + (pr.description ? ' <span class="tr-muted">' + esc(pr.description) + "</span>" : "");
        if (pr.format === "binary") return label + '<input type="file" data-file="' + esc(k) + '" /></label>';
        if (pr.enum) return label + '<select data-field="' + esc(k) + '">' + pr.enum.map(function (v) { return "<option>" + esc(v) + "</option>"; }).join("") + "</select></label>";
        return label + '<input data-field="' + esc(k) + '" /></label>';
      }).join("") + "</div>";
    }
    html += '<h4>curl</h4><pre class="tr-curl"></pre>' +
      '<div class="tr-actions"><button type="submit" class="tr-run">Run</button><button type="button" class="tr-plain tr-copy">Copy curl</button><button type="button" class="tr-plain tr-clear" hidden>Clear answer</button>' +
      '<span class="tr-note" role="status"></span></div>' +
      '<div class="tr-out" hidden aria-live="polite"><h4>Answer <span class="tr-st"></span> <span class="tr-muted tr-meta"></span></h4>' +
      '<pre class="tr-result"></pre><div class="tr-file"></div><details class="tr-hdrs"><summary>Response headers</summary><pre></pre></details></div>';
    root.innerHTML = html;
    root.hidden = true;

    function url(forCurl) {
      var p = o.path.replace(/\{([^}]+)\}/g, function (_, n) {
        var v = (q('[data-path="' + n + '"]') || {}).value || "";
        return v ? encodeURIComponent(v) : (forCurl ? shellVar(n) : "");
      });
      var qs = [];
      qa("[data-query]").forEach(function (e) { if (e.value) qs.push(encodeURIComponent(e.dataset.query) + "=" + encodeURIComponent(e.value)); });
      return location.origin + p + (qs.length ? "?" + qs.join("&") : "");
    }
    function curl() {
      var lines = ["curl" + (o.method !== "GET" ? " -X " + o.method : "") + ' "' + url(true) + '"', '-H "Authorization: Bearer $TOKEN"'];
      if (kind === "json") { lines.push('-H "Content-Type: application/json"'); lines.push("-d '" + ((q(".tr-body") || {}).value || "{}").replace(/'/g, "'\\''") + "'"); }
      if (kind === "multipart") {
        qa("[data-file]").forEach(function (e) { lines.push('-F "' + e.dataset.file + "=@" + (e.files[0] ? e.files[0].name : "document.pdf") + '"'); });
        qa("[data-field]").forEach(function (e) { if (e.value) lines.push('-F "' + e.dataset.field + "=" + e.value.replace(/"/g, '\\"') + '"'); });
      }
      q(".tr-curl").textContent = lines.join(" \\\n  ");
    }
    function note(t) { q(".tr-note").textContent = t || ""; }
    function show(status, text, meta, headers, fileURL) {
      q(".tr-out").hidden = false; q(".tr-clear").hidden = false;
      var st = q(".tr-st");
      st.textContent = status ? String(status) : "…"; st.className = "tr-st " + (status >= 200 && status < 300 ? "ok" : status ? "bad" : "");
      q(".tr-meta").textContent = meta || "";
      q(".tr-result").textContent = text;
      q(".tr-file").innerHTML = fileURL ? '<a href="' + fileURL + '" download="answer">Download the file</a>' : "";
      q(".tr-hdrs").hidden = !headers; q(".tr-hdrs pre").textContent = headers || "";
    }
    root.addEventListener("input", curl);
    root.addEventListener("change", curl);
    q(".tr-copy").addEventListener("click", function () {
      var b = this;
      navigator.clipboard.writeText(q(".tr-curl").textContent).then(function () { b.textContent = "Copied"; setTimeout(function () { b.textContent = "Copy curl"; }, 1500); });
    });
    q(".tr-clear").addEventListener("click", function () { q(".tr-out").hidden = true; this.hidden = true; note(""); });
    root.addEventListener("submit", function (e) {
      e.preventDefault(); note("");
      if (!token || (tokenExp && Date.now() > tokenExp)) { note(token ? "Your token ran out. Authorize again." : "Authorize first."); openAuth(); return; }
      var missing = [].filter.call(qa("[data-path]"), function (x) { return !x.value.trim(); }).map(function (x) { return x.dataset.path; });
      if (missing.length) { note("Fill in " + missing.join(", ") + "."); q('[data-path="' + missing[0] + '"]').focus(); return; }
      var init = { method: o.method, headers: { Authorization: "Bearer " + token } };
      if (kind === "json") {
        var raw = q(".tr-body").value;
        try { JSON.parse(raw || "{}"); } catch (err) { note("The body isn't valid JSON: " + err.message); return; }
        init.headers["Content-Type"] = "application/json"; init.body = raw || "{}";
      } else if (kind === "multipart") {
        var fd = new FormData();
        qa("[data-file]").forEach(function (x) { if (x.files[0]) fd.append(x.dataset.file, x.files[0]); });
        qa("[data-field]").forEach(function (x) { if (x.value) fd.append(x.dataset.field, x.value); });
        init.body = fd;
      }
      if (o.method !== "GET" && PROD && !window.confirm("This is the production site: " + o.method + " changes real records. Run it?")) return;
      var run = q(".tr-run"), t0 = performance.now();
      run.disabled = true; run.textContent = "Running…"; show(0, "Running…", "");
      fetch(url(false), init).then(function (r) {
        var ms = Math.round(performance.now() - t0), ct = r.headers.get("content-type") || "", hdrs = [];
        r.headers.forEach(function (v, k) { hdrs.push(k + ": " + v); });
        var rl = r.headers.get("X-RateLimit-Remaining"), meta = ms + " ms" + (rl ? " · " + rl + " requests left this minute" : "");
        var hint = r.status === 401 ? "\n\nThe token is missing or ran out: use Authorize at the top of the page." : "";
        if (/json/.test(ct)) return r.text().then(function (t) { var out = t; try { out = JSON.stringify(JSON.parse(t), null, 2); } catch (_) {} show(r.status, out + hint, meta, hdrs.join("\n")); });
        if (/text|csv/.test(ct) || !ct) return r.text().then(function (t) { show(r.status, (t || "(no body)") + hint, meta, hdrs.join("\n")); });
        return r.blob().then(function (b) { show(r.status, "A file (" + ct + ", " + b.size + " bytes).", meta, hdrs.join("\n"), URL.createObjectURL(b)); });
      }).catch(function (err) { show(0, "The request didn't reach the server: " + err.message, ""); })
        .finally(function () { run.disabled = false; run.textContent = "Run"; });
    });
    curl();
    return root;
  }

  window.IdreTry = {
    load: load,
    init: function () {
      $("auth-btn").addEventListener("click", openAuth);
      $("try-key").addEventListener("submit", getToken);
      $("auth-close").addEventListener("click", function () { $("auth-dialog").close(); });
      $("try-token").addEventListener("change", function () { var v = this.value.trim(); setToken(v, v ? 300 : 0, v ? "Token pasted." : "Not authorized yet."); });
      $("try-forget").addEventListener("click", function () { setToken("", 0, "Token forgotten."); });
      $("try-token").value = token;
      $("try-token-state").textContent = token ? "Authorized earlier in this tab." : "Not authorized yet.";
      if (PROD) $("try-env").textContent = "Production: requests that change data (POST, PUT, PATCH, DELETE) change real records. You're asked before each one. Use the test site to experiment.";
      authLabel(); setInterval(authLabel, 30000);
      // Redoc draws (and redraws on a tab switch) after load: add the buttons as its requests appear.
      var pending = null;
      new MutationObserver(function () { clearTimeout(pending); pending = setTimeout(decorate, 150); }).observe($("redoc"), { childList: true, subtree: true });
    },
  };
})();
