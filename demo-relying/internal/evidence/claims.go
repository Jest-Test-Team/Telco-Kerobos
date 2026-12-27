package evidence

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"time"
	"unicode/utf8"
)

// Claims is the decoded payload, after it has passed the EvidenceClaims schema.
type Claims struct {
	Iss, Aud, Sub, Tid, Jti     string
	Iat, Exp                    int64
	Env, Purpose                string
	VerificationID              string
	TxnID, TxnDigest, Nonce     string
	Method, Possession          string
	Decision, DecisionSource    string
	DecisionReasons             []string
	Environments                []string // every environment in possession_check and signals
	SimSwapState, MismatchState string
}

var (
	audienceRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,63}$`)
	subRe      = regexp.MustCompile(`^psub_[A-Za-z0-9_-]{22}$`)
	tidRe      = regexp.MustCompile(`^ten_[0-9a-f]{32}$`)
	jtiRe      = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	vrfRe      = regexp.MustCompile(`^vrf_[0-9a-f]{32}$`)
	nonceRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{22,128}$`)

	purposes     = []string{"signup", "login", "transaction", "account_recovery", "number_change"}
	environments = []string{"mock", "production"}
	methods      = []string{"number_verification", "sms_otp", "voice_otp"}
	states       = []string{"detected", "not_detected", "not_checked", "unavailable"}
	signalWhy    = []string{"not_requested", "no_network_authorization", "unsupported_connection", "not_applicable",
		"timeout", "provider_error", "circuit_open", "insufficient_history", "window_not_supported",
		"stale_response", "mismatched_response"}
	decisionWhy = []string{"sim_swap_detected", "sim_swap_unavailable", "sim_swap_not_checked",
		"network_number_mismatch_detected", "network_number_mismatch_unavailable",
		"network_number_mismatch_not_checked", "tenant_policy", "review_approved", "review_rejected",
		"review_expired", "review_queue_full"}
)

// object checks an object against a closed member list and records the first
// thing wrong with it.
type object struct {
	name string
	m    map[string]any
	err  *error
}

func (o object) fail(format string, args ...any) {
	if *o.err == nil {
		*o.err = fmt.Errorf(o.name+": "+format, args...)
	}
}

func asObject(name string, v any, err *error, required, optional []string) object {
	m, ok := v.(map[string]any)
	o := object{name: name, m: m, err: err}
	if !ok {
		o.fail("not an object")
		return o
	}
	for _, k := range required {
		if _, ok := m[k]; !ok {
			o.fail("missing %q", k)
		}
	}
	for k := range m {
		if !slices.Contains(required, k) && !slices.Contains(optional, k) {
			o.fail("unknown member %q", k)
		}
	}
	return o
}

func (o object) has(k string) bool { _, ok := o.m[k]; return ok }

func (o object) str(k string) string {
	s, ok := o.m[k].(string)
	if !ok {
		o.fail("%q is not a string", k)
	}
	return s
}

func (o object) match(k string, re *regexp.Regexp) string {
	s := o.str(k)
	if !re.MatchString(s) {
		o.fail("%q has the wrong form", k)
	}
	return s
}

func (o object) enum(k string, allowed ...string) string {
	s := o.str(k)
	if !slices.Contains(allowed, s) {
		o.fail("%q has a value that is not allowed", k)
	}
	return s
}

func (o object) integer(k string) int64 {
	n, ok := o.m[k].(json.Number)
	if !ok {
		o.fail("%q is not a number", k)
		return 0
	}
	i, err := n.Int64()
	if err != nil {
		o.fail("%q is not an integer", k)
	}
	return i
}

func (o object) dateTime(k string) {
	if _, err := time.Parse(time.RFC3339Nano, o.str(k)); err != nil {
		o.fail("%q is not a date-time", k)
	}
}

func (o object) shortString(k string, max int) {
	if utf8.RuneCountInString(o.str(k)) > max {
		o.fail("%q is too long", k)
	}
}

func parseSignal(name string, v any, err *error) (state, env string) {
	o := asObject(name, v, err, []string{"state"},
		[]string{"reason", "source", "environment", "observed_at", "window_hours"})
	state = o.enum("state", states...)
	answered := state == "detected" || state == "not_detected"
	if !answered && !o.has("reason") {
		o.fail("reason is required for state %s", state)
	}
	if (answered || state == "unavailable") &&
		(!o.has("source") || !o.has("environment") || !o.has("observed_at")) {
		o.fail("source, environment and observed_at are required for state %s", state)
	}
	if o.has("reason") {
		o.enum("reason", signalWhy...)
	}
	if o.has("source") {
		o.shortString("source", 64)
	}
	if o.has("environment") {
		env = o.enum("environment", environments...)
	}
	if o.has("observed_at") {
		o.dateTime("observed_at")
	}
	if o.has("window_hours") {
		if h := o.integer("window_hours"); h < 1 || h > 2400 {
			o.fail("window_hours is out of range")
		}
	}
	return state, env
}

// parseClaims applies the EvidenceClaims schema of docs/api/openapi.yaml.
func parseClaims(payload []byte) (*Claims, error) {
	v, perr := parseStrict(payload)
	if perr != nil {
		return nil, perr
	}
	var err error
	o := asObject("claims", v, &err, []string{"iss", "aud", "sub", "tid", "jti", "iat", "exp", "env", "purpose",
		"verification_id", "txn_id", "txn_digest", "nonce", "method", "possession", "possession_check",
		"signals", "decision", "decision_source", "decision_reasons", "policy_version", "crypto_profile"}, nil)
	if err != nil {
		return nil, err
	}
	c := &Claims{
		Iss: o.str("iss"), Aud: o.match("aud", audienceRe), Sub: o.match("sub", subRe),
		Tid: o.match("tid", tidRe), Jti: o.match("jti", jtiRe),
		Iat: o.integer("iat"), Exp: o.integer("exp"),
		Env: o.enum("env", environments...), Purpose: o.enum("purpose", purposes...),
		VerificationID: o.match("verification_id", vrfRe),
		TxnID:          o.str("txn_id"), TxnDigest: o.str("txn_digest"),
		Nonce: o.match("nonce", nonceRe), Method: o.enum("method", methods...),
		Possession: o.enum("possession", "verified"), Decision: o.enum("decision", "allow"),
		DecisionSource: o.enum("decision_source", "policy", "manual_review"),
	}
	if u, uerr := url.Parse(c.Iss); uerr != nil || u.Scheme == "" {
		o.fail("iss is not a URI")
	}
	if o.integer("policy_version") < 1 {
		o.fail("policy_version must be at least 1")
	}
	o.enum("crypto_profile", Profile)

	pc := asObject("possession_check", o.m["possession_check"], &err,
		[]string{"source", "environment", "observed_at"}, []string{"code_checked_by"})
	pc.shortString("source", 64)
	c.Environments = append(c.Environments, pc.enum("environment", environments...))
	pc.dateTime("observed_at")
	if pc.has("code_checked_by") {
		pc.enum("code_checked_by", "telcoguard", "provider")
	}

	sig := asObject("signals", o.m["signals"], &err, []string{"sim_swap", "network_number_mismatch"}, nil)
	var envA, envB string
	c.SimSwapState, envA = parseSignal("signals.sim_swap", sig.m["sim_swap"], &err)
	c.MismatchState, envB = parseSignal("signals.network_number_mismatch", sig.m["network_number_mismatch"], &err)
	for _, e := range []string{envA, envB} {
		if e != "" {
			c.Environments = append(c.Environments, e)
		}
	}

	reasons, ok := o.m["decision_reasons"].([]any)
	if !ok {
		return nil, errors.New("claims: decision_reasons is not an array")
	}
	for _, r := range reasons {
		s, ok := r.(string)
		if !ok || !slices.Contains(decisionWhy, s) {
			o.fail("decision_reasons has a value that is not allowed")
		}
		c.DecisionReasons = append(c.DecisionReasons, s)
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}
