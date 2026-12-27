package core

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The shared list of accepted and refused reasons, which the screens can read too.
func TestReviewReasonExamples(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/examples/review-reasons.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []struct {
			Name   string         `json:"name"`
			Reason jsontext.Value `json:"reason"`
			Result string         `json:"result"`
		} `json:"cases"`
	}
	if err := jsonv2.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Cases) < 30 {
		t.Fatalf("only %d cases", len(file.Cases))
	}
	for _, c := range file.Cases {
		text, err := CheckReason(c.Reason)
		got := "accepted"
		var p *Problem
		if errors.As(err, &p) {
			got = p.Code
			if want := map[string]int{"reason_required": 422, "reason_invalid": 422, "invalid_request": 400}[p.Code]; p.Status != want {
				t.Errorf("%s: status %d", c.Name, p.Status)
			}
		}
		if got != c.Result {
			t.Errorf("%s: %s, want %s", c.Name, got, c.Result)
		}
		if err == nil && text != strings.TrimSpace(text) {
			t.Errorf("%s: kept text is not trimmed", c.Name)
		}
	}
}

// Every reference fits the contract: the pattern, and never more than five digits in a row.
func TestSupportReferences(t *testing.T) {
	form := regexp.MustCompile(`^TG-[0-9A-Z]{6,12}$`)
	digits := regexp.MustCompile(`[0-9]{6}`)
	seen := map[string]bool{}
	for range 200_000 {
		ref := newSupportReference()
		if !form.MatchString(ref) || digits.MatchString(ref) {
			t.Fatalf("reference %q breaks the rule", ref)
		}
		seen[ref] = true
	}
	if len(seen) < 199_000 {
		t.Fatalf("only %d different references in 200000", len(seen))
	}
}
