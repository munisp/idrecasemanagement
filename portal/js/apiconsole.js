// Try it: run any documented request from the developer page (2026-12-29: "a place to run them to test").
// The key's secret goes only to the sign-in service, from this browser; it is never stored. The token lives in this
// page's memory (sessionStorage for the tab, so a reload keeps it until it expires).
(function () {
  "use strict";
  var spec = null, ops = [], token = sessionStorage.getItem("idre.try.token") || "";
  var $ = function (id) { return document.getElementById(id); };
  var esc = function (s) { return String(s == null ? "" : s).replace(/[&<>"']/g, function (c) { return { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]; }); };

  function tokenURL() {
    var k = spec && spec.components && spec.components.securitySchemes && spec.components.securitySchemes.apiKey;
    return k && k.flows && k.flows.clientCredentials && k.flows.clientCredentials.tokenUrl;
  }
  function setToken(t, note) {
    token = t || "";
    if (token) sessionStorage.setItem("idre.try.token", token); else sessionStorage.removeItem("idre.try.token");
    $("try-token").value = token;
    $("try-token-state").textContent = note || (token ? "Token ready." : "No token yet.");
    curl();
  }

  // The documented operations of the reference on screen, in its order.
  function load(doc) {
    $("try-op").innerHTML = "<option>Loading…</option>";
    return fetch("/api/public/docs/" + doc + ".json").then(function (r) { return r.json(); }).then(function (s) {
      spec = s; ops = [];
      Object.keys(s.paths).forEach(function (p) {
        Object.keys(s.paths[p]).forEach(function (m) { ops.push({ path: p, method: m.toUpperCase(), op: s.paths[p][m] }); });
      });
      var tags = (s.tags || []).map(function (t) { return t.name; });
      ops.sort(function (a, b) { return tags.indexOf(a.op.tags[0]) - tags.indexOf(b.op.tags[0]) || a.path.localeCompare(b.path); });
      var html = "", last = null;
      ops.forEach(function (o, i) {
        if (o.op.tags[0] !== last) { html += (last === null ? "" : "</optgroup>") + '<optgroup label="' + esc(o.op.tags[0]) + '">'; last = o.op.tags[0]; }
        html += '<option value="' + i + '">' + esc(o.method + " " + o.path.replace("/v1/tenants/{tenant}", "") + " — " + o.op.summary) + "</option>";
      });
      $("try-op").innerHTML = html + "</optgroup>";
      $("try-token-url").textContent = tokenURL() || "";
      pick(0);
    });
  }

  function current() { return ops[Number($("try-op").value)] || ops[0]; }
  function bodyKind(o) {
    var c = o.op.requestBody && o.op.requestBody.content;
    if (!c) return "";
    return c["multipart/form-data"] ? "multipart" : "json";
  }

  // The form for one operation: its path ids, its query, its body.
  function pick(i) {
    var o = ops[i];
    if (!o) return;
    $("try-op").value = String(i);
    var params = (o.op.parameters || []).filter(function (p) { return p.in === "path" || p.in === "query"; });
    var ids = (o.path.match(/\{[^}]+\}/g) || []).map(function (x) { return x.slice(1, -1); });
    var html = "";
    ids.forEach(function (n) {
      html += '<label>' + esc(n) + ' <span class="req">*</span><input data-path="' + esc(n) + '" value="' + (n === "tenant" ? "fl" : "") + '" placeholder="' + esc(n) + '" /></label>';
    });
    params.filter(function (p) { return p.in === "query"; }).forEach(function (p) {
      html += '<label>' + esc(p.name) + (p.required ? ' <span class="req">*</span>' : ' <span class="muted">(optional)</span>') +
        '<input data-query="' + esc(p.name) + '" placeholder="' + esc(p.description || "") + '" /></label>';
    });
    $("try-params").innerHTML = html || '<p class="muted">No ids or options.</p>';
    var kind = bodyKind(o), box = $("try-body-box");
    if (kind === "json") {
      var ex = o.op.requestBody.content["application/json"].example;
      box.innerHTML = '<label>Request body (JSON)<textarea id="try-body" rows="10" spellcheck="false">' + esc(JSON.stringify(ex == null ? {} : ex, null, 2)) + "</textarea></label>";
    } else if (kind === "multipart") {
      var props = (o.op.requestBody.content["multipart/form-data"].schema || {}).properties || {};
      box.innerHTML = Object.keys(props).map(function (k) {
        var bin = props[k].format === "binary";
        return '<label>' + esc(k) + (props[k].description ? ' <span class="muted">— ' + esc(props[k].description) + "</span>" : "") +
          (bin ? '<input type="file" data-file="' + esc(k) + '" />' : props[k].enum ?
            '<select data-field="' + esc(k) + '">' + props[k].enum.map(function (v) { return '<option>' + esc(v) + "</option>"; }).join("") + "</select>" :
            '<input data-field="' + esc(k) + '" />') + "</label>";
      }).join("") || '<p class="muted">No fields.</p>';
    } else {
      box.innerHTML = "";
    }
    $("try-desc").textContent = o.op.summary || "";
    $("try-out").hidden = true;
    curl();
  }

  function url(o, forCurl) {
    var p = o.path.replace(/\{([^}]+)\}/g, function (_, n) {
      var v = (document.querySelector('[data-path="' + n + '"]') || {}).value || "";
      return v ? encodeURIComponent(v) : (forCurl ? "$" + n.replace(/([a-z0-9])([A-Z])/g, "$1_$2").toUpperCase() : "");
    });
    var q = [];
    document.querySelectorAll("[data-query]").forEach(function (el) { if (el.value) q.push(encodeURIComponent(el.dataset.query) + "=" + encodeURIComponent(el.value)); });
    return location.origin + p + (q.length ? "?" + q.join("&") : "");
  }

  function curl() {
    var o = current();
    if (!o) return;
    var lines = ["curl" + (o.method !== "GET" ? " -X " + o.method : "") + ' "' + url(o, true) + '"', '-H "Authorization: Bearer $TOKEN"'];
    var kind = bodyKind(o);
    if (kind === "json") {
      lines.push('-H "Content-Type: application/json"');
      lines.push("-d '" + (($("try-body") || {}).value || "{}").replace(/'/g, "'\\''") + "'");
    } else if (kind === "multipart") {
      document.querySelectorAll("[data-file]").forEach(function (el) { lines.push('-F "' + el.dataset.file + "=@" + (el.files[0] ? el.files[0].name : "document.pdf") + '"'); });
      document.querySelectorAll("[data-field]").forEach(function (el) { lines.push('-F "' + el.dataset.field + "=" + el.value.replace(/"/g, '\\"') + '"'); });
    }
    $("try-curl").textContent = lines.join(" \\\n  ");
  }

  function getToken(e) {
    e.preventDefault();
    var id = $("try-client-id").value.trim(), secret = $("try-client-secret").value;
    if (!id || !secret) { $("try-token-state").textContent = "Enter the key's client id and secret."; return; }
    $("try-token-state").textContent = "Getting a token…";
    var form = new URLSearchParams({ grant_type: "client_credentials", client_id: id, client_secret: secret });
    fetch(tokenURL(), { method: "POST", body: form }).then(function (r) {
      return r.json().then(function (j) { return { ok: r.ok, j: j }; });
    }).then(function (x) {
      $("try-client-secret").value = "";
      if (!x.ok || !x.j.access_token) { setToken("", "The sign-in service refused the key: " + (x.j.error_description || x.j.error || "check the id and secret") + "."); return; }
      setToken(x.j.access_token, "Token ready — valid " + Math.round((x.j.expires_in || 300) / 60) + " minutes. Get a new one when calls answer 401.");
    }).catch(function () {
      setToken("", "This browser couldn't reach the sign-in service for this key (keys made before 29 December 2026 can't be used from a web page). " +
        "Run the token command from the introduction in a terminal and paste the access_token below, or make a new key.");
    });
  }

  function send(e) {
    e.preventDefault();
    var o = current();
    if (!token) { $("try-token-state").textContent = "Get a token first (step 1)."; return; }
    var missing = [].filter.call(document.querySelectorAll("[data-path]"), function (el) { return !el.value.trim(); }).map(function (el) { return el.dataset.path; });
    if (missing.length) { show(0, "Fill in " + missing.join(", ") + " first.", ""); return; }
    var init = { method: o.method, headers: { Authorization: "Bearer " + token } }, kind = bodyKind(o);
    if (kind === "json") {
      var raw = $("try-body").value;
      try { JSON.parse(raw || "{}"); } catch (err) { show(0, "The body isn't valid JSON: " + err.message, ""); return; }
      init.headers["Content-Type"] = "application/json"; init.body = raw || "{}";
    } else if (kind === "multipart") {
      var fd = new FormData();
      document.querySelectorAll("[data-file]").forEach(function (el) { if (el.files[0]) fd.append(el.dataset.file, el.files[0]); });
      document.querySelectorAll("[data-field]").forEach(function (el) { if (el.value) fd.append(el.dataset.field, el.value); });
      init.body = fd;
    }
    if (o.method !== "GET" && /idre-prod/.test(location.hostname) &&
        !window.confirm("This is the production site: " + o.method + " changes real data. Send it?")) return;
    var t0 = performance.now();
    $("try-send").disabled = true;
    show(0, "Sending…", ""); $("try-status").textContent = "Sending"; $("try-status").className = "st";
    fetch(url(o, false), init).then(function (r) {
      var ms = Math.round(performance.now() - t0), ct = r.headers.get("content-type") || "";
      var meta = ["X-RateLimit-Remaining", "Retry-After"].map(function (h) { return r.headers.get(h) ? h + ": " + r.headers.get(h) : ""; }).filter(Boolean).join(" · ");
      if (/json/.test(ct)) return r.json().then(function (j) { show(r.status, JSON.stringify(j, null, 2), ms + " ms" + (meta ? " · " + meta : "")); });
      if (/text|csv/.test(ct)) return r.text().then(function (t) { show(r.status, t, ms + " ms"); });
      return r.blob().then(function (b) {
        var a = URL.createObjectURL(b);
        show(r.status, "A file (" + (ct || "binary") + ", " + b.size + " bytes).", ms + " ms", a);
      });
    }).catch(function (err) { show(0, "The request didn't reach the server: " + err.message, ""); })
      .finally(function () { $("try-send").disabled = false; });
  }

  function show(status, text, meta, fileURL) {
    $("try-out").hidden = false;
    var st = $("try-status");
    st.textContent = status ? "HTTP " + status : "Not sent";
    st.className = "st " + (status >= 200 && status < 300 ? "ok" : "bad");
    $("try-meta").textContent = meta || "";
    $("try-result").textContent = text;
    $("try-file").innerHTML = fileURL ? '<a href="' + fileURL + '" download="answer">Download the file</a>' : "";
  }

  // Follow the reference: opening an operation there picks it here.
  function followHash() {
    var m = /operation\/([^/]+)$/.exec(decodeURIComponent(location.hash));
    if (!m) return;
    for (var i = 0; i < ops.length; i++) if (ops[i].op.operationId === m[1]) { pick(i); return; }
  }

  window.IdreTry = {
    load: load,
    init: function () {
      $("try-op").addEventListener("change", function () { pick(Number(this.value)); });
      $("try-key").addEventListener("submit", getToken);
      $("try-form").addEventListener("submit", send);
      $("try-form").addEventListener("input", curl);
      $("try-form").addEventListener("change", curl);
      $("try-token").addEventListener("change", function () { setToken(this.value.trim(), this.value.trim() ? "Token pasted." : ""); });
      $("try-forget").addEventListener("click", function () { setToken("", "Token forgotten."); });
      $("try-copy").addEventListener("click", function () {
        navigator.clipboard.writeText($("try-curl").textContent).then(function () { $("try-copy").textContent = "Copied"; setTimeout(function () { $("try-copy").textContent = "Copy"; }, 1500); });
      });
      window.addEventListener("hashchange", followHash);
      $("try-token").value = token;
      $("try-token-state").textContent = token ? "Token from earlier in this tab — get a new one if calls answer 401." : "No token yet.";
      if (/idre-prod/.test(location.hostname)) $("try-env").textContent = "Production: requests that change data (POST, PUT, DELETE) change real records — you're asked before each one. Use the test site to experiment.";
    },
  };
})();
