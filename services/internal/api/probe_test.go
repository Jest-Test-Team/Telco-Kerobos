package api_test

import (
	"context"
	"crypto/tls"
	network "net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/router"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// hanging is an adapter that takes connections and never answers; asked counts them.
func hanging(name string, asked *atomic.Int32) *adapter.Client {
	return &adapter.Client{Name: name, URL: "https://127.0.0.1:1", TLS: &tls.Config{},
		Dial: func(ctx context.Context, _, _ string) (network.Conn, error) {
			asked.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		}}
}

// dueCircuit opens the SMS circuit of an adapter and lets its 30 s pass.
func dueCircuit(e *testenv.Env, id string) {
	e.T.Helper()
	for _, n := range []string{"1", "2", "3", "4", "5"} {
		slot, err := e.Svc.Router.Acquire(context.Background(), id, "code_delivery:sms", "x", nil)
		if err != nil {
			e.T.Fatal(err)
		}
		slot.Report(router.Failure, router.Subject{Verification: n, Number: n})
		slot.Release()
	}
	e.Advance(31 * time.Second)
}

// Sends that arrive together at a due circuit whose adapter hangs make one descriptor request between them, and
// only the one that asks waits.
func TestManySendsOneProbe(t *testing.T) {
	e := env(t)
	var asked atomic.Int32
	e.Svc.Providers.Senders["sms"] = []provider.CodeSender{hanging("mock-second", &asked)}
	const sends = 5
	var people []actor
	var ids []string
	for n := 1; n <= sends; n++ {
		a := someone(n)
		people, ids = append(people, a), append(ids, open(e, n, a))
	}
	dueCircuit(e, "mock-second")
	var wg sync.WaitGroup
	var quick atomic.Int32
	for i := range sends {
		wg.Go(func() {
			from := time.Now()
			if r := sendAs(e, ids[i], people[i]); r.Status != 503 {
				t.Error(r.Status, string(r.Raw))
			}
			if time.Since(from) < 1500*time.Millisecond {
				quick.Add(1)
			}
		})
	}
	wg.Wait()
	if asked.Load() != 1 || quick.Load() != sends-1 {
		t.Error("requests", asked.Load(), "answered at once", quick.Load())
	}
}

// A send does not wait for an adapter it would not use: a healthy first one is not held up by a hanging second.
func TestAHangingSecondAdapterDelaysNothing(t *testing.T) {
	e := env(t)
	var asked atomic.Int32
	e.Svc.Providers.Senders["sms"] = []provider.CodeSender{&sender{provider.Accepted}, hanging("mock-sms", &asked)}
	a := someone(1)
	vid := open(e, 1, a)
	dueCircuit(e, "mock-sms")
	from := time.Now()
	want(t, sendAs(e, vid, a), 200, "status", "code_sent")
	if took := time.Since(from); took > 1500*time.Millisecond || asked.Load() != 0 {
		t.Error(took, asked.Load())
	}
}
