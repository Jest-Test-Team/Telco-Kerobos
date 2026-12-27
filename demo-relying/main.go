// Command demo-relying runs the demo relying service on a loopback address.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"demo-relying/internal/evidence"
	"demo-relying/internal/relying"
	"demo-relying/internal/telcoguard"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("demo relying service stopped", "error", err)
		os.Exit(1)
	}
}

// checkListen accepts only a literal loopback address.
func checkListen(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("refusing to listen on %q: use a loopback address such as 127.0.0.1", addr)
	}
	return nil
}

func run(ctx context.Context) error {
	var missing []string
	need := func(name string) string {
		v := os.Getenv(name)
		if v == "" {
			missing = append(missing, name)
		}
		return v
	}
	or := func(name, fallback string) string {
		if v := os.Getenv(name); v != "" {
			return v
		}
		return fallback
	}
	listen := or("RELYING_LISTEN", "127.0.0.1:8090")
	dbURL := need("RELYING_DATABASE_URL")
	base := strings.TrimRight(need("TELCOGUARD_URL"), "/")
	apiKey := need("TELCOGUARD_API_KEY")
	issuer := need("TELCOGUARD_ISSUER")
	tenant := need("TELCOGUARD_TENANT_ID")
	audience := or("TELCOGUARD_AUDIENCE", "routekit")
	// Accepting mock evidence is an explicit choice. It replaces production in
	// the list: a mock-mode service refuses production evidence.
	accepted := []string{"production"}
	if os.Getenv("RELYING_ACCEPT_MOCK") == "true" {
		accepted = []string{"mock"}
	}
	if len(missing) > 0 {
		return errors.New("set " + strings.Join(missing, ", "))
	}
	jwks := or("TELCOGUARD_JWKS_URL", base+"/.well-known/telcoguard/jwks.json")
	if err := checkListen(listen); err != nil {
		return err
	}
	for _, u := range []string{base, jwks} {
		if err := telcoguard.CheckBaseURL(u); err != nil {
			return fmt.Errorf("%s: %w", u, err)
		}
	}

	pool, err := relying.OpenStore(ctx, dbURL)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer pool.Close()
	locks, err := pgxpool.NewWithConfig(ctx, pool.Config())
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer locks.Close()

	httpClient := telcoguard.NewHTTPClient()
	svc := &relying.Service{
		Pool:   pool,
		Locks:  locks,
		Client: &telcoguard.Client{BaseURL: base, APIKey: apiKey, HTTP: httpClient},
		Verifier: &evidence.Verifier{
			Keys:     &evidence.KeyCache{URL: jwks, Client: httpClient},
			Accepted: accepted,
		},
		Issuer: issuer, TenantID: tenant, Audience: audience,
		RetryPause: time.Second,
	}

	l, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           svc.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	slog.Info(relying.Notice, "listening", l.Addr().String(), "accepted_environments", accepted)
	if err := server.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
