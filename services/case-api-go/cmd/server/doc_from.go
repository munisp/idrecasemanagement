package main

import (
	"context"
	"fmt"
	"strings"
)

// Which side each case document came from, for the documents table's "From" column:
// TPA, HEALTH_PLAN, PROVIDER or OFFICE (the review office's staff, letters and system), or "" when it
// can't be told (an e-mail or secure link from someone who isn't one of the case's parties).

// caseSides: the filing side and the responding side of one case, with the names and e-mail addresses
// that identify each (lower case), so uploads recorded by name or address can be placed.
type caseSides struct {
	filer, respondent         string
	filerKeys, respondentKeys []string
}

func (s *server) caseSidesFor(ctx context.Context, tenant, caseID string) caseSides {
	var fpt, requester, tpaID, planID, tpaName, tpaEmail, planName, planEmail string
	_ = s.db.QueryRow(ctx, fmt.Sprintf(`
		SELECT coalesce(c.details->>'filing_party_type','PROVIDER'), coalesce(c.details->>'requester_email',''),
		       coalesce(o.tpa_id::text,''), coalesce(o.health_plan_id::text,''),
		       coalesce(t.name,''), coalesce(t.contact_email,''), coalesce(h.name,''), coalesce(h.contact_email,'')
		FROM tenant_%s.cases c
		LEFT JOIN public.case_origin o ON o.tenant=$1 AND o.case_id=c.id::text
		LEFT JOIN public.tpas t ON t.id=o.tpa_id
		LEFT JOIN public.health_plans h ON h.id=o.health_plan_id
		WHERE c.id::text=$2`, sanitizeTenant(tenant)), tenant, caseID).
		Scan(&fpt, &requester, &tpaID, &planID, &tpaName, &tpaEmail, &planName, &planEmail)
	var rSide, rName, rEmail, rPlan, rTPA string
	_ = s.db.QueryRow(ctx, `
		SELECT coalesce(rs.side,''), coalesce(rs.name,''), coalesce(rs.email,''), coalesce(rs.plan_id::text,''), coalesce(rs.tpa_id::text,'')
		FROM public.case_respondents rs WHERE rs.tenant=$1 AND rs.case_id=$2`, tenant, caseID).
		Scan(&rSide, &rName, &rEmail, &rPlan, &rTPA)
	return sidesOf(fpt, requester, tpaID, tpaName, tpaEmail, planID, planName, planEmail, rSide, rName, rEmail, rPlan, rTPA)
}

func sidesOf(fpt, requester, tpaID, tpaName, tpaEmail, planID, planName, planEmail, rSide, rName, rEmail, rPlan, rTPA string) caseSides {
	var cs caseSides
	switch {
	case tpaID != "":
		cs.filer, cs.filerKeys = "TPA", []string{tpaName, tpaEmail, requester}
	case planID != "":
		cs.filer, cs.filerKeys = "HEALTH_PLAN", []string{planName, planEmail, requester}
	case strings.EqualFold(fpt, "HEALTH_PLAN"):
		cs.filer, cs.filerKeys = "HEALTH_PLAN", []string{requester}
	default:
		cs.filer, cs.filerKeys = "PROVIDER", []string{requester}
	}
	switch {
	case rPlan != "" || strings.EqualFold(rSide, "HEALTH_PLAN"):
		cs.respondent = "HEALTH_PLAN"
	case rTPA != "":
		cs.respondent = "TPA"
	case strings.EqualFold(rSide, "PROVIDER"):
		cs.respondent = "PROVIDER"
	case cs.filer == "HEALTH_PLAN":
		cs.respondent = "PROVIDER"
	default:
		cs.respondent = "HEALTH_PLAN"
	}
	cs.respondentKeys = []string{rName, rEmail}
	low := func(xs []string) []string {
		out := []string{}
		for _, x := range xs {
			if x = strings.ToLower(strings.TrimSpace(x)); x != "" {
				out = append(out, x)
			}
		}
		return out
	}
	cs.filerKeys, cs.respondentKeys = low(cs.filerKeys), low(cs.respondentKeys)
	return cs
}

// docFromSide places one document by its uploaded_by value and file name.
func docFromSide(by, filename string, cs caseSides) string {
	prefix, rest, hasPrefix := strings.Cut(by, ":")
	if !hasPrefix {
		prefix, rest = by, ""
	}
	match := func(keys []string) bool {
		r := strings.ToLower(strings.TrimSpace(rest))
		if r == "" {
			return false
		}
		for _, k := range keys {
			if k == r {
				return true
			}
		}
		return false
	}
	// A party's own name or address: whichever side it belongs to.
	party := func() string {
		switch {
		case match(cs.filerKeys):
			return cs.filer
		case match(cs.respondentKeys):
			return cs.respondent
		}
		return ""
	}
	switch prefix {
	case "tpa", "tpa-register":
		return "TPA"
	case "plan", "health-plan", "hp":
		return "HEALTH_PLAN"
	case "provider":
		return "PROVIDER"
	case "filer", "auto":
		return cs.filer
	case "respondent":
		return cs.respondent
	case "requested", "email", "party":
		return party()
	case "sharebox":
		return ""
	case "lettergen":
		// The parties' own filings, kept as records, are theirs; every other generated letter is the office's.
		switch {
		case strings.HasPrefix(filename, "Filing packet as filed "):
			return cs.filer
		case strings.HasPrefix(filename, "Responding party rebuttal as submitted "):
			return cs.respondent
		}
		return "OFFICE"
	}
	// Staff (a user id or user name), the system and the office's own tools.
	return "OFFICE"
}
