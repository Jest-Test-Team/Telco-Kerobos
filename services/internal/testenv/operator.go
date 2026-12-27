package testenv

import (
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/seed"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testidp"
)

// Provider starts a test OpenID provider on loopback and points the configuration at it.
func Provider(t testing.TB, cfg *config.Config, now func() time.Time) *testidp.Provider {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	issuer := "http://" + server.Listener.Addr().String()
	var accounts []testidp.Account
	for _, o := range seed.Operators {
		accounts = append(accounts, testidp.Account{Subject: o.Subject, Name: o.Name})
	}
	signIn := cfg.OperatorSignIn
	p, err := testidp.New(issuer, signIn.ClientID, signIn.RedirectURIs, accounts, now)
	if err != nil {
		t.Fatal(err)
	}
	signIn.Issuer = issuer
	server.Config.Handler = p.Handler()
	server.Start()
	t.Cleanup(server.Close)
	return p
}

// Operator is a signed-in session.
type Operator struct {
	e           *Env
	Token, CSRF string
}

// Begin asks for a sign-in and returns the authorization URL and the state.
func (e *Env) Begin(fresh bool) (authorization, state string) {
	e.T.Helper()
	r := e.Do(Request{Method: "POST", Path: "/v1/operator/sessions/authorize", Key: "-", NoIdem: true,
		Body: map[string]any{"redirect_uri": e.Cfg.OperatorSignIn.RedirectURIs[0], "fresh_login": fresh}})
	if r.Status != 200 {
		e.T.Fatalf("authorize: %s", r.Raw)
	}
	return r.String("authorization_url"), r.String("state")
}

// Callback signs in at the provider and returns the code it sends back.
func (e *Env) Callback(authorization string, g testidp.Grant) string {
	e.T.Helper()
	back, err := e.IdP.Authorize(authorization, g)
	if err != nil {
		e.T.Fatal(err)
	}
	u, err := url.Parse(back)
	if err != nil {
		e.T.Fatal(err)
	}
	return u.Query().Get("code")
}

// Complete sends the state and code to the service.
func (e *Env) Complete(state, code string) Response {
	e.T.Helper()
	return e.Do(Request{Method: "POST", Path: "/v1/operator/sessions", Key: "-", NoIdem: true,
		Body: map[string]any{"state": state, "code": code}})
}

// SignIn opens a session for one of the seeded accounts, with multi-factor sign-in, now.
func (e *Env) SignIn(subject string) *Operator {
	e.T.Helper()
	authorization, state := e.Begin(false)
	r := e.Complete(state, e.Callback(authorization, testidp.Grant{Subject: subject, ACR: testidp.MFA}))
	if r.Status != 201 {
		e.T.Fatalf("sign-in of %s: %d %s", subject, r.Status, r.Raw)
	}
	return &Operator{e, r.String("session_token"), r.String("csrf_token")}
}

// On moves a session to another service process on the same database.
func (o *Operator) On(e *Env) *Operator { return &Operator{e, o.Token, o.CSRF} }

// Get reads an operator route.
func (o *Operator) Get(path string) Response {
	o.e.T.Helper()
	return o.e.Do(Request{Method: "GET", Path: path, Key: o.Token})
}

// Post sends a change with the CSRF token. An empty idem makes a new key.
func (o *Operator) Post(path, idem string, body any) Response {
	o.e.T.Helper()
	return o.e.Do(Request{Method: "POST", Path: path, Key: o.Token, Idem: idem, Body: body,
		Headers: map[string]string{"TG-CSRF-Token": o.CSRF}})
}

const cases = "/v1/operator/verifications"

func (o *Operator) Case(vid string) Response { o.e.T.Helper(); return o.Get(cases + "/" + vid) }

func (o *Operator) List(query string) Response { o.e.T.Helper(); return o.Get(cases + "?" + query) }

// Decide approves or rejects, naming the gaps of a case that had no SIM swap answer.
func (o *Operator) Decide(vid, decision string, version int, extra map[string]any) Response {
	o.e.T.Helper()
	return o.Post(cases+"/"+vid+"/decision", "", DecisionBody(decision, version, extra))
}

// DecisionBody is a valid decision request on a case queued by Queue.
func DecisionBody(decision string, version int, extra map[string]any) map[string]any {
	b := map[string]any{"decision": decision, "reason": "Checked with the support desk", "review_version": version}
	if decision == "approve" {
		b["acknowledged_gaps"] = []string{"sim_swap", "network_number_mismatch"}
	}
	for k, v := range extra {
		if v == nil {
			delete(b, k)
		} else {
			b[k] = v
		}
	}
	return b
}

func (o *Operator) Block(vid, idem, reason string) Response {
	o.e.T.Helper()
	return o.Post(cases+"/"+vid+"/block-evidence", idem, map[string]any{"reason": reason})
}

// Queue proves possession of a number whose SIM swap check gets no answer, which puts a case in the queue of the
// tenant that owns key ("" for the first tenant). Entries of extra replace members of the start request.
func (e *Env) Queue(key, phone string, extra map[string]any) string {
	e.T.Helper()
	body := StartBody(phone, []string{"sms_otp"}, map[string]any{"demo_scenario": "manual_review"})
	for k, v := range extra {
		body[k] = v
	}
	binding, _ := body["session_binding"].(string)
	v := e.Do(Request{Method: "POST", Path: "/v1/verifications", Key: key, Body: body})
	vid := v.String("verification_id")
	path := "/v1/verifications/" + vid
	e.Do(Request{Method: "POST", Path: path + "/code", Key: key, Binding: binding, Body: map[string]any{"channel": "sms"}})
	r := e.Do(Request{Method: "POST", Path: path + "/otp", Key: key, Binding: binding,
		Body: map[string]any{"code": e.Code(vid), "end_user_ip": body["end_user_ip"]}})
	if r.String("status") != "manual_review" {
		e.T.Fatalf("not queued: %s / %s", v.Raw, r.Raw)
	}
	return vid
}
