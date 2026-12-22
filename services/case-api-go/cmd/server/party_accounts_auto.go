// party_accounts_auto.go — client feedback 2026-12-19 #7, decided 2026-12-22 ("create accounts"): letters go to the
// parties as a sign-in link, so a party with no portal account is given one when the first such letter is sent.
//
//   - The provider that filed gets a TPA portal account (the provider side's portal), linked to the case through
//     case_origin -- the TPA portal lists a TPA's cases from there.
//   - The health plan, filer or responding party, gets a health plan portal account, linked through case_origin
//     (filer) or case_respondents (responding party) -- the plan portal lists its disputes from there.
//   - A provider answering a plan's dispute has no portal that shows it: it keeps getting the letter in full.
//
// An organization already registered under the party's email is linked, not duplicated. A new account is created
// the way the public sign-up creates one (registerTPA / registerHealthPlan): a Keycloak user with a temporary password
// that only the party's mailbox receives. If that email can't be sent, nothing is kept and the letter goes in full.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

// sideAccountPossible: the side has a portal account, or can be given one (a usable email and a portal that lists
// the case for it). Nothing is created.
func (s *server) sideAccountPossible(r *http.Request, tenant, caseID, side string) bool {
	pc := s.sideContact(r.Context(), tenant, caseID, side)
	if pc.org != "" {
		return true
	}
	if !validMailbox(strings.ToLower(strings.TrimSpace(pc.email))) {
		return false
	}
	var filer string
	_ = s.db.QueryRow(r.Context(), fmt.Sprintf(`SELECT upper(coalesce(details->>'filing_party_type','PROVIDER')) FROM tenant_%s.cases WHERE id::text=$1`,
		sanitizeTenant(tenant)), caseID).Scan(&filer)
	if filer != "HEALTH_PLAN" {
		filer = "PROVIDER"
	}
	return side == "HEALTH_PLAN" || (side == "PROVIDER" && strings.EqualFold(filer, side))
}

// ensureSideAccount returns the side's portal org ("tpa:<id>" / "plan:<id>"), creating and linking one when the side
// has none; "" when it can't (no usable email, a side with no portal, or creation failed).
func (s *server) ensureSideAccount(r *http.Request, tenant, caseID, side string) string {
	ctx := r.Context()
	pc := s.sideContact(ctx, tenant, caseID, side)
	if pc.org != "" {
		return pc.org
	}
	email := strings.ToLower(strings.TrimSpace(pc.email))
	if !validMailbox(email) {
		return ""
	}
	var filer, providerOrg, planName string
	_ = s.db.QueryRow(ctx, fmt.Sprintf(`SELECT upper(coalesce(details->>'filing_party_type','PROVIDER')),
		       coalesce(details->>'provider_org',''), coalesce(details->>'health_plan','')
		  FROM tenant_%s.cases WHERE id::text=$1`, sanitizeTenant(tenant)), caseID).Scan(&filer, &providerOrg, &planName)
	if filer != "HEALTH_PLAN" {
		filer = "PROVIDER"
	}
	isFiler := strings.EqualFold(filer, side)
	var kind string
	switch {
	case side == "PROVIDER" && isFiler:
		kind = "tpa"
	case side == "HEALTH_PLAN":
		kind = "plan"
	default:
		return "" // a provider answering a plan's dispute: no portal lists it
	}
	name := strings.TrimSpace(pc.name)
	if name == "" {
		name = map[string]string{"tpa": providerOrg, "plan": planName}[kind]
	}
	if strings.TrimSpace(name) == "" {
		name = email
	}
	table := map[string]string{"tpa": "tpas", "plan": "health_plans"}[kind]
	var id string
	_ = s.db.QueryRow(ctx, `SELECT id::text FROM public.`+table+` WHERE tenant=$1 AND lower(contact_email)=$2 AND status='ACTIVE' LIMIT 1`,
		tenant, email).Scan(&id)
	created := false
	if id == "" {
		var err error
		if id, err = s.createPartyOrg(r, tenant, kind, name, email); err != nil {
			slog.Error("party account: not created", "tenant", tenant, "case", caseID, "side", side, "err", err)
			s.logActivity(ctx, tenant, caseID, "PARTY_ACCOUNT_FAILED",
				fmt.Sprintf("No portal account could be made for the %s side (%v): the letter goes in full", strings.ToLower(side), err))
			return ""
		}
		created = true
	}
	if err := s.linkSideAccount(ctx, tenant, caseID, kind, isFiler, id, name, email); err != nil {
		slog.Error("party account: not linked", "tenant", tenant, "case", caseID, "side", side, "err", err)
		return ""
	}
	verb := "linked to the existing"
	if created {
		verb = "given a new"
	}
	s.logActivity(ctx, tenant, caseID, "PARTY_ACCOUNT",
		fmt.Sprintf("The %s side (%s) was %s %s portal account, so its letters go as a sign-in link", strings.ToLower(side), email, verb,
			map[string]string{"tpa": "provider (TPA)", "plan": "health plan"}[kind]))
	s.logAudit(ctx, tenant, caseID, "PARTY_ACCOUNT_LINKED", map[string]any{"side": side, "kind": kind, "org_id": id, "email": email, "created": created})
	return kind + ":" + id
}

// linkSideAccount ties the case to the party's org, never replacing a link that is already there.
func (s *server) linkSideAccount(ctx context.Context, tenant, caseID, kind string, isFiler bool, id, name, email string) error {
	switch {
	case kind == "tpa":
		_, err := s.db.Exec(ctx, `
			INSERT INTO public.case_origin (tenant, case_id, tpa_id, initiating_party_name, initiating_party_type, filed_by_email)
			VALUES ($1,$2,$3::uuid,$4,'PROVIDER',$5)
			ON CONFLICT (tenant, case_id) DO UPDATE SET tpa_id=coalesce(public.case_origin.tpa_id, EXCLUDED.tpa_id)`,
			tenant, caseID, id, name, email)
		return err
	case isFiler:
		_, err := s.db.Exec(ctx, `
			INSERT INTO public.case_origin (tenant, case_id, health_plan_id, initiating_party_name, initiating_party_type, filed_by_email)
			VALUES ($1,$2,$3::uuid,$4,'HEALTH_PLAN',$5)
			ON CONFLICT (tenant, case_id) DO UPDATE SET health_plan_id=coalesce(public.case_origin.health_plan_id, EXCLUDED.health_plan_id)`,
			tenant, caseID, id, name, email)
		return err
	default:
		tag, err := s.db.Exec(ctx, `UPDATE public.case_respondents SET plan_id=$3::uuid WHERE tenant=$1 AND case_id=$2 AND plan_id IS NULL`,
			tenant, caseID, id)
		if err == nil && tag.RowsAffected() == 0 {
			return errors.New("the case has no responding-party row to link")
		}
		return err
	}
}

// createPartyOrg makes the org, its first user and the sign-in email, as the public registration does. All of it is
// undone if the email can't be sent: nobody would hold the password, and the address could not be used again.
func (s *server) createPartyOrg(r *http.Request, tenant, kind, name, email string) (string, error) {
	ctx := r.Context()
	tok, err := s.kcAdminToken(ctx)
	if err != nil {
		return "", fmt.Errorf("identity provider: %w", err)
	}
	groupPath := "/tenant/" + tenant
	if _, err := s.kcEnsureGroup(ctx, tok, tenant); err != nil {
		return "", fmt.Errorf("identity group: %w", err)
	}
	role := map[string]string{"tpa": "TPA", "plan": "HEALTH_PLAN"}[kind]
	base := tpaUsernameFromEmail(email)
	username := base
	var result map[string]any
	for attempt := 0; attempt < 5; attempt++ {
		result = s.kcCreateUser(ctx, tok, username, email, role, []string{groupPath})
		if _, failed := result["error"]; !failed {
			break
		}
		if msg, _ := result["error"].(string); !strings.Contains(msg, "already exists") {
			return "", fmt.Errorf("identity: %s", msg)
		}
		username = base + hex6()[:4]
	}
	if e, failed := result["error"]; failed {
		return "", fmt.Errorf("identity: %v", e)
	}
	userID, _ := result["user_id"].(string)
	if userID == "" {
		return "", errors.New("identity created without an id")
	}
	undoUser := func() {
		if derr := s.kcDeleteUser(ctx, tok, userID); derr != nil {
			slog.Error("party account rollback: Keycloak user not deleted", "user_id", userID, "err", derr)
		}
	}
	var id string
	switch kind {
	case "tpa":
		err = s.db.QueryRow(ctx, `INSERT INTO public.tpas (tenant, name, contact_name, contact_email, claim_code, status)
			VALUES ($1,$2,'',$3,$4,'ACTIVE') RETURNING id::text`, tenant, name, email, "TPA-"+strings.ToUpper(hex6())).Scan(&id)
		if err == nil {
			_, err = s.db.Exec(ctx, `INSERT INTO public.tpa_users (tenant, user_sub, tpa_id, team_role, full_name, email, username, added_by)
				VALUES ($1,$2,$3::uuid,'ADMIN',NULL,$4,$5,'letter-link')`, tenant, userID, id, email, username)
		}
	default:
		err = s.db.QueryRow(ctx, `INSERT INTO public.health_plans (tenant, name, contact_name, contact_email, claim_code, status)
			VALUES ($1,$2,'',$3,$4,'ACTIVE') RETURNING id::text`, tenant, name, email, "HP-"+strings.ToUpper(hex6())).Scan(&id)
		if err == nil {
			_, err = s.db.Exec(ctx, `INSERT INTO public.health_plan_users (tenant, user_sub, plan_id) VALUES ($1,$2,$3::uuid)`, tenant, userID, id)
		}
	}
	dropOrg := func() {
		if id == "" {
			return
		}
		if kind == "tpa" {
			_, _ = s.db.Exec(ctx, `DELETE FROM public.tpa_users WHERE tenant=$1 AND tpa_id=$2::uuid`, tenant, id)
			_, _ = s.db.Exec(ctx, `DELETE FROM public.tpas WHERE tenant=$1 AND id=$2::uuid`, tenant, id)
		} else {
			_, _ = s.db.Exec(ctx, `DELETE FROM public.health_plan_users WHERE tenant=$1 AND plan_id=$2::uuid`, tenant, id)
			_, _ = s.db.Exec(ctx, `DELETE FROM public.health_plans WHERE tenant=$1 AND id=$2::uuid`, tenant, id)
		}
	}
	if err != nil {
		dropOrg()
		undoUser()
		return "", fmt.Errorf("organization: %w", err)
	}
	tempPassword, _ := result["temporary_password"].(string)
	subject, body := tpaWelcomeMail(name, "", username, tempPassword, s.cfg.PortalBaseURL)
	tmpl := "tpa_welcome"
	if kind == "plan" {
		subject, body = hpWelcomeMail(name, "", username, tempPassword, s.cfg.PortalBaseURL)
		tmpl = "hp_welcome"
	}
	if merr := s.sendMail(tenant, []string{email}, nil, subject, body); merr != nil && !errors.Is(merr, errMailQueued) {
		dropOrg()
		undoUser()
		return "", fmt.Errorf("sign-in email not sent: %w", merr)
	}
	s.logCorrespondence(r, tenant, "", "OUT", tmpl, subject, tpaWelcomeLogNote, []string{email}, nil, "system:letter-link")
	if s.featureEnabled(r, tenant, "entity360") {
		if kind == "tpa" {
			s.ensureEntityQuiet(ctx, tenant, "tpas", id, "TPA", name, "", "", "", "")
		} else {
			s.ensureEntityQuiet(ctx, tenant, "health_plans", id, "HEALTH_PLAN", name, "", "", "", "")
		}
	}
	return id, nil
}
