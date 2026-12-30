// Author: Patrick Munis at newwave
// auth.js — Keycloak OIDC with PKCE (no library, no secrets in the SPA).
const Auth = (() => {
  const cfg = window.IDRE_CONFIG;
  const base = `${cfg.keycloakUrl}/realms/${cfg.realm}/protocol/openid-connect`;
  const K = { token: "idre.token", refresh: "idre.refresh", verifier: "idre.verifier", returnHash: "idre.returnHash", idToken: "idre.id_token" };

  const b64url = (buf) =>
    btoa(String.fromCharCode(...new Uint8Array(buf)))
      .replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");

  async function login() {
    // Fragments never reach the server, so redirect_uri can't carry the
    // deep-linked route (#/cases/abc, #/qa, ...) through the Keycloak round
    // trip -- save it ourselves and restore it in handleCallback, otherwise
    // every login always lands back on the bare path with no hash.
    if (location.hash) sessionStorage.setItem(K.returnHash, location.hash);
    const verifier = b64url(crypto.getRandomValues(new Uint8Array(32)));
    sessionStorage.setItem(K.verifier, verifier);
    const challenge = b64url(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier)));
    const params = new URLSearchParams({
      client_id: cfg.clientId, response_type: "code",
      redirect_uri: location.origin + "/app.html", scope: "openid profile",
      code_challenge: challenge, code_challenge_method: "S256",
    });
    location.href = `${base}/auth?${params}`;
  }

  async function handleCallback() {
    const code = new URLSearchParams(location.search).get("code");
    if (!code) return false;
    const resp = await fetch(`${base}/token`, {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({
        grant_type: "authorization_code", client_id: cfg.clientId, code,
        redirect_uri: location.origin + "/app.html",
        code_verifier: sessionStorage.getItem(K.verifier),
      }),
    });
    if (!resp.ok) return false;
    const tok = await resp.json();
    store(tok); // the ID token too: Keycloak's sign-out needs it to end the session without asking
    // Signing in gave this browser's Keycloak session a new refresh token, so the other open tabs' ones stopped
    // working: hand them the new set.
    share(tok);
    const returnHash = sessionStorage.getItem(K.returnHash) || "";
    sessionStorage.removeItem(K.returnHash);
    history.replaceState(null, "", location.pathname + returnHash);
    return true;
  }

  // Several tabs and windows at once. Every tab of one browser shares one Keycloak session, and the realm rotates
  // refresh tokens (revokeRefreshToken, max reuse 0): when one tab renews, the refresh token the other tabs hold stops
  // working. Before, the next tab to renew was refused and signed out of Keycloak, which signed every tab out. Now:
  //  - a tab that renews hands the new tokens to the other tabs of this browser (BroadcastChannel, same origin only,
  //    nothing stored beyond each tab's sessionStorage);
  //  - tabs take turns renewing (Web Locks), and a tab that waited uses what it was handed instead of renewing again;
  //  - one renewal at a time within a tab, so parallel API calls don't spend the same refresh token twice;
  //  - if a renewal is still refused, the tab signs in again silently through the Keycloak session (no password while
  //    it lasts) and comes back to the same page, instead of ending the session for everyone.
  // Separate browsers and devices have their own Keycloak sessions and never touched each other.
  const payload = (t) => JSON.parse(atob(t.split(".")[1].replace(/-/g, "+").replace(/_/g, "/")));
  const fresh = (t) => { try { return payload(t).exp * 1000 > Date.now() + 30000; } catch { return false; } };
  const store = (t) => {
    sessionStorage.setItem(K.token, t.access_token);
    sessionStorage.setItem(K.refresh, t.refresh_token);
    if (t.id_token) sessionStorage.setItem(K.idToken, t.id_token);
  };
  const channel = ("BroadcastChannel" in window) ? new BroadcastChannel("idre-auth") : null;
  const share = (t) => { if (channel) channel.postMessage({ type: "tokens", access_token: t.access_token, refresh_token: t.refresh_token, id_token: t.id_token }); };
  if (channel) channel.onmessage = (e) => {
    const m = e.data || {}, mine = sessionStorage.getItem(K.token);
    if (m.type !== "tokens" || !mine || !m.access_token) return;
    try {
      const a = payload(mine), b = payload(m.access_token);
      // Only tokens of this same sign-in (same Keycloak session and person), and only newer ones.
      if (a.sid && a.sid === b.sid && a.sub === b.sub && b.exp >= a.exp) store(m);
    } catch { /* not a token: ignore */ }
  };

  let renewing = null;
  async function token() {
    const tok = sessionStorage.getItem(K.token);
    if (!tok) return null;
    if (fresh(tok)) return tok;
    if (!renewing) renewing = renew().finally(() => { renewing = null; });
    return renewing;
  }

  async function renew() {
    const once = async () => {
      const now = sessionStorage.getItem(K.token);
      if (now && fresh(now)) return now; // another tab renewed while this one waited its turn
      const resp = await fetch(`${base}/token`, {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body: new URLSearchParams({
          grant_type: "refresh_token", client_id: cfg.clientId,
          refresh_token: sessionStorage.getItem(K.refresh),
        }),
      });
      if (!resp.ok) return null;
      const t = await resp.json();
      store(t);
      share(t);
      return t.access_token;
    };
    let t = null;
    try {
      t = (navigator.locks && navigator.locks.request) ? await navigator.locks.request("idre-auth-renew", once) : await once();
    } catch { t = null; }
    if (t) return t;
    // Refused: this tab's refresh token was replaced by another tab. Give that tab's message a moment to arrive.
    await new Promise((r) => setTimeout(r, 1500));
    const now = sessionStorage.getItem(K.token);
    if (now && fresh(now)) return now;
    return signInAgain();
  }

  // Sign in again through the Keycloak session, back to the same page. Tried once a minute at most: if it doesn't
  // hold (the session really ended, or timed out), sign out properly.
  function signInAgain() {
    const last = Number(sessionStorage.getItem("idre.signInAgain") || 0);
    if (Date.now() - last < 60000) { logout(); return null; }
    sessionStorage.setItem("idre.signInAgain", String(Date.now()));
    login();
    return null;
  }

  function claims() {
    const tok = sessionStorage.getItem(K.token);
    if (!tok) return null;
    const p = JSON.parse(atob(tok.split(".")[1]));
    const roles = (p.realm_access && p.realm_access.roles) || [];
    // Per-tenant super admin: mirrors the backend's hasRole quirk
    // (cmd/server/onboarding.go) where every check for CASE_MANAGER also
    // admits TENANT_ADMIN. Every frontend role check reads from this one
    // function (app.js's sidebar `has()`, views.js's `can()`), so
    // synthesizing CASE_MANAGER here once is equivalent to adding
    // TENANT_ADMIN to every one of those call sites individually.
    if (roles.includes("TENANT_ADMIN") && !roles.includes("CASE_MANAGER")) roles.push("CASE_MANAGER");
    return {
      sub: p.sub,
      name: p.preferred_username || p.sub,
      roles,
      tenants: (p.groups || []).filter((g) => g.startsWith("/tenant/")).map((g) => g.slice(8)),
    };
  }

  // The one role check every screen uses. TENANT_ADMIN is the tenant's own
  // super-admin: it passes any check that admits a tenant staff role. It
  // does not pass platform-only checks (FEDERAL_ADMIN/PLATFORM_ADMIN alone)
  // or identity checks on external roles like can("TPA"). Mirrors the
  // backend's hasAnyRole (cmd/server/documents.go) exactly.
  const STAFF_ROLES = ["CASE_MANAGER", "PM", "FINANCE", "ARBITRATOR", "ATTORNEY", "CODER",
    "NURSE_PHYSICIAN", "DOCTOR", "NURSE", "TENANT_ADMIN"];
  function can(...rs) {
    // Auth.claims, not the local claims(): demo mode swaps Auth.claims out.
    const roles = Auth.claims()?.roles || [];
    return rs.some((r) => roles.includes(r)) ||
      (roles.includes("TENANT_ADMIN") && rs.some((r) => STAFF_ROLES.includes(r)));
  }

  // An Admin with nothing that sees every case: they see only unassigned cases and their own. Mirrors the
  // backend's reviewerScoped (cmd/server/casescope.go) — exact roles, so a Tenant Admin is never scoped.
  // The Admin (CASE_MANAGER) sees every case since 2026-11-25, like the Tenant Admin: nobody is scoped any more.
  const SEE_ALL_ROLES = ["CASE_MANAGER", "PM", "QA", "TENANT_ADMIN", "FEDERAL_ADMIN", "PLATFORM_ADMIN", "STATE_AUDITOR",
    "CODER", "NURSE_PHYSICIAN", "DOCTOR", "NURSE", "ATTORNEY", "ARBITRATOR", "FINANCE"];
  function reviewerScoped() {
    const roles = Auth.claims()?.roles || [];
    return roles.includes("CASE_MANAGER") && !SEE_ALL_ROLES.some((r) => roles.includes(r));
  }

  // Sign out of Keycloak too. With the ID token as id_token_hint the session ends at once; without it Keycloak asks
  // "Do you want to log out?" and, if that page is left, the session stays and the portal signs straight back in.
  // Upstream (DAST finding F4): purge the service worker's offline API cache before leaving -- it holds authenticated
  // GET responses (case data) that must not outlive the session on a shared device. The shell cache (public static
  // assets) stays.
  function logout() {
    const hint = sessionStorage.getItem(K.idToken);
    sessionStorage.clear();
    const wipe = ("caches" in window)
      ? caches.keys().then((ks) => Promise.all(ks.filter((k) => k.startsWith("idre-api")).map((k) => caches.delete(k))))
      : Promise.resolve();
    wipe.finally(() => {
      location.href = `${base}/logout?client_id=${cfg.clientId}&post_logout_redirect_uri=${encodeURIComponent(location.origin + "/app.html")}`
        + (hint ? `&id_token_hint=${encodeURIComponent(hint)}` : "");
    });
  }

  return { login, logout, handleCallback, token, claims, can, reviewerScoped };
})();
