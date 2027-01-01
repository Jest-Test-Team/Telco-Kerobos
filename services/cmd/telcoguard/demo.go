//go:build demo

package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/app"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/certs"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/keys"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider/mock"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/seed"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testidp"
)

const demoBuild = true

const keysFile = ".local/demo-keys.json"

// inProcess is cfg with every provider inside this process: seeding needs no adapter to be running.
func inProcess(cfg *config.Config) *config.Config {
	c := *cfg
	c.Providers.Network.Address, c.Providers.SimSwap.Address = config.Inproc, config.Inproc
	for _, list := range []*config.Senders{&c.Providers.SMS, &c.Providers.Voice} {
		*list = slices.Clone(*list)
		for i := range *list {
			(*list)[i].Address = config.Inproc
		}
	}
	return &c
}

func demoSeed(ctx context.Context, cfg *config.Config, admin *pgxpool.Config) error {
	if len(cfg.Adapters()) > 0 {
		if _, err := os.Stat(filepath.Join(cfg.AdapterTLSDir, certs.Core, "cert.pem")); errors.Is(err, fs.ErrNotExist) {
			if err := makeCerts(cfg); err != nil {
				return err
			}
		}
	}
	ring, err := ring(ctx, cfg, admin)
	if err != nil {
		return err
	}
	tenants, err := seed.Run(ctx, admin, ring, "demo-a", "demo-b")
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(seed.File{Version: 1, BaseURL: "http://" + cfg.Listen, Tenants: tenants}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(keysFile), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(keysFile), "demo-keys-*") // created 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), keysFile); err != nil {
		return err
	}
	fmt.Println("wrote", keysFile)
	if cfg.OperatorSignIn == nil {
		return nil
	}
	if err := seed.SeedOperators(ctx, admin, cfg.OperatorSignIn.Issuer, tenants); err != nil {
		return err
	}
	fmt.Println("simulated operators: sign in at the test provider (telcoguard test-idp)")
	return waitingCases(ctx, cfg, admin, ring, tenants)
}

// waitingCases puts a few simulated verifications in the review queues, through the service's own flow. One of
// them names Test Reviewer A as its initiator, so that they cannot decide it. A case waits at most 20 minutes.
func waitingCases(ctx context.Context, cfg *config.Config, admin *pgxpool.Config, ring *keys.Ring, tenants []seed.Tenant) error {
	pools, err := db.Open(ctx, admin)
	if err != nil {
		return err
	}
	defer pools.Close()
	svc, err := app.Service(inProcess(cfg), pools, ring, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err != nil {
		return err
	}
	inbox, err := pgx.ConnectConfig(ctx, admin.ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer inbox.Close(ctx)
	var n [1]byte
	rand.Read(n[:])
	queued := 0
	for i, c := range []struct {
		tenant, scenario, initiator string
	}{
		{"demo-a", "manual_review", "usr_demo_1"},
		{"demo-a", "review_missing_signals", "usr_demo_2"},
		{"demo-a", "manual_review", "staff_reviewer_a"},
		{"demo-b", "manual_review", "usr_demo_3"},
	} {
		var p core.Principal
		for _, t := range tenants {
			if t.Name == c.tenant {
				p = core.Principal{KeyID: "demo-seed", TenantID: t.TenantID, Audiences: seed.Audiences}
			}
		}
		// fictional numbers from the Ofcom drama range that the simulated operator treats plainly
		number := fmt.Sprintf("+447700900%03d", 800+int(n[0])%40*4+i)
		session := sha256.Sum256(append([]byte(c.initiator), n[0], byte(i), byte(time.Now().UnixNano())))
		binding := base64.RawURLEncoding.EncodeToString(session[:])
		scenario, address := c.scenario, fmt.Sprintf("203.0.113.%d", 10+i)
		v, err := svc.Start(ctx, p, core.StartRequest{PhoneNumber: number, Methods: []string{"sms_otp"}, Purpose: "transaction",
			Audience: "routekit", Transaction: core.Transaction{ID: fmt.Sprintf("demo_txn_%d_%d", i, time.Now().UnixNano()), Digest: binding},
			InitiatorRef: c.initiator, SessionBinding: binding, EndUserIP: address, DemoScenario: &scenario})
		if err == nil {
			_, err = svc.Send(ctx, p, v.VerificationID, binding, core.SendRequest{Channel: "sms"})
		}
		var code string
		if err == nil {
			err = inbox.QueryRow(ctx, `SELECT code FROM mock.demo_messages WHERE tenant_id=$1 AND verification_id=$2
				ORDER BY sent_at DESC LIMIT 1`, p.TenantID, v.VerificationID).Scan(&code)
		}
		if err == nil {
			v, err = svc.Submit(ctx, p, v.VerificationID, binding, core.SubmitRequest{Code: code, EndUserIP: address})
		}
		if err != nil || v.Status != "manual_review" {
			fmt.Println("a simulated case was not queued (limits reached?); a fresh database starts over")
			continue
		}
		queued++
	}
	fmt.Printf("%d simulated cases are waiting for review, for up to 20 minutes\n", queued)
	return nil
}

// inbox is where a message adapter delivers: the mock inbox, through a login that can do nothing else.
func inbox(ctx context.Context, url string) (mock.Delivery, func(), error) {
	if url == "" {
		slog.New(slog.NewJSONHandler(os.Stderr, nil)).Warn("TELCOGUARD_DELIVERY_URL is not set: messages are discarded")
		return mock.Discard, func() {}, nil
	}
	cfg, err := db.Parse(url)
	if err != nil {
		return nil, nil, errors.New("TELCOGUARD_DELIVERY_URL is not a loopback database")
	}
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	return mock.Inbox(pool), pool.Close, nil
}

func testIDP(ctx context.Context, cfg *config.Config) error {
	signIn := cfg.OperatorSignIn
	if signIn == nil {
		return errors.New("the configuration has no operator_sign_in")
	}
	issuer, err := url.Parse(signIn.Issuer)
	if err != nil {
		return err
	}
	if err := config.Loopback(issuer.Host); err != nil {
		return err
	}
	var accounts []testidp.Account
	for _, o := range seed.Operators {
		accounts = append(accounts, testidp.Account{Subject: o.Subject, Name: o.Name})
	}
	accounts = append(accounts, testidp.Account{Subject: "stranger", Name: "Someone without dashboard access"})
	provider, err := testidp.New(signIn.Issuer, signIn.ClientID, signIn.RedirectURIs, accounts, time.Now)
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", issuer.Host)
	if err != nil {
		return err
	}
	if err := config.Loopback(l.Addr().String()); err != nil {
		l.Close()
		return fmt.Errorf("refusing to start: %w", err)
	}
	server := &http.Server{Handler: provider.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(l) }()
	slog.New(slog.NewJSONHandler(os.Stderr, nil)).Info("test provider listening", "address", l.Addr().String())
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		return server.Close()
	}
}
