package main

import (
	"strings"
	"testing"
)

func TestLetterEmailText(t *testing.T) {
	in := "Florida AHCA Claims Dispute Resolution Contractor\nDecember 22, 2026\nBayshore\nATTN: Marisol Reyes\n" +
		"RE: RESULTS OF PRELIMINARY REVIEW\nProvider: Bayshore\nHealth Plan: Tidewater\nDate(s) of Service: 01/02/2026\n" +
		"Member Name(s): Jane Doe\nCapitol Bridge Case No.: FL26-1\n\nDear Marisol Reyes:\n\nIf you receive an estimated cost of the Full Review, please respond.\n\nSincerely,\nCapitol Bridge"
	got := letterEmailText(in)
	if !strings.HasPrefix(got, "RE: RESULTS OF PRELIMINARY REVIEW") {
		t.Fatalf("starts at the RE: line, got %q", got[:40])
	}
	for _, phi := range []string{"Jane Doe", "01/02/2026", "ATTN:", "December 22"} {
		if strings.Contains(got, phi) {
			t.Fatalf("%q must not be in the email: %q", phi, got)
		}
	}
	if !strings.Contains(got, "Capitol Bridge Case No.: FL26-1") || !strings.Contains(got, "Dear Marisol Reyes:") {
		t.Fatalf("lost the letter's text: %q", got)
	}
	if strings.Contains(dropEstimateParagraphs(got), "estimated cost") {
		t.Fatal("the estimate paragraph must still drop when no estimate is requested")
	}
}

func TestLetterLinkAboveSignOff(t *testing.T) {
	letter := "RE: X\n\nDear A:\n\nBody.\n\nSincerely,\nCapitol Bridge\ncc: AHCA"
	before, after, _ := strings.Cut("{letter_text}\n\nLink: L", letterTextToken)
	i := signOffAt(letter)
	got := before + strings.TrimSpace(letter[:i]) + "\n\n" + strings.TrimSpace(after) + "\n\n" + letter[i:]
	if !strings.Contains(got, "Body.\n\nLink: L\n\nSincerely,\nCapitol Bridge\ncc: AHCA") {
		t.Fatalf("%q", got)
	}
}
