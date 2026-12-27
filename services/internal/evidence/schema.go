package evidence

import (
	"math"
	"net/url"
	"regexp"
	"slices"
	"time"
)

// The contract's EvidenceClaims schema, checked on the decoded payload as it is: presence, type and value. Unknown
// and repeated members are refused where the payload is decoded.
var (
	audienceForm     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,63}$`)
	subjectForm      = regexp.MustCompile(`^psub_[A-Za-z0-9_-]{22}$`)
	tenantForm       = regexp.MustCompile(`^ten_[0-9a-f]{32}$`)
	jtiForm          = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	verificationForm = regexp.MustCompile(`^vrf_[0-9a-f]{32}$`)
	nonceForm        = regexp.MustCompile(`^[A-Za-z0-9_-]{22,128}$`)

	environments    = []string{"mock", "production"}
	signalStates    = []string{"detected", "not_detected", "not_checked", "unavailable"}
	signalReasons   = []string{"not_requested", "no_network_authorization", "unsupported_connection", "not_applicable", "timeout", "provider_error", "circuit_open", "insufficient_history", "window_not_supported", "stale_response", "mismatched_response"}
	decisionReasons = []string{"sim_swap_detected", "sim_swap_unavailable", "sim_swap_not_checked", "network_number_mismatch_detected", "network_number_mismatch_unavailable", "network_number_mismatch_not_checked", "tenant_policy", "review_approved", "review_rejected", "review_expired", "review_queue_full"}
)

// rule says whether a member's value is right.
type rule func(any) bool

func str(ok func(string) bool) rule {
	return func(v any) bool { s, is := v.(string); return is && ok(s) }
}
func matching(r *regexp.Regexp) rule { return str(r.MatchString) }
func oneOf(values ...string) rule {
	return str(func(s string) bool { return slices.Contains(values, s) })
}
func integer(least, most float64) rule {
	return func(v any) bool { n, is := v.(float64); return is && n == math.Trunc(n) && n >= least && n <= most }
}

var (
	text     = str(func(s string) bool { return s != "" })
	source   = str(func(s string) bool { return len([]rune(s)) <= 64 })
	dateTime = str(func(s string) bool { _, err := time.Parse(time.RFC3339Nano, s); return err == nil })
)

// object checks that every required member is there and every member that is there is right.
func object(v any, required []string, members map[string]rule) bool {
	o, is := v.(map[string]any)
	if !is {
		return false
	}
	for _, name := range required {
		if _, there := o[name]; !there {
			return false
		}
	}
	for name, value := range o {
		if r := members[name]; r == nil || !r(value) {
			return false
		}
	}
	return true
}

func signal(v any) bool {
	o, _ := v.(map[string]any)
	required := []string{"state"}
	switch o["state"] {
	case "detected", "not_detected":
		required = append(required, "source", "environment", "observed_at")
	case "unavailable":
		required = append(required, "reason", "source", "environment", "observed_at")
	default:
		required = append(required, "reason")
	}
	return object(v, required, map[string]rule{"state": oneOf(signalStates...), "reason": oneOf(signalReasons...),
		"source": source, "environment": oneOf(environments...), "observed_at": dateTime, "window_hours": integer(1, 2400)})
}

func claimsSchema(payload map[string]any) bool {
	members := map[string]rule{
		"iss": str(func(s string) bool { u, err := url.Parse(s); return err == nil && u.IsAbs() }),
		"aud": matching(audienceForm), "sub": matching(subjectForm), "tid": matching(tenantForm), "jti": matching(jtiForm),
		"iat": integer(1, 1<<52), "exp": integer(1, 1<<52), "env": oneOf(environments...),
		"purpose":         oneOf("signup", "login", "transaction", "account_recovery", "number_change"),
		"verification_id": matching(verificationForm), "txn_id": text,
		"txn_digest": str(func(s string) bool { return s != "" && IsBase64URL(s) }), "nonce": matching(nonceForm),
		"method":     oneOf("number_verification", "sms_otp", "voice_otp"),
		"possession": oneOf("verified"),
		"possession_check": func(v any) bool {
			return object(v, []string{"source", "environment", "observed_at"}, map[string]rule{
				"code_checked_by": oneOf("telcoguard", "provider"), "source": source,
				"environment": oneOf(environments...), "observed_at": dateTime})
		},
		"signals": func(v any) bool {
			return object(v, []string{"sim_swap", "network_number_mismatch"},
				map[string]rule{"sim_swap": signal, "network_number_mismatch": signal})
		},
		"decision": oneOf("allow"), "decision_source": oneOf("policy", "manual_review"),
		"decision_reasons": func(v any) bool {
			list, is := v.([]any)
			return is && !slices.ContainsFunc(list, func(x any) bool { return !oneOf(decisionReasons...)(x) })
		},
		"policy_version": integer(1, 1<<31), "crypto_profile": oneOf(Profile),
	}
	required := make([]string, 0, len(members))
	for name := range members {
		required = append(required, name)
	}
	return object(payload, required, members)
}
