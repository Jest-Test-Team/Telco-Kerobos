package api_test

import (
	"testing"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// The rules of the contract that no route of this build answers yet, checked against the schemas themselves.
func TestContractReviewAndReference(t *testing.T) {
	examples := func(status string) map[string]any {
		return testenv.Example(t, "/v1/operator/verifications/{verification_id}", "get", "200", status)
	}
	single := "#/components/schemas/OperatorVerificationDetail"
	item := "#/components/schemas/OperatorVerification"
	for _, name := range []string{"pending", "approved", "rejected", "expired", "closed"} {
		if err := testenv.Validate(t, single, examples(name)); err != nil {
			t.Errorf("example %s: %v", name, err)
		}
	}
	without := func(name, field string) map[string]any {
		v := examples(name)
		delete(v["review"].(map[string]any), field)
		return v
	}
	for _, field := range []string{"version", "requested_at", "expires_at", "required_approvals", "allowed_actions"} {
		for _, schema := range []string{item, single} {
			if testenv.Validate(t, schema, without("pending", field)) == nil {
				t.Errorf("%s accepts a pending review without %s", schema, field)
			}
		}
	}
	for _, name := range []string{"pending", "approved", "expired"} {
		if testenv.Validate(t, single, without(name, "history")) == nil {
			t.Errorf("single view accepts %s without history", name)
		}
		if err := testenv.Validate(t, item, without(name, "history")); err != nil {
			t.Errorf("list item %s without history: %v", name, err)
		}
	}
	none := examples("approved")
	none["review"] = map[string]any{"state": "not_required"}
	if err := testenv.Validate(t, single, none); err != nil {
		t.Errorf("not_required needs nothing else: %v", err)
	}
	for ref, ok := range map[string]bool{"TG-7F3K2Q": true, "TG-12345A67890": true, "TG-123456": false,
		"TG-AB1234567": false, "TG-12345": false, "TG-abcdef": false, "TG-ABCDEFGHJKLMN": false} {
		if err := testenv.Validate(t, "#/components/schemas/SupportReference", ref); (err == nil) != ok {
			t.Errorf("support reference %q: %v", ref, err)
		}
	}
}
