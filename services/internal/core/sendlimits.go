package core

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// sendKeys are everything one code send is counted under.
type sendKeys struct {
	number      key
	shares      []key // of this number's sends, per initiator_ref, session_binding and end_user_ip
	shareIsIP   []bool
	all         []key // of all sends from one source
	allIsIP     []bool
	destination key
	sources     sources
}

func (s *Service) sendKeys(v *verification, number string) sendKeys {
	sub := []byte(v.Subscriber)
	k := sendKeys{number: key{"number_send", sub},
		destination: key{"dest_send", s.Keys.MAC("prefix", v.Tenant, prefix(number))},
		sources:     s.sources(v.Tenant, v.InitiatorRef, v.SessionBinding, v.AddressHMAC)}
	for _, x := range []struct {
		kind string
		id   []byte
		ip   bool
	}{{"init", k.sources.initiator, false}, {"sess", k.sources.session, false}, {"ip", k.sources.address, true}} {
		if x.id == nil {
			continue
		}
		k.shares = append(k.shares, key{"share_" + x.kind, s.Keys.MAC("share", v.Tenant, v.Subscriber, x.kind, string(x.id))})
		k.shareIsIP = append(k.shareIsIP, x.ip)
		k.all = append(k.all, key{"send_" + x.kind, x.id})
		k.allIsIP = append(k.allIsIP, x.ip)
	}
	return k
}

// prefix is what a velocity block covers: the number without its last four digits.
func prefix(e164 string) string { return e164[:max(len(e164)-4, 0)] }

func (k sendKeys) keys() []key {
	return append(append(append([]key{k.number}, k.shares...), k.all...), k.destination)
}

// sendBlocks reads every limit a send of this verification would have to pass, except spend and destination.
// The caller holds the subscriber row and the locks of k.
func sendBlocks(ctx context.Context, tx pgx.Tx, v *verification, k sendKeys, at time.Time) (blocks, error) {
	var b blocks
	if err := coolings(ctx, tx, v.Tenant, v.Subscriber, k.sources, at, &b); err != nil {
		return nil, err
	}
	number, err := events(ctx, tx, v.Tenant, k.number)
	if err != nil {
		return nil, err
	}
	// the number's hourly limit falls once many codes were sent in a day
	perHour := func(t time.Time) int {
		if number.count(day, t) >= numberSlowFrom {
			return numberSlowed
		}
		return numberPerHour
	}
	if len(number) > 0 {
		b.add("number", number[len(number)-1].Add(numberResend).Sub(at))
	}
	b.add("number", waitUntil(at, func(t time.Time) bool { return number.count(hour, t) < perHour(t) },
		[]time.Duration{hour, day}, number))
	for i, share := range k.shares {
		w, err := events(ctx, tx, v.Tenant, share)
		if err != nil {
			return nil, err
		}
		b.add("source", waitUntil(at, func(t time.Time) bool {
			if k.shareIsIP[i] {
				return w.count(hour, t) < sharePerIP
			}
			most := 2
			if perHour(t) == numberSlowed {
				most = 1
			}
			return w.count(hour, t) < most && w.count(day, t) < shareDaily
		}, []time.Duration{hour, day}, w, number))
	}
	for i, all := range k.all {
		w, err := events(ctx, tx, v.Tenant, all)
		if err != nil {
			return nil, err
		}
		if k.allIsIP[i] {
			b.add("source", below(w, sourceIPHourly, hour, at))
		} else {
			b.add("source", below(w, sourceDaily, day, at))
		}
	}
	return b, nil
}

// priced gives the most a message to this country can cost, and which senders have a price for it. Senders without
// one are not used.
func (s *Service) priced(ctx context.Context, tx pgx.Tx, channel, country string,
	senders []provider.CodeSender) (ids []string, cost int, err error) {
	for _, sender := range senders {
		var c int
		err := tx.QueryRow(ctx, `SELECT max_cost_minor FROM tg.prices WHERE adapter_id = $1 AND channel = $2
			AND country = $3`, sender.ID(), channel, country).Scan(&c)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, 0, counters(err)
		}
		ids, cost = append(ids, sender.ID()), max(cost, c)
	}
	return ids, cost, nil
}

var errKilled = &Problem{Status: 503, Code: "service_unavailable"}

// errUncounted: this copy could not raise the counter mark for a while, so it cannot tell that the database it
// counts in is the newest one.
var errUncounted = &Problem{Status: 503, Code: "service_unavailable", RetryAfter: 5}

func (s *Service) counting() bool { return s.Counters == nil || s.Counters.Fresh() }

// spendBlocks reserves the money for an operation, or says which caps are in the way. With commit false it only
// looks; either way the budget rows stay locked until the transaction ends.
func spendBlocks(ctx context.Context, tx pgx.Tx, operation, country string, cost int, commit bool) (blocks, error) {
	rows, err := tx.Query(ctx, "SELECT scope, wait FROM tg.reserve_spend($1,$2,$3,$4)", operation, country, cost, commit)
	if err != nil {
		return nil, counters(err)
	}
	var b blocks
	var scope string
	var wait *time.Duration
	var killed []string
	_, err = pgx.ForEachRow(rows, []any{&scope, &wait}, func() error {
		if wait == nil {
			killed = append(killed, scope)
		} else {
			b.add(scope, *wait)
		}
		return nil
	})
	if err == nil && slices.Contains(killed, "kill_switch") {
		return nil, errKilled
	}
	return b, counters(err)
}
