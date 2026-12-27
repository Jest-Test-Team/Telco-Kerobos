package testenv

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
)

// Number is from the Ofcom drama range, reserved for fiction.
func Number(n int) string { return fmt.Sprintf("+447700900%03d", n) }

// IP is from a documentation range.
const IP = "203.0.113.7"

// Txn is a transaction for a test.
func Txn() map[string]any {
	sum := sha256.Sum256([]byte("tg-txn-v1\ntxn_1\ntransaction\n"))
	return map[string]any{"id": "txn_1", "digest": base64.RawURLEncoding.EncodeToString(sum[:])}
}

const Nonce = "q1Zr8m0n3bXk5Tq2LwE7cA"

// StartBody is a valid start request; extra entries replace or, when nil, remove members.
func StartBody(phone string, methods []string, extra map[string]any) map[string]any {
	b := map[string]any{"phone_number": phone, "methods": methods, "purpose": "transaction", "audience": "routekit",
		"transaction": Txn(), "session_binding": Binding("browser"), "initiator_ref": "usr_1", "end_user_ip": IP}
	for k, v := range extra {
		if v == nil {
			delete(b, k)
		} else {
			b[k] = v
		}
	}
	return b
}

func (e *Env) Start(phone string, methods []string, extra map[string]any) Response {
	e.T.Helper()
	return e.Do(Request{Method: "POST", Path: "/v1/verifications", Body: StartBody(phone, methods, extra)})
}

func (e *Env) SendCode(vid, channel string) Response {
	e.T.Helper()
	return e.Do(Request{Method: "POST", Path: "/v1/verifications/" + vid + "/code", Binding: Binding("browser"),
		Body: map[string]any{"channel": channel}})
}

func (e *Env) Submit(vid, code string) Response {
	e.T.Helper()
	return e.Do(Request{Method: "POST", Path: "/v1/verifications/" + vid + "/otp", Binding: Binding("browser"),
		Body: map[string]any{"code": code, "end_user_ip": IP}})
}

func (e *Env) Get(vid string) Response {
	e.T.Helper()
	return e.Do(Request{Method: "GET", Path: "/v1/verifications/" + vid, Binding: Binding("browser")})
}

func (e *Env) Result(vid string) Response {
	e.T.Helper()
	return e.Do(Request{Method: "GET", Path: "/v1/verifications/" + vid + "/result"})
}

func (e *Env) Issue(vid, nonce string) Response {
	e.T.Helper()
	return e.Do(Request{Method: "POST", Path: "/v1/verifications/" + vid + "/evidence",
		Body: map[string]any{"nonce": nonce, "transaction": Txn()}})
}

// VerifyBody asks about a token as a demo relying service would.
func VerifyBody(token any) map[string]any {
	return map[string]any{"evidence": token, "audience": "routekit", "purpose": "transaction", "transaction": Txn(),
		"nonce": Nonce, "accepted_environments": []string{"mock"}}
}

func (e *Env) Verify(body map[string]any) Response {
	e.T.Helper()
	return e.Do(Request{Method: "POST", Path: "/v1/evidence/verify", NoIdem: true, Body: body})
}

// Verified runs the SMS flow to "verified" and returns the id.
func (e *Env) Verified(phone string) string {
	e.T.Helper()
	v := e.Start(phone, []string{"sms_otp"}, nil)
	vid := v.String("verification_id")
	e.SendCode(vid, "sms")
	if r := e.Submit(vid, e.Code(vid)); r.String("status") != "verified" {
		e.T.Fatalf("not verified: %s / %s", v.Raw, r.Raw)
	}
	return vid
}
