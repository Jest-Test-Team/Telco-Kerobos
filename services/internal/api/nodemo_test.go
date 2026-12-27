//go:build !demo

package api_test

import (
	"testing"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

func TestNoDemoInbox(t *testing.T) {
	e := env(t)
	vid := e.Start(phone(160), sms, nil).String("verification_id")
	r := e.Do(testenv.Request{Method: "GET", Path: "/v1/demo/inbox?verification_id=" + vid})
	want(t, r, 404, "code", "not_found")
}
