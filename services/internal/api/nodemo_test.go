//go:build !demo

package api_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

func TestNoDemoInbox(t *testing.T) {
	e := env(t)
	vid := e.Start(phone(160), sms, nil).String("verification_id")
	r := e.Do(testenv.Request{Method: "GET", Path: "/v1/demo/inbox?verification_id=" + vid})
	want(t, r, 404, "code", "not_found")
}

// A build without the demo tag refuses the test OpenID provider and does not even contain it.
func TestNoDemoProvider(t *testing.T) {
	e := env(t)
	if err := e.Cfg.Allows(false); err == nil {
		t.Error("the demo configuration starts in a build without the demo tag")
	}
	out, err := exec.Command("go", "list", "-deps", "../../cmd/telcoguard").CombinedOutput()
	if err != nil || strings.Contains(string(out), "internal/testidp") {
		t.Errorf("the command without the demo tag: %v", err)
	}
}
