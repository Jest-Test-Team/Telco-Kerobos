//go:build demo

package api_test

import (
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

func TestDemoInbox(t *testing.T) {
	e := env(t)
	vid := e.Start(phone(150), sms, nil).String("verification_id")
	inbox := testenv.Request{Method: "GET", Path: "/v1/demo/inbox?verification_id=" + vid}
	read := func() []any {
		r := e.Do(inbox)
		want(t, r, 200)
		m, _ := r.Body["messages"].([]any)
		return m
	}
	if len(read()) != 0 {
		t.Error("nothing was sent yet")
	}
	e.SendCode(vid, "sms")
	e.Advance(time.Minute)
	e.SendCode(vid, "sms")
	m := read()
	if len(m) != 2 || m[0].(map[string]any)["superseded"] != false || m[1].(map[string]any)["superseded"] != true {
		t.Errorf("%v", m)
	}
	other := inbox
	other.Key = e.Tenants[1].Keys[0].Key
	want(t, e.Do(other), 404)
	e.Exec("UPDATE tg.api_keys SET scopes = array_remove(scopes, 'demo:inbox') WHERE key_id = $1", e.Tenants[1].Keys[0].Key[3:15])
	want(t, e.Do(other), 403)
	e.Advance(9*time.Minute - time.Second)
	if len(read()) != 2 {
		t.Error("gone too early")
	}
	e.Advance(time.Second)
	if len(read()) != 1 {
		t.Error("readable after 10 minutes")
	}
}
