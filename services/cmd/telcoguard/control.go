//go:build demo

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// What the next call to a message stub can be told to do, besides answering as it would.
var faults = []string{"accepted", "rejected", "not_sent", "ambiguous", "slow", "crash_before", "crash_after"}

// received is one request a stub got: never a number or a code.
type received struct {
	Operation string    `json:"operation_id"`
	Attempt   int       `json:"attempt"`
	At        time.Time `json:"at"`
}

type controls struct {
	mu   sync.Mutex
	next []string
	got  []received
}

type faulty struct {
	provider.CodeSender
	c *controls
}

func (f faulty) Send(ctx context.Context, op provider.SendOp) provider.SendOutcome {
	f.c.mu.Lock()
	f.c.got = append(f.c.got, received{op.OperationID, op.Attempt, time.Now().UTC()})
	how := ""
	if len(f.c.next) > 0 {
		how, f.c.next = f.c.next[0], f.c.next[1:]
	}
	f.c.mu.Unlock()
	die := func() {
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGKILL)
		select {}
	}
	switch how {
	case "rejected":
		return provider.Rejected
	case "not_sent":
		return provider.NotSent
	case "ambiguous":
		return provider.Ambiguous
	case "slow": // delivered, but the answer comes after anybody stopped waiting
		f.CodeSender.Send(ctx, op)
		<-ctx.Done()
		time.Sleep(time.Second)
		return provider.Accepted
	case "crash_before":
		die()
	case "crash_after":
		f.CodeSender.Send(ctx, op)
		die()
	}
	return f.CodeSender.Send(ctx, op)
}

// controlled wraps the message stubs and serves their control port: POST /faults {"next":[...]} and GET /requests.
// It is for tests on this machine; a request a web page could send is refused.
func controlled(address string, b adapter.Backend, log *slog.Logger) (adapter.Backend, func(), error) {
	if err := config.Loopback(address); err != nil {
		return b, nil, fmt.Errorf("refusing to start: control address: %w", err)
	}
	c := &controls{got: []received{}}
	if b.SMS != nil {
		b.SMS = faulty{b.SMS, c}
	}
	if b.Voice != nil {
		b.Voice = faulty{b.Voice, c}
	}
	m := http.NewServeMux()
	m.HandleFunc("GET /requests", func(w http.ResponseWriter, _ *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(c.got)
	})
	m.HandleFunc("POST /faults", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Next []string `json:"next"`
		}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
		d.DisallowUnknownFields()
		if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Origin") != "" || d.Decode(&body) != nil ||
			slices.ContainsFunc(body.Next, func(f string) bool { return !slices.Contains(faults, f) }) {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.next = append(c.next, body.Next...)
		w.WriteHeader(http.StatusNoContent)
	})
	l, err := net.Listen("tcp", address)
	if err != nil {
		return b, nil, err
	}
	if err := config.Loopback(l.Addr().String()); err != nil {
		l.Close()
		return b, nil, fmt.Errorf("refusing to start: %w", err)
	}
	server := &http.Server{Handler: m, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 5 * time.Second, MaxHeaderBytes: 4 << 10}
	go func() { _ = server.Serve(l) }()
	log.Warn("control port open: this adapter can be told to fail", "control", l.Addr().String())
	return b, func() { _ = server.Close() }, nil
}
