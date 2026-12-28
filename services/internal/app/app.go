// Package app wires the service to its simulated providers.
package app

import (
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/audit"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/keys"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider/mock"
)

// Providers builds the simulated world. operatorNow is the fake operator's own clock.
func Providers(cfg *config.Config, delivery mock.Delivery, operatorNow func() time.Time) core.Providers {
	operator := &mock.Operator{Now: operatorNow}
	return core.Providers{
		Network: &mock.Camara{Name: cfg.Providers.Network.ID, Operator: operator},
		SimSwap: &mock.Camara{Name: cfg.Providers.SimSwap.ID, Operator: operator},
		Senders: map[string][]provider.CodeSender{
			"sms":   {&mock.Messenger{Name: cfg.Providers.SMS.ID, Deliver: delivery}},
			"voice": {&mock.Messenger{Name: cfg.Providers.Voice.ID, Deliver: delivery}},
		},
	}
}

// Trail is the audit trail with its archive.
func Trail(pools db.Pools, archive *pgxpool.Pool, ring *keys.Ring) *audit.Trail {
	return &audit.Trail{Source: pools.Reader, Cases: pools.Worker, Archive: archive, MAC: ring.MAC}
}

// Service assembles the core.
func Service(cfg *config.Config, pools db.Pools, ring *keys.Ring, log *slog.Logger) *core.Service {
	return &core.Service{DB: pools, Keys: ring, Signer: ring, Issuer: cfg.Issuer,
		Providers: Providers(cfg, delivery(pools), time.Now), Timeouts: core.DefaultTimeouts(), Rates: core.DefaultRates(), Log: log, SignIn: cfg.OperatorSignIn}
}
