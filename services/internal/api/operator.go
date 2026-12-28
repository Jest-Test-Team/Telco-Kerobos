package api

// The operator routes. They take operator sessions only; every other route takes tenant keys only.

import (
	"context"
	"crypto/hmac"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
)

var sessionR = regexp.MustCompile(`^Bearer ([A-Za-z0-9_-]{43})$`)

type operatorCall struct {
	ctx   context.Context
	o     *core.Operator
	token string
	id    string
	body  []byte
	r     *http.Request
}

type operatorOp struct {
	name string // set for an operation with an Idempotency-Key, which also needs a fresh reviewer
	csrf bool
	run  func(operatorCall) (answer, error)
}

// operator checks, in this order: session, request rate, CSRF token, role, age of the sign-in, key.
func (a *API) operator(o operatorOp) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		out, err := func() (answer, error) {
			c := operatorCall{ctx: ctx, r: r, id: r.PathValue("verification_id")}
			var err error
			m := sessionR.FindStringSubmatch(r.Header.Get("Authorization"))
			if m == nil {
				err = core.Fail(401, "unauthorized")
			} else {
				c.token = m[1]
				background := r.Method == http.MethodGet && r.Header.Get("TG-Background-Refresh") == "true"
				c.o, err = a.Core.OperatorSession(ctx, c.token, !background)
			}
			tenant := ""
			if err == nil {
				tenant = c.o.TenantID
			}
			refusal, gated := a.gate(r, tenant)
			if gated != nil {
				return answer{}, gated
			}
			if refusal.Refused() {
				return answer{}, refusal.Err()
			}
			if err != nil {
				return answer{}, err
			}
			if o.csrf && !hmac.Equal([]byte(r.Header.Get("TG-CSRF-Token")), []byte(a.Core.CSRF(c.token))) {
				return answer{}, core.Fail(403, "csrf_failed")
			}
			if o.name != "" {
				if !c.o.Reviewer() {
					return answer{}, core.Fail(403, "forbidden")
				}
				if err := c.o.Fresh(); err != nil {
					return answer{}, err
				}
			}
			if strings.Contains(r.Pattern, "{verification_id}") && !vrfR.MatchString(c.id) {
				return answer{}, core.Fail(404, "not_found")
			}
			if r.Method == http.MethodPost {
				if c.body, err = readBody(r); err != nil {
					return answer{}, err
				}
			}
			if o.name == "" {
				return o.run(c)
			}
			key := r.Header.Get("Idempotency-Key")
			if !idemR.MatchString(key) {
				return answer{}, &core.Problem{Status: 400, Code: "invalid_request", Detail: "Idempotency-Key"}
			}
			// the operator is part of what was asked: another one, with the same key, gets no stored answer
			fingerprint := a.Core.Keys.MAC("idempotency", r.URL.Path, c.o.ID, string(c.body))
			render := func(v any, err error) (int, []byte) {
				res, err := ok(http.StatusOK, v, err)
				if err != nil {
					res = a.fail(ctx, err)
				}
				return res.status, res.body
			}
			status, body, replayed, err := a.Core.Once(ctx, c.o.TenantID, o.name, key, fingerprint,
				a.Core.MayDecide(c.o, c.id), render, func(claimed context.Context) (int, []byte) {
					c.ctx = claimed
					res, err := o.run(c)
					if err != nil {
						res = a.fail(ctx, err)
					}
					return res.status, res.body
				})
			if err != nil {
				return answer{}, err
			}
			if replayed {
				w.Header().Set("Idempotent-Replayed", "true")
			}
			return answer{status, body}, nil
		}()
		if err != nil {
			out = a.fail(ctx, err)
		}
		if out.status == http.StatusNoContent {
			w.WriteHeader(out.status)
			return
		}
		send(w, out)
	}
}

func (a *API) operatorRoutes(mux *http.ServeMux) {
	s := a.Core
	// sign-in comes before there is a session: only the caller address limit applies
	mux.HandleFunc("POST /v1/operator/sessions/authorize", a.open(func(w http.ResponseWriter, r *http.Request) {
		out, err := func() (answer, error) {
			body, err := readBody(r)
			if err != nil {
				return answer{}, err
			}
			req, err := decode[struct {
				RedirectURI string `json:"redirect_uri"`
				FreshLogin  bool   `json:"fresh_login"`
			}](body)
			if err != nil {
				return answer{}, err
			}
			v, err := s.BeginSignIn(r.Context(), req.RedirectURI, req.FreshLogin)
			return ok(200, v, err)
		}()
		if err != nil {
			out = a.fail(r.Context(), err)
		}
		send(w, out)
	}))
	mux.HandleFunc("POST /v1/operator/sessions", a.open(func(w http.ResponseWriter, r *http.Request) {
		out, err := func() (answer, error) {
			body, err := readBody(r)
			if err != nil {
				return answer{}, err
			}
			req, err := decode[struct {
				State string `json:"state"`
				Code  string `json:"code"`
			}](body)
			if err != nil {
				return answer{}, err
			}
			if req.State == "" || len(req.State) > 128 || req.Code == "" || len(req.Code) > 2048 {
				return answer{}, &core.Problem{Status: 400, Code: "invalid_request", Detail: "body"}
			}
			v, err := s.CompleteSignIn(r.Context(), req.State, req.Code)
			return ok(201, v, err)
		}()
		if err != nil {
			out = a.fail(r.Context(), err)
		}
		send(w, out)
	}))
	mux.Handle("GET /v1/operator/sessions/current", a.operator(operatorOp{run: func(c operatorCall) (answer, error) {
		return ok(200, s.SessionView(c.o, c.token), nil)
	}}))
	mux.Handle("DELETE /v1/operator/sessions/current", a.operator(operatorOp{csrf: true, run: func(c operatorCall) (answer, error) {
		return answer{status: http.StatusNoContent}, s.SignOut(c.ctx, c.o)
	}}))
	mux.Handle("GET /v1/operator/verifications", a.operator(operatorOp{run: func(c operatorCall) (answer, error) {
		query := c.r.URL.Query()
		q := core.ListQuery{Status: query.Get("status"), Sort: query.Get("sort"), Cursor: query.Get("cursor"), Limit: 25}
		bad := func(name string) (answer, error) {
			return answer{}, &core.Problem{Status: 400, Code: "invalid_request", Detail: name}
		}
		if q.Sort == "" {
			q.Sort = "newest"
		}
		switch query.Get("review_state") {
		case "":
		case "pending":
			q.Pending = true
		default:
			return bad("review_state")
		}
		if v := query.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return bad("limit")
			}
			q.Limit = n
		}
		page, err := s.List(c.ctx, c.o, q)
		return ok(200, page, err)
	}}))
	mux.Handle("GET /v1/operator/verifications/{verification_id}", a.operator(operatorOp{run: func(c operatorCall) (answer, error) {
		v, err := s.Case(c.ctx, c.o, c.id)
		return ok(200, v, err)
	}}))
	mux.Handle("POST /v1/operator/verifications/{verification_id}/decision", a.operator(operatorOp{name: "decideReview",
		csrf: true, run: func(c operatorCall) (answer, error) {
			req, err := decode[core.DecisionRequest](c.body)
			if err != nil {
				return answer{}, err
			}
			v, err := s.Decide(c.ctx, c.o, c.id, req)
			return ok(200, v, err)
		}}))
	mux.Handle("POST /v1/operator/verifications/{verification_id}/block-evidence", a.operator(operatorOp{
		name: "blockEvidence", csrf: true, run: func(c operatorCall) (answer, error) {
			req, err := decode[core.BlockRequest](c.body)
			if err != nil {
				return answer{}, err
			}
			v, err := s.BlockEvidence(c.ctx, c.o, c.id, req)
			return ok(200, v, err)
		}}))
}
