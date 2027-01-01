// Package app wires the service to its simulated providers.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter/wire"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/audit"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/certs"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/keys"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider/mock"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/router"
)

// Providers connects to the configured providers: an adapter process over mutual TLS, or a simulated provider
// inside this process. delivery and operatorNow are for the latter.
func Providers(cfg *config.Config, delivery mock.Delivery, operatorNow func() time.Time) (core.Providers, error) {
	operator := &mock.Operator{Now: operatorNow}
	var failed error
	clients := map[string]*adapter.Client{}
	remote := func(p config.Provider) *adapter.Client {
		if c := clients[p.ID]; c != nil {
			return c
		}
		tlsConfig, err := certs.Client(filepath.Join(cfg.AdapterTLSDir, certs.Core), p.ID, time.Now())
		if err != nil {
			failed = fmt.Errorf("adapter_tls_dir: %w", err)
			return nil
		}
		clients[p.ID] = &adapter.Client{Name: p.ID, URL: p.Address, TLS: tlsConfig,
			Known: new(atomic.Pointer[wire.Descriptor])}
		return clients[p.ID]
	}
	var out core.Providers
	if p := cfg.Providers.Network; p.Address == config.Inproc {
		out.Network = &mock.Camara{Name: p.ID, Operator: operator}
	} else {
		out.Network = remote(p)
	}
	if p := cfg.Providers.SimSwap; p.Address == config.Inproc {
		out.SimSwap = &mock.Camara{Name: p.ID, Operator: operator}
	} else {
		out.SimSwap = remote(p)
	}
	out.Senders = map[string][]provider.CodeSender{}
	for channel, list := range map[string]config.Senders{"sms": cfg.Providers.SMS, "voice": cfg.Providers.Voice} {
		for _, p := range list {
			if p.Address == config.Inproc {
				out.Senders[channel] = append(out.Senders[channel], &mock.Messenger{Name: p.ID, Deliver: delivery})
			} else {
				out.Senders[channel] = append(out.Senders[channel], remote(p))
			}
		}
	}
	return out, failed
}

// Trail is the audit trail with its archive.
func Trail(pools db.Pools, archive *pgxpool.Pool, ring *keys.Ring) *audit.Trail {
	return &audit.Trail{Source: pools.Reader, Cases: pools.Worker, Archive: archive, MAC: ring.MAC}
}

// Service assembles the core.
func Service(cfg *config.Config, pools db.Pools, ring *keys.Ring, log *slog.Logger) (*core.Service, error) {
	providers, err := Providers(cfg, delivery(pools), time.Now)
	if err != nil {
		return nil, err
	}
	return &core.Service{DB: pools, Router: router.Router{Share: cfg.Providers.TenantShare}, Keys: ring, Signer: ring, Issuer: cfg.Issuer, Providers: providers,
		Timeouts: core.DefaultTimeouts(), Rates: core.DefaultRates(), Log: log, SignIn: cfg.OperatorSignIn}, nil
}

// CheckAdapters asks every adapter process what it is. One that is down or answers as something else is logged;
// the service starts all the same, and calls to it fail.
func CheckAdapters(ctx context.Context, p core.Providers, log *slog.Logger) {
	seen := map[*adapter.Client]bool{}
	all := []any{p.Network, p.SimSwap}
	for _, senders := range p.Senders {
		for _, s := range senders {
			all = append(all, s)
		}
	}
	var wg sync.WaitGroup
	for _, x := range all {
		c, ok := x.(*adapter.Client)
		if !ok || seen[c] {
			continue
		}
		seen[c] = true
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			if _, err := c.Describe(ctx); err != nil {
				log.Warn("adapter unavailable", "adapter", c.Name, "error", err.Error())
			}
		})
	}
	wg.Wait()
}
