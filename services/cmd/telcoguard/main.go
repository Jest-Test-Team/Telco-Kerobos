// Command telcoguard runs the TelcoGuard v1 demonstration with simulated providers.
//
//	telcoguard migrate
//	telcoguard demo-seed                      (builds with -tags demo only)
//	telcoguard test-idp                       (builds with -tags demo only)
//	telcoguard certs --config config/demo-adapters.yaml      (certificates of the core and the adapters)
//	telcoguard adapters --config config/demo-adapters.yaml   (starts one "telcoguard adapter" each)
//	telcoguard serve --config config/demo.yaml
//	telcoguard counters status | resume       (the hold after a restored or emptied database)
//	telcoguard audit-verify                   (export, then compare the audit trail with its archive)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/api"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/app"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/audit"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/counters"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "telcoguard:", err)
		code := 1
		var e exit
		if errors.As(err, &e) {
			code = e.code
		}
		os.Exit(code)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: telcoguard migrate | demo-seed | test-idp | serve | audit-verify | keys | counters | certs | adapters [--config file], or adapter --id --listen --tls-dir")
	}
	switch args[0] {
	case "keys":
		return keyCommand(ctx, args[1:])
	case "counters":
		return counterCommand(ctx, args[1:])
	case "adapter": // reads no configuration file and no keys
		return serveAdapter(ctx, args[1:])
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	path := fs.String("config", "config/demo.yaml", "deployment file")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	cfg, err := config.Load(*path, getenv)
	if err != nil {
		return err
	}
	if err := cfg.Allows(demoBuild); err != nil {
		return err
	}
	switch args[0] {
	case "test-idp":
		return testIDP(ctx, cfg)
	case "certs":
		return makeCerts(cfg)
	case "adapters":
		return launch(ctx, cfg, *path)
	}
	admin, err := db.Parse(getenv("TELCOGUARD_DATABASE_URL"))
	if err != nil {
		return err
	}
	archive, err := audit.Where(admin)
	if err != nil {
		return err
	}
	switch args[0] {
	case "migrate":
		if err := db.Migrate(ctx, admin); err != nil {
			return err
		}
		if err := audit.Setup(ctx, archive); err != nil {
			return fmt.Errorf("audit archive: %w", err)
		}
		fmt.Println("schema and audit archive are in place")
		return nil
	case "demo-seed":
		return demoSeed(ctx, cfg, admin)
	case "serve":
		return serve(ctx, cfg, *path, admin, archive)
	case "audit-verify":
		return auditVerify(ctx, cfg, admin, archive)
	}
	return fmt.Errorf("unknown command %q", args[0])
}

var getenv = os.Getenv

func serve(ctx context.Context, cfg *config.Config, path string, admin, archive *pgxpool.Config) error {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	pools, err := db.Open(ctx, admin)
	if err != nil {
		return err
	}
	defer pools.Close()
	// a global spend cap below the tenants' caps together is a configuration error
	if err := db.CheckCaps(ctx, pools.Worker); err != nil {
		return fmt.Errorf("refusing to start: %w", err)
	}
	ring, err := ring(ctx, cfg, admin)
	if err != nil {
		return err
	}
	svc, err := app.Service(cfg, pools, ring, log)
	if err != nil {
		return fmt.Errorf("refusing to start: %w", err)
	}
	app.CheckAdapters(ctx, svc.Providers, log)
	store, err := audit.Open(ctx, archive)
	if store == nil {
		return err
	}
	defer store.Close()
	if err != nil {
		log.Error("audit archive not reachable; the export will retry", "error", db.Safe(err))
	}
	svc.Trail = app.Trail(pools, store, ring)
	// before the port is open: is this the database this installation last counted in?
	guard := &counters.Guard{Pool: pools.Worker, Dir: cfg.KeysDir, Config: path, Log: log}
	if err := guard.Start(ctx); err != nil {
		return fmt.Errorf("refusing to start: %w", err)
	}
	svc.Counters = guard
	l, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	if err := config.Loopback(l.Addr().String()); err != nil {
		l.Close()
		return fmt.Errorf("refusing to start: %w", err)
	}
	server := &http.Server{Handler: (&api.API{Core: svc, Log: log, TrustedProxies: cfg.Proxies()}).Handler(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10}
	go svc.RunSweeper(ctx)
	// the counter loop runs until the last request is answered
	counting, stopCounting := context.WithCancel(context.WithoutCancel(ctx))
	defer stopCounting()
	go guard.Run(counting)
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(l) }()
	log.Info("listening", "address", l.Addr().String(), "providers", "simulated", "demo_tools", demoBuild)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		// longer than a send's budget, so that one in flight is settled rather than left to the sweeper
		stop, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return server.Shutdown(stop)
	}
}

// auditVerify exports what is new and compares; it fails when something does not agree.
func auditVerify(ctx context.Context, cfg *config.Config, admin, archive *pgxpool.Config) error {
	pools, err := db.Open(ctx, admin)
	if err != nil {
		return err
	}
	defer pools.Close()
	ring, err := ring(ctx, cfg, admin)
	if err != nil {
		return err
	}
	store, err := audit.Open(ctx, archive)
	if err != nil {
		return err
	}
	defer store.Close()
	trail := app.Trail(pools, store, ring)
	if err := trail.Export(ctx); err != nil {
		return err
	}
	found, err := trail.Check(ctx)
	if err != nil {
		return err
	}
	for _, f := range found {
		fmt.Println(f.Tenant, f.Kind, f.Ref)
	}
	if len(found) > 0 {
		return fmt.Errorf("the audit trail and its archive disagree in %d places", len(found))
	}
	fmt.Println("the audit trail and its archive agree")
	return nil
}
