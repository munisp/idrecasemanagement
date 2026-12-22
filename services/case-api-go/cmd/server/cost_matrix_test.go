package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// officeMatrix: the seed in scripts/fee_estimate_matrix_fl_2026.sql.
func officeMatrix(t *testing.T) *costMatrix {
	b, err := os.ReadFile("../../../../scripts/fee_estimate_matrix_fl_2026.sql")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	i := strings.Index(s, "$json$") + len("$json$")
	j := strings.Index(s[i:], "$json$")
	var m costMatrix
	if err := json.Unmarshal([]byte(s[i:i+j]), &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

// The office's sheet's Estimated Cost column, row by row.
func TestOfficeMatrixFigures(t *testing.T) {
	m := officeMatrix(t)
	want := []int64{1309, 1949, 2522, 3557, 1413, 2021, 2594, 3695, 3300, 4196, 5092, 5802}
	if len(m.Rows) != len(want) {
		t.Fatalf("%d rows", len(m.Rows))
	}
	for i, r := range m.Rows {
		if got := m.cost(r); got != want[i]*100 {
			t.Errorf("row %d (%s): %d, want %d", i+1, m.rowLabel(i), got/100, want[i])
		}
	}
	if pr := m.problems(); len(pr) > 0 {
		t.Fatal(pr)
	}
}

func TestMatrixPick(t *testing.T) {
	m := officeMatrix(t)
	cases := []struct {
		reason string
		claims int
		cents  int64
		want   int64
	}{
		{"underpayment_overpayment", 3, 2_000_000, 1309},  // 1-5 claims, under $50K
		{"underpayment_overpayment", 3, 12_000_000, 2522}, // few claims but $120K: the higher band
		{"underpayment_overpayment", 18, 1_000_000, 2522}, // 18 claims, small amount: the higher band
		{"inpatient_drg", 40, 50_000_000, 3695},           // the open-ended last band
		{"medical_necessity", 0, 0, 3300},                 // nothing known yet: the first band
		{"medical_necessity", 6, 5_000_000, 4196},         // $50,000 exactly stays in the first amount band
	}
	for _, c := range cases {
		i, ok := m.pick(c.reason, c.claims, c.cents)
		if !ok || m.cost(m.Rows[i]) != c.want*100 {
			t.Errorf("%s %d claims $%d: row %d ok=%v", c.reason, c.claims, c.cents/100, i+1, ok)
		}
	}
	if got := m.rowLabel(1); got != "Underpayment & Overpayment: 6 to 15 claims, $50,000 to $100,000" {
		t.Errorf("label %q", got)
	}
	if got := m.rowLabel(3); got != "Underpayment & Overpayment: 21 claims or more, over $175,000" {
		t.Errorf("label %q", got)
	}
	if matrixReason("medical", true) != "medical_necessity" || matrixReason("coding", true) != "inpatient_drg" || matrixReason("both", false) != "underpayment_overpayment" {
		t.Error("reason")
	}
	if !inpatientClaims("", "Inpatient stay") || inpatientClaims("hospital_outpatient", "inpatient") || !inpatientClaims("hospital_inpatient", "") || inpatientClaims("", "inpatient, outpatient") {
		t.Error("inpatient")
	}
}

func TestMatrixProblems(t *testing.T) {
	bad := &costMatrix{Rates: map[string]int64{"janitor": 100}, Rows: []costMatrixRow{
		{Reason: "medical_necessity", ClaimsUpTo: 10, AmountUpToCents: 100},
		{Reason: "medical_necessity", ClaimsUpTo: 5, AmountUpToCents: 200},
		{Reason: "nope"},
	}}
	if len(bad.problems()) < 3 {
		t.Fatal(bad.problems())
	}
	// A matrix with valid rows passes alongside the filing calculator.
	cfg := feeEstimateConfig{Enabled: true, Method: "flat", FlatCents: 100, Matrix: officeMatrix(t)}
	if pr := cfg.problems(); len(pr) > 0 {
		t.Fatal(pr)
	}
}
