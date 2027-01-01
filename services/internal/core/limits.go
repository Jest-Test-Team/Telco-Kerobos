package core

// Abuse limits (contract, "Rate limits"). Every counter lives in Postgres. An operation locks what it counts,
// works out every limit in its way, and either answers 429 with the one that has the longest wait, having
// counted and reserved nothing, or counts and goes on in the same transaction.

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// Rate is a request rate: PerSecond requests on average, Burst at once.
type Rate struct{ PerSecond, Burst int }

// Rates are the request rates of the contract. The other limits are not configurable.
type Rates struct{ Tenant, Caller, Proxy Rate }

func DefaultRates() Rates {
	return Rates{Tenant: Rate{50, 100}, Caller: Rate{100, 100}, Proxy: Rate{500, 500}}
}

const (
	numberResend   = 60 * time.Second
	hour           = time.Hour
	day            = 24 * time.Hour
	numberPerHour  = 5
	numberSlowed   = 2  // per hour, once
	numberSlowFrom = 10 // were sent in 24 h
	shareDaily     = 4  // of one number's sends, per initiator_ref or session_binding
	sharePerIP     = 3  // per hour
	sourceDaily    = 10 // sends per initiator_ref or session_binding, all numbers
	sourceIPHourly = 20
	startsPerIP    = 10 // per 10 minutes
	submitsPerIP   = 30 // per 10 minutes
	simPerNumber   = 10 // per hour
)

// scopes in the order of the contract's limit_scope list, which settles equal waits.
var scopes = []string{"tenant", "global", "number", "source", "ip", "destination", "code_checks"}

type block struct {
	scope string
	wait  time.Duration
}

type blocks []block

func (b *blocks) add(scope string, wait time.Duration) {
	if wait > 0 {
		*b = append(*b, block{scope, wait})
	}
}

// err is the 429 for the longest wait, or nil. Waits are compared as they are reported, in whole seconds.
func (b blocks) err() error {
	if len(b) == 0 {
		return nil
	}
	seconds := func(d time.Duration) int64 { return int64((d + time.Second - 1) / time.Second) }
	best := b[0]
	for _, x := range b[1:] {
		if a, c := seconds(x.wait), seconds(best.wait); a > c ||
			a == c && slices.Index(scopes, x.scope) < slices.Index(scopes, best.scope) {
			best = x
		}
	}
	return rateLimited(best.scope, best.wait)
}

// CountersError is a failure to read or write a counter. The request is refused: limits never fail open.
type CountersError struct{ Err error }

func (e CountersError) Error() string { return "limit counters unavailable: " + e.Err.Error() }
func (e CountersError) Unwrap() error { return e.Err }

func counters(err error) error {
	var p *Problem
	if err == nil || errors.As(err, &p) {
		return err
	}
	return CountersError{err}
}

// window is the times, oldest first, of what one limit has counted in the last 24 h.
type window []time.Time

// count is how many are still inside span at time t.
func (w window) count(span time.Duration, t time.Time) (n int) {
	for _, at := range w {
		if at.After(t.Add(-span)) {
			n++
		}
	}
	return n
}

// waitUntil is how long until ok holds, given that nothing more is counted meanwhile. ok only ever changes from
// false to true, and only at the instants when something leaves a window.
func waitUntil(at time.Time, ok func(time.Time) bool, spans []time.Duration, windows ...window) time.Duration {
	if ok(at) {
		return 0
	}
	var instants []time.Time
	for _, w := range windows {
		for _, e := range w {
			for _, s := range spans {
				if t := e.Add(s); t.After(at) {
					instants = append(instants, t)
				}
			}
		}
	}
	slices.SortFunc(instants, time.Time.Compare)
	for _, t := range instants {
		if ok(t) {
			return t.Sub(at)
		}
	}
	return spans[len(spans)-1]
}

// below waits until fewer than most of w are within span.
func below(w window, most int, span time.Duration, at time.Time) time.Duration {
	return waitUntil(at, func(t time.Time) bool { return w.count(span, t) < most }, []time.Duration{span}, w)
}

// key is one thing that a limit counts.
type key struct {
	scope string
	id    []byte
}

// lock serialises everyone who counts the same things, whichever replica they are on.
func lock(ctx context.Context, tx pgx.Tx, tenant string, keys ...key) error {
	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = "limit:" + tenant + ":" + k.scope + ":" + hex.EncodeToString(k.id)
	}
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(h) FROM (
		SELECT DISTINCT hashtextextended(n, 0) AS h FROM unnest($1::text[]) n ORDER BY 1) s`, names)
	return counters(err)
}

func events(ctx context.Context, tx pgx.Tx, tenant string, k key) (window, error) {
	rows, err := tx.Query(ctx, `SELECT at FROM tg.limit_events WHERE tenant_id = $1 AND scope = $2 AND limit_key = $3
		AND at > tg.clock() - interval '24 hours' ORDER BY at`, tenant, k.scope, k.id)
	if err != nil {
		return nil, counters(err)
	}
	w, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	return w, counters(err)
}

// count records one event under each key. ref is the send operation it counts, if any.
func count(ctx context.Context, tx pgx.Tx, tenant string, ref *string, keys ...key) error {
	for _, k := range keys {
		if _, err := tx.Exec(ctx, `INSERT INTO tg.limit_events (tenant_id, scope, limit_key, ref)
			VALUES ($1,$2,$3,$4::uuid)`, tenant, k.scope, k.id, ref); err != nil {
			return counters(err)
		}
	}
	return nil
}

// perWindow refuses when most events of k are within span, and counts this one otherwise.
func perWindow(ctx context.Context, tx pgx.Tx, tenant, scope string, k key, most int, span time.Duration, at time.Time) error {
	if err := lock(ctx, tx, tenant, k); err != nil {
		return err
	}
	w, err := events(ctx, tx, tenant, k)
	if err != nil {
		return err
	}
	var b blocks
	b.add(scope, below(w, most, span, at))
	if err := refuse(ctx, b); err != nil {
		return err
	}
	return count(ctx, tx, tenant, nil, k)
}

// sources are the three things that say who is acting. initiator is nil for a shared service ("svc:").
type sources struct{ initiator, session, address []byte }

func (s *Service) sources(tenant, initiatorRef, sessionBinding string, address []byte) sources {
	out := sources{session: s.Keys.MAC("sess", tenant, sessionBinding), address: address}
	if !isService(initiatorRef) {
		out.initiator = s.Keys.MAC("init", tenant, initiatorRef)
	}
	return out
}

func isService(initiatorRef string) bool { return len(initiatorRef) >= 4 && initiatorRef[:4] == "svc:" }

// coolings waits out every wrong-code cooldown on the number and on these sources.
func coolings(ctx context.Context, tx pgx.Tx, tenant, subscriber string, src sources, at time.Time, b *blocks) error {
	rows, err := tx.Query(ctx, `SELECT blocked_until FROM tg.cooldowns WHERE tenant_id = $1 AND blocked_until > $6 AND
		(scope = 'number_wrong' AND limit_key = uuid_send($2::uuid) OR scope = 'wrong_init' AND limit_key = $3
		 OR scope = 'wrong_sess' AND limit_key = $4 OR scope = 'wrong_ip' AND limit_key = $5)`,
		tenant, subscriber, src.initiator, src.session, src.address, at)
	if err != nil {
		return counters(err)
	}
	until, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	if err != nil {
		return counters(err)
	}
	for _, u := range until {
		b.add("code_checks", u.Sub(at))
	}
	return nil
}

// Gate counts a request against the caller address and, once it is known, the tenant (contract: 100/s and 50/s
// with a burst of 100). proxy is the trusted proxy the request came through, or "": since the caller address is
// then only what the proxy says, everything a proxy sends is also counted against the proxy itself. Nothing is
// counted when any of them is full. The addresses are what AddressKey gave.
func (s *Service) Gate(ctx context.Context, tenant, caller, proxy string) (refused Refusal, err error) {
	var kinds []string
	var keys [][]byte
	var intervals []int64
	var bursts []int32
	take := func(kind string, key []byte, r Rate) {
		kinds, keys = append(kinds, kind), append(keys, key)
		intervals = append(intervals, int64(time.Second/time.Microsecond)/int64(r.PerSecond))
		bursts = append(bursts, int32(r.Burst))
	}
	// the order in which every caller locks them
	if proxy != "" {
		take("ip", s.Keys.MAC("proxy", proxy), s.Rates.Proxy)
	}
	take("ip", s.Keys.MAC("caller", caller), s.Rates.Caller)
	if tenant != "" {
		take("tenant", []byte{}, s.Rates.Tenant)
	}
	err = s.tx(ctx, tenant, func(tx pgx.Tx) error {
		refused = Refusal{}
		rows, err := tx.Query(ctx, "SELECT scope, wait FROM tg.take_rate($1,$2,$3,$4)", kinds, keys, intervals, bursts)
		if err != nil {
			return err
		}
		var scope string
		var wait time.Duration
		_, err = pgx.ForEachRow(rows, []any{&scope, &wait}, func() error {
			refused.b.add(scope, wait)
			return nil
		})
		return err
	})
	return refused, counters(err)
}

// Refusal is what a request rate said. A refused request still runs the operations that have limits of their
// own, up to the point where those are read, so that the answer is the longest wait of them all. Nothing is
// counted or done after that point.
type Refusal struct{ b blocks }

func (r Refusal) Refused() bool { return len(r.b) > 0 }

// Err is the 429 of the request rate alone.
func (r Refusal) Err() error { return r.b.err() }

type refusalKey struct{}

func WithRefusal(ctx context.Context, r Refusal) context.Context {
	return context.WithValue(ctx, refusalKey{}, r)
}

// refuse is where an operation stops: at its own limits, joined with those of the request rate.
func refuse(ctx context.Context, b blocks) error {
	r, _ := ctx.Value(refusalKey{}).(Refusal)
	return append(slices.Clone(r.b), b...).err()
}
