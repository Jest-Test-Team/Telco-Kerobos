package core

import (
	"context"
	"errors"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nyaruka/phonenumbers"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/policy"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider/mock"
)

type Transaction struct {
	ID        string     `json:"id"`
	Digest    string     `json:"digest"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type StartRequest struct {
	PhoneNumber          string      `json:"phone_number"`
	Country              *string     `json:"country"`
	Methods              []string    `json:"methods"`
	NetworkAuthorization *string     `json:"network_authorization"`
	Purpose              string      `json:"purpose"`
	Audience             string      `json:"audience"`
	Transaction          Transaction `json:"transaction"`
	EndUserRef           *string     `json:"end_user_ref"`
	InitiatorRef         string      `json:"initiator_ref"`
	SessionBinding       string      `json:"session_binding"`
	EndUserIP            string      `json:"end_user_ip"`
	Locale               *string     `json:"locale"`
	DemoScenario         *string     `json:"demo_scenario"`
}

var (
	purposes  = []string{"signup", "login", "transaction", "account_recovery", "number_change"}
	methods   = []string{"number_verification", "sms_otp", "voice_otp"}
	audienceR = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,63}$`)
	txnIDR    = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	b64R      = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	refR      = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
	countryR  = regexp.MustCompile(`^[A-Z]{2}$`)
)

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (r *StartRequest) check() error {
	switch {
	case r.PhoneNumber == "" || len(r.PhoneNumber) > 32:
		return invalid("phone_number")
	case r.Country != nil && !countryR.MatchString(*r.Country):
		return invalid("country")
	case len(r.Methods) == 0:
		return invalid("methods")
	case !slices.Contains(purposes, r.Purpose):
		return invalid("purpose")
	case !audienceR.MatchString(r.Audience):
		return invalid("audience")
	case !txnIDR.MatchString(r.Transaction.ID) || !b64R.MatchString(r.Transaction.Digest):
		return invalid("transaction")
	case r.EndUserRef != nil && !refR.MatchString(*r.EndUserRef):
		return invalid("end_user_ref")
	case !refR.MatchString(r.InitiatorRef):
		return invalid("initiator_ref")
	case !b64R.MatchString(r.SessionBinding):
		return invalid("session_binding")
	case r.NetworkAuthorization != nil && len(*r.NetworkAuthorization) > 4096:
		return invalid("network_authorization")
	case r.Locale != nil && *r.Locale != "en" && *r.Locale != "zh-Hant-TW":
		return invalid("locale")
	}
	seen := map[string]bool{}
	for _, m := range r.Methods {
		if !slices.Contains(methods, m) || seen[m] {
			return invalid("methods")
		}
		seen[m] = true
	}
	if r.DemoScenario != nil {
		s := *r.DemoScenario
		if phase, ok := mock.Later[s]; ok {
			return invalid("demo_scenario " + s + " is not implemented in this build: " + phase)
		}
		if !mock.Known[s] {
			return invalid("demo_scenario")
		}
		network := strings.HasPrefix(s, "network_") || s == "unsupported_connection"
		if network && !seen["number_verification"] {
			return invalid("demo_scenario " + s + " needs the method number_verification")
		}
	}
	return nil
}

type phone struct{ e164, masked, region string }

// normalise turns input into E.164. The Ofcom drama range 07700 900000-999 is reserved and therefore not
// "valid" to numbering metadata; it is allowed here because every provider is simulated.
func normalise(number, country string) (phone, error) {
	n, err := phonenumbers.Parse(number, country)
	if err != nil {
		return phone{}, Fail(422, "invalid_number")
	}
	e164 := phonenumbers.Format(n, phonenumbers.E164)
	region := phonenumbers.GetRegionCodeForNumber(n)
	switch {
	case strings.HasPrefix(e164, "+447700900") && len(e164) == 13:
		region = "GB"
	case !phonenumbers.IsValidNumber(n):
		return phone{}, Fail(422, "invalid_number")
	}
	// premium and non-mobile ranges, where numbering metadata identifies them
	switch phonenumbers.GetNumberType(n) {
	case phonenumbers.PREMIUM_RATE, phonenumbers.SHARED_COST, phonenumbers.FIXED_LINE, phonenumbers.TOLL_FREE,
		phonenumbers.VOIP, phonenumbers.PAGER, phonenumbers.UAN, phonenumbers.VOICEMAIL:
		return phone{}, Fail(422, "unsupported_number")
	}
	nsn := phonenumbers.GetNationalSignificantNumber(n)
	if len(nsn) < 4 {
		return phone{}, Fail(422, "invalid_number")
	}
	cc := strings.TrimSuffix(e164[1:], nsn)
	return phone{e164, "+" + cc + " " + strings.Repeat("•", len(nsn)-3) + " " + nsn[len(nsn)-3:], region}, nil
}

// subscriber finds the number by keyed hash, creating it on first sight, and leaves its row locked.
func (s *Service) subscriber(ctx context.Context, tx pgx.Tx, tenant, e164 string) (string, error) {
	mac := s.Keys.MAC("lookup", tenant, e164)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('lookup:' || encode($1,'hex'), 0))", mac); err != nil {
		return "", err
	}
	var id string
	err := tx.QueryRow(ctx, `SELECT subscriber_id::text FROM tg.subscriber_lookups
		WHERE tenant_id = $1 AND key_version = 1 AND number_hmac = $2`, tenant, mac).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.QueryRow(ctx, "SELECT gen_random_uuid()::text").Scan(&id); err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO tg.subscribers (tenant_id, subscriber_id) VALUES ($1,$2)", tenant, id); err != nil {
			return "", err
		}
		_, err = tx.Exec(ctx, `INSERT INTO tg.subscriber_lookups (tenant_id, key_version, number_hmac, subscriber_id)
			VALUES ($1, 1, $2, $3)`, tenant, mac, id)
		return id, err
	}
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, "UPDATE tg.subscribers SET last_seen_at = tg.clock() WHERE tenant_id = $1 AND subscriber_id = $2", tenant, id)
	return id, err
}

// Start creates a verification and, when asked, tries the network first. Nothing is sent here.
func (s *Service) Start(ctx context.Context, p Principal, r StartRequest) (*View, error) {
	ctx, cancel := context.WithTimeout(ctx, s.Timeouts.Start)
	defer cancel()
	if err := r.check(); err != nil {
		return nil, err
	}
	ip, err := netip.ParseAddr(r.EndUserIP)
	if err != nil || ip.Zone() != "" {
		return nil, invalid("end_user_ip")
	}
	num, err := normalise(r.PhoneNumber, deref(r.Country))
	if err != nil {
		return nil, err
	}
	claim := claimFrom(ctx)
	id := claim.ref()
	if id == "" { // otherwise an earlier attempt created it and died: take it from there
		id = "vrf_" + randomHex(16)
		if err := s.create(ctx, p, r, id, num, ip); err != nil {
			return nil, err
		}
	}
	crashPoint("start.created")
	return s.proveByNetwork(ctx, p, r, id, num)
}

// create writes the verification and counts the start, together.
func (s *Service) create(ctx context.Context, p Principal, r StartRequest, id string, num phone, ip netip.Addr) error {
	script := deref(r.DemoScenario)
	ref := "TG-" + strings.ToUpper(randomHex(4))
	locale := "en"
	if r.Locale != nil {
		locale = *r.Locale
	}
	address := s.Keys.MAC("ip", p.TenantID, AddressKey(ip))
	return s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		var known bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM tg.audiences WHERE tenant_id=$1 AND audience=$2)",
			p.TenantID, r.Audience).Scan(&known); err != nil {
			return err
		}
		if !known {
			return Fail(422, "unknown_audience")
		}
		rules, err := loadRules(ctx, tx, p.TenantID, r.Purpose, 0)
		if err != nil {
			return err
		}
		if !slices.Contains(rules.Countries, num.region) {
			return Fail(422, "unsupported_number")
		}
		var allowed []string
		for _, m := range r.Methods {
			if slices.Contains(rules.Methods, m) {
				allowed = append(allowed, m)
			}
		}
		if len(allowed) == 0 {
			return invalid("no requested method is allowed for this purpose")
		}
		at, err := now(ctx, tx)
		if err != nil {
			return err
		}
		txnExpires := at.Add(30 * time.Minute)
		if e := r.Transaction.ExpiresAt; e != nil {
			if !e.After(at) || e.After(at.Add(24*time.Hour)) {
				return invalid("transaction.expires_at")
			}
			txnExpires = *e
		}
		lifetime := 15 * time.Minute
		if script == "verification_expires_quickly" {
			lifetime = 20 * time.Second
		}
		if script == "rate_limited" { // the simulation's refusal: nothing is counted
			return refuse(ctx, blocks{{"ip", 5 * time.Minute}})
		}
		if err := perWindow(ctx, tx, p.TenantID, "ip", key{"start_ip", address}, startsPerIP, 10*time.Minute, at); err != nil {
			return err
		}
		subscriber, err := s.subscriber(ctx, tx, p.TenantID, num.e164)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE tg.subscribers SET has_verification = true WHERE tenant_id=$1 AND subscriber_id=$2",
			p.TenantID, subscriber); err != nil {
			return err
		}
		unchecked := evidence.Signal{State: "not_checked", Reason: "not_requested"}
		_, err = tx.Exec(ctx, `INSERT INTO tg.verifications (tenant_id, verification_id, subscriber_id, purpose,
			audience, status, locale, methods, signals, network_check, policy_version, session_binding, initiator_ref,
			end_user_ip_hmac, end_user_ref, txn_id, txn_digest, txn_expires_at, phone_masked, phone_ciphertext,
			phone_key_version, provider_mode, support_reference, created_at, expires_at)
			VALUES ($1,$2,$3,$4,$5,'checking_network',$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,1,'mock',$20,$21,$22)`,
			p.TenantID, id, subscriber, r.Purpose, r.Audience, locale, allowed,
			evidence.Signals{SimSwap: unchecked, Mismatch: unchecked},
			networkCheck{Result: "not_checked", Reason: "not_requested"}, rules.Version, r.SessionBinding, r.InitiatorRef,
			address, r.EndUserRef, r.Transaction.ID, r.Transaction.Digest,
			txnExpires, num.masked, s.Keys.Seal("phone", []byte(num.e164), p.TenantID+"/"+id), ref, at, at.Add(lifetime))
		if err != nil {
			return err
		}
		if script != "" {
			if _, err := tx.Exec(ctx, "INSERT INTO mock.scenarios (tenant_id, verification_id, scenario) VALUES ($1,$2,$3)",
				p.TenantID, id, script); err != nil {
				return err
			}
		}
		return claimFrom(ctx).mark(ctx, tx, id)
	})
}

// proveByNetwork asks the providers about a new verification and writes what they say. It sends nothing, so it
// may be run again for a verification whose first attempt died.
func (s *Service) proveByNetwork(ctx context.Context, p Principal, r StartRequest, id string, num phone) (*View, error) {
	var allowed []string
	var script, status string
	var window int
	var mismatchDenies bool
	err := s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		v, err := load(ctx, tx, p.TenantID, id, false)
		if err != nil {
			return err
		}
		at, err := now(ctx, tx)
		if err != nil {
			return err
		}
		v.expire(at)
		allowed, script, status = v.Methods, v.script, v.Status
		rules, err := loadRules(ctx, tx, p.TenantID, v.Purpose, v.PolicyVersion)
		if err != nil {
			return err
		}
		mismatchDenies = rules.MismatchOutcome == policy.Deny
		return tx.QueryRow(ctx, "SELECT sim_swap_window_hours FROM tg.tenants WHERE tenant_id=$1", p.TenantID).Scan(&window)
	})
	if err != nil {
		return nil, err
	}

	// provider calls happen outside any transaction
	target := provider.Target{Tenant: p.TenantID, VerificationID: id, Number: num.e164, Script: script}
	var network *provider.NetworkResult
	var sim *provider.SimSwapResult
	if status == "checking_network" {
		if slices.Contains(allowed, "number_verification") {
			n := s.Providers.Network
			res := call(ctx, s.Timeouts.Network, func(ctx context.Context) provider.NetworkResult {
				return n.VerifyNumber(ctx, provider.NetworkOp{Target: target, Authorization: deref(r.NetworkAuthorization)})
			}, provider.NetworkResult{Result: "unavailable", Reason: "timeout", Source: n.ID(), Environment: n.Environment()})
			network = &res
		}
		// The SIM swap check is made at start for every method, unless the network answer alone already ends it.
		confirmed := network != nil && network.Result == "confirmed"
		canSend := slices.Contains(allowed, "sms_otp") || slices.Contains(allowed, "voice_otp")
		if confirmed || canSend && !(mismatchDenies && network != nil && network.Result == "not_confirmed") {
			got := s.checkSim(ctx, target, window)
			sim = &got
		}
	}
	crashPoint("start.checked")

	// the request may be out of time; what was learnt is still written
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var view *View
	err = s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		v, err := load(ctx, tx, p.TenantID, id, false)
		if err != nil {
			return err
		}
		if err := lockSubscriber(ctx, tx, p.TenantID, v.Subscriber); err != nil {
			return err
		}
		at, err := now(ctx, tx)
		if err != nil {
			return err
		}
		var answer *simAnswer
		if sim != nil {
			a := judgeSim(*sim, window, at)
			answer = &a
			if err := remember(ctx, tx, v.Subscriber, a); err != nil {
				return err
			}
		}
		if v, err = load(ctx, tx, p.TenantID, id, true); err != nil {
			return err
		}
		if v.Status == "checking_network" && status == "checking_network" && v.Expires.After(at) {
			if err := s.afterNetwork(ctx, tx, v, network, answer, at); err != nil {
				return err
			}
		}
		if view, err = s.view(ctx, tx, p.TenantID, id); err != nil {
			return err
		}
		return claimFrom(ctx).finish(ctx, tx, view, nil)
	})
	if err != nil {
		return nil, err
	}
	crashPoint("start.committed")
	return view, nil
}

// afterNetwork turns the network answer into the signal, the check shown to the person and the next status.
func (s *Service) afterNetwork(ctx context.Context, tx pgx.Tx, v *verification, n *provider.NetworkResult, sim *simAnswer, at time.Time) error {
	confirmed := false
	if n != nil {
		res, reason := n.Result, n.Reason
		observed := n.ObservedAt.UTC().Truncate(time.Microsecond)
		bad := usable(&observed, at)
		signalReason := reason
		switch {
		case bad != "":
			res, reason, signalReason = "unavailable", "provider_error", bad
			if bad == "mismatched_response" {
				reason = bad
			}
		case res != "confirmed" && res != "not_confirmed" && res != "not_checked" && res != "unavailable":
			res, reason, signalReason = "unavailable", "provider_error", "provider_error"
		}
		sig := evidence.Signal{Source: n.Source, Environment: n.Environment, ObservedAt: &observed}
		switch res {
		case "confirmed":
			sig.State, reason, confirmed = "not_detected", "", true
		case "not_confirmed":
			sig.State, reason = "detected", ""
		case "unavailable":
			sig.State, sig.Reason = "unavailable", signalReason
		default:
			sig = evidence.Signal{State: "not_checked", Reason: signalReason}
		}
		v.Signals.Mismatch = sig
		v.Network = networkCheck{Result: res, Reason: reason, Source: n.Source, Environment: n.Environment, ObservedAt: &observed}
		if res != "not_checked" {
			v.observed(&observed)
		}
	}
	number := "number_verification"
	if sim != nil {
		v.Signals.SimSwap = sim.Signal
	}
	if confirmed {
		if sim == nil {
			return errors.New("network confirmed without a SIM swap answer")
		}
		v.Method = &number
		v.observed(sim.ObservedAt)
		v.observed(&at)
		return s.decide(ctx, tx, v, false, true, at)
	}
	canSend := slices.Contains(v.Methods, "sms_otp") || slices.Contains(v.Methods, "voice_otp")
	// Possession is not proven: a detection, remembered or new, or the tenant's own rule, can end it here.
	if err := s.decide(ctx, tx, v, sim == nil, false, at); err != nil || !v.inProgress() {
		return err
	}
	if canSend {
		v.Status = "code_available"
		return save(ctx, tx, v)
	}
	// no way left to prove possession
	v.Method, v.Completed, v.Phone = &number, &at, nil
	if v.Network.Result == "not_confirmed" {
		v.Status, v.Possession = "failed", "not_verified"
	} else {
		v.Status = "unavailable"
	}
	return save(ctx, tx, v)
}
