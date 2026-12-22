package main

// The office's Estimated Cost Matrix for a full review (client email 2026-12-21, "Estimated Cost Matrix - Full
// Review.xlsx"): a row per dispute reason and size band, each with the hours every position spends on the review;
// the estimate is the hours times each position's hourly rate. It lives in the fee settings (fee_estimate.go), so the
// office edits the rates and hours in the portal each year, with history, and no deploy.
//
// On a case, the suggested cost estimate is the matrix row for the dispute's reason and size: the reason from the
// Dispute Summary's review type (medical: Medical Necessity) and whether the claims are inpatient (DRG), the band
// the first that holds both the number of claims and the disputed amount -- so a dispute takes the higher of its
// two bands. The case page also lists every row, for the Admin to pick another.

import (
	"fmt"
	"math"
	"strings"
)

// costMatrixReasons: the matrix's dispute reasons, in the office's order.
var costMatrixReasons = []struct{ key, label string }{
	{"underpayment_overpayment", "Underpayment & Overpayment"},
	{"inpatient_drg", "Inpatient - DRG component"},
	{"medical_necessity", "Medical Necessity"},
}

// costMatrixPositions: who works a full review, in the office's order.
var costMatrixPositions = []struct{ key, label string }{
	{"coder", "Coder"}, {"attorney", "Attorney"}, {"physician", "Physician"}, {"nurse", "Nurse"}, {"admin", "Admin"},
}

type costMatrixRow struct {
	Reason          string             `json:"reason"`
	ClaimsUpTo      int                `json:"claims_up_to"`       // 0: no upper limit (the last band)
	AmountUpToCents int64              `json:"amount_up_to_cents"` // 0: no upper limit (the last band)
	Hours           map[string]float64 `json:"hours"`              // by position
}

type costMatrix struct {
	RatesLabel string           `json:"rates_label,omitempty"` // e.g. "2026 rates"
	Rates      map[string]int64 `json:"rates"`                 // hourly rate by position, in cents
	Rows       []costMatrixRow  `json:"rows"`
}

func costMatrixLabel(list []struct{ key, label string }, key string) string {
	for _, x := range list {
		if x.key == key {
			return x.label
		}
	}
	return ""
}

// cost: the row's estimate -- each position's hours times its rate.
func (m *costMatrix) cost(row costMatrixRow) int64 {
	var c float64
	for pos, h := range row.Hours {
		c += h * float64(m.Rates[pos])
	}
	return int64(math.Round(c))
}

// pick: the row for a dispute of this reason, number of claims and disputed amount (the first band of the reason
// that holds both), and whether there is one.
func (m *costMatrix) pick(reason string, claims int, disputedCents int64) (int, bool) {
	if m == nil {
		return 0, false
	}
	if claims < 1 {
		claims = 1
	}
	for i, r := range m.Rows {
		if r.Reason != reason {
			continue
		}
		if (r.ClaimsUpTo == 0 || claims <= r.ClaimsUpTo) && (r.AmountUpToCents == 0 || disputedCents <= r.AmountUpToCents) {
			return i, true
		}
	}
	return 0, false
}

// rowLabel: how a row reads, e.g. "Medical Necessity: 6 to 15 claims, $50,000 to $100,000".
func (m *costMatrix) rowLabel(i int) string {
	r := m.Rows[i]
	var prevClaims int
	var prevAmount int64
	for j := 0; j < i; j++ {
		if m.Rows[j].Reason == r.Reason {
			prevClaims, prevAmount = m.Rows[j].ClaimsUpTo, m.Rows[j].AmountUpToCents
		}
	}
	claims := fmt.Sprintf("%d to %d claims", prevClaims+1, r.ClaimsUpTo)
	if r.ClaimsUpTo == 0 {
		claims = fmt.Sprintf("%d claims or more", prevClaims+1)
	}
	amount := fmt.Sprintf("%s to %s", usdWhole(prevAmount), usdWhole(r.AmountUpToCents))
	switch {
	case r.AmountUpToCents == 0:
		amount = "over " + usdWhole(prevAmount)
	case prevAmount == 0:
		amount = "up to " + usdWhole(r.AmountUpToCents)
	}
	return fmt.Sprintf("%s: %s, %s", costMatrixLabel(costMatrixReasons, r.Reason), claims, amount)
}

func usdWhole(cents int64) string {
	d := cents / 100
	s := fmt.Sprint(d)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return "$" + s
}

// matrixReason: the matrix's reason for a case -- Medical Necessity when the review is medical only, otherwise
// Inpatient DRG for inpatient claims, else Underpayment & Overpayment.
func matrixReason(reviewType string, inpatient bool) string {
	switch {
	case reviewType == "medical":
		return "medical_necessity"
	case inpatient:
		return "inpatient_drg"
	}
	return "underpayment_overpayment"
}

// problems: what keeps the matrix from being saved.
func (m *costMatrix) problems() []string {
	if m == nil {
		return nil
	}
	var out []string
	known := func(list []struct{ key, label string }, k string) bool { return costMatrixLabel(list, k) != "" }
	for k, v := range m.Rates {
		if !known(costMatrixPositions, k) {
			out = append(out, "Unknown position "+k)
		}
		if v < 0 || v > 1_000_000 {
			out = append(out, "The "+k+" rate must be between $0 and $10,000 an hour")
		}
	}
	if len(m.Rows) > 60 {
		out = append(out, "At most 60 matrix rows")
	}
	if len(m.RatesLabel) > 60 {
		out = append(out, "The rates label is too long")
	}
	last := map[string]costMatrixRow{}
	seen := map[string]bool{}
	for i, r := range m.Rows {
		n := fmt.Sprintf("Matrix row %d", i+1)
		if !known(costMatrixReasons, r.Reason) {
			out = append(out, n+": choose the dispute reason")
			continue
		}
		if r.ClaimsUpTo < 0 || r.AmountUpToCents < 0 || r.AmountUpToCents > 100_000_000_000 {
			out = append(out, n+": the upper limits can't be negative")
		}
		for k, h := range r.Hours {
			if !known(costMatrixPositions, k) {
				out = append(out, n+": unknown position "+k)
			}
			if h < 0 || h > 1000 {
				out = append(out, n+": hours must be between 0 and 1000")
			}
		}
		if p, ok := last[r.Reason]; ok {
			if seen[r.Reason] {
				out = append(out, n+": a band after the open-ended last band of "+costMatrixLabel(costMatrixReasons, r.Reason))
			} else if (r.ClaimsUpTo != 0 && r.ClaimsUpTo <= p.ClaimsUpTo) || (r.AmountUpToCents != 0 && r.AmountUpToCents <= p.AmountUpToCents) {
				out = append(out, n+": each band must go higher than the one before it")
			}
		}
		last[r.Reason] = r
		if r.ClaimsUpTo == 0 && r.AmountUpToCents == 0 {
			seen[r.Reason] = true
		}
	}
	return out
}

// matrixRows: every row with its label and estimate, for the case page's list.
func (m *costMatrix) matrixRows() []map[string]any {
	if m == nil {
		return nil
	}
	out := make([]map[string]any, 0, len(m.Rows))
	for i, r := range m.Rows {
		out = append(out, map[string]any{"label": m.rowLabel(i), "cents": m.cost(r), "reason": r.Reason})
	}
	return out
}

// inpatientClaims: whether a case's claims are inpatient -- the filing packet's provider type, else the claim
// lines' type of service saying inpatient and never outpatient.
func inpatientClaims(providerType, typesOfService string) bool {
	switch providerType {
	case "hospital_inpatient":
		return true
	case "", "hospital":
	default:
		return false // outpatient, or not a hospital
	}
	s := strings.ToLower(typesOfService)
	return strings.Contains(s, "inpatient") && !strings.Contains(s, "outpatient")
}
