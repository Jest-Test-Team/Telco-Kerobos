package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/certs"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider/mock"
)

func makeCerts(cfg *config.Config) error {
	var ids []string
	for _, a := range cfg.Adapters() {
		ids = append(ids, a.ID)
	}
	if len(ids) == 0 {
		return errors.New("the configuration has no adapter process: every provider is inproc")
	}
	if err := certs.Make(cfg.AdapterTLSDir, ids, time.Now()); err != nil {
		return err
	}
	fmt.Println("wrote certificates for the core and", strings.Join(ids, ", "), "to", cfg.AdapterTLSDir,
		"- restart whatever is running")
	return nil
}

// serveAdapter runs one adapter. It is given its own certificate directory and nothing of the core's.
func serveAdapter(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("adapter", flag.ContinueOnError)
	id := flags.String("id", "", "adapter id, such as mock-sms")
	listen := flags.String("listen", "", "loopback host:port")
	dir := flags.String("tls-dir", "", "this adapter's certificate directory")
	withParent := flags.Bool("with-parent", false, "end when standard input does, as when the launcher is gone")
	control := flags.String("control", "", "demo builds: loopback host:port to say how the next calls go")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 || *id == "" || *dir == "" {
		return exit{2, errors.New("usage: telcoguard adapter --id=X --listen=127.0.0.1:port --tls-dir=dir")}
	}
	if err := config.Loopback(*listen); err != nil {
		return fmt.Errorf("refusing to start: listen address: %w", err)
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("adapter", *id)
	delivery, closeInbox, err := inbox(ctx, getenv("TELCOGUARD_DELIVERY_URL"))
	if err != nil {
		return err
	}
	defer closeInbox()
	if *withParent {
		var gone context.CancelFunc
		ctx, gone = context.WithCancel(ctx)
		defer gone()
		go func() { // the launcher holds the other end and writes nothing
			_, _ = io.Copy(io.Discard, os.Stdin)
			if ctx.Err() == nil {
				log.Warn("the launcher is gone: ending")
			}
			gone()
		}()
	}
	backend, descriptor, err := adapter.Mock(*id, delivery, time.Now)
	if err != nil {
		return err
	}
	if reports, ok := backend.Reports.(*mock.Reports); ok {
		raw, err := os.ReadFile(filepath.Join(*dir, certs.CallbackKey))
		if err == nil {
			reports.Secret, err = hex.DecodeString(strings.TrimSpace(string(raw)))
		}
		if err != nil {
			log.Warn("no callback secret: every callback is refused; make the certificates again")
		}
	}
	if *control != "" {
		var stop func()
		if backend, stop, err = controlled(*control, backend, log); err != nil {
			return err
		}
		defer stop()
	}
	tlsConfig, err := certs.Server(*dir, *id, time.Now())
	if err != nil {
		return fmt.Errorf("refusing to start: %w", err)
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	if err := config.Loopback(l.Addr().String()); err != nil {
		l.Close()
		return fmt.Errorf("refusing to start: %w", err)
	}
	server := (&adapter.Server{Descriptor: descriptor, Backend: backend, Log: log}).HTTP(tlsConfig)
	failed := make(chan error, 1)
	go func() { failed <- server.ServeTLS(l, "", "") }()
	log.Info("adapter listening", "address", l.Addr().String(), "pid", os.Getpid())
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(stop); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

// adapterEnv is all of the launcher's environment that an adapter gets.
var adapterEnv = []string{"PATH", "TMPDIR", "TZ"}

// pauses between starts of an adapter that keeps exiting
const (
	firstPause = time.Second
	longPause  = 30 * time.Second
)

// launch starts one process for each configured adapter and restarts one that exits. Each is told only its own
// part of the configuration.
func launch(ctx context.Context, cfg *config.Config, path string) error {
	adapters := cfg.Adapters()
	if len(adapters) == 0 {
		return fmt.Errorf("%s has no adapter process: every provider is inproc", path)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	var env []string
	for _, name := range adapterEnv {
		if v := getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	delivery := ""
	if url := getenv("TELCOGUARD_DATABASE_URL"); demoBuild && url != "" {
		admin, err := db.Parse(url)
		if err != nil {
			return err
		}
		delivery = "TELCOGUARD_DELIVERY_URL=" + db.DeliveryURL(admin)
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	var wg sync.WaitGroup
	for _, a := range adapters {
		own := env
		// only the message adapters get to the inbox
		messages := func(p config.Provider) bool { return p.ID == a.ID }
		if delivery != "" && (slices.ContainsFunc(cfg.Providers.SMS, messages) || slices.ContainsFunc(cfg.Providers.Voice, messages)) {
			own = append(env[:len(env):len(env)], delivery)
		}
		args := []string{"adapter", "--with-parent", "--id=" + a.ID, "--listen=" + a.Listen, "--tls-dir=" + filepath.Join(cfg.AdapterTLSDir, a.ID)}
		wg.Go(func() {
			pause := firstPause
			for ctx.Err() == nil {
				cmd := exec.CommandContext(ctx, self, args...)
				cmd.Env, cmd.Stdout, cmd.Stderr = append([]string{}, own...), os.Stdout, os.Stderr
				cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
				cmd.WaitDelay = 15 * time.Second
				// never written to: it closes when this process ends, however it ends
				_, err := cmd.StdinPipe()
				started := time.Now()
				if err == nil {
					err = cmd.Run()
				}
				if ctx.Err() != nil {
					return
				}
				if time.Since(started) > longPause {
					pause = firstPause
				}
				log.Error("adapter exited; it will be started again", "adapter", a.ID, "error", fmt.Sprint(err),
					"pause", pause.String())
				select {
				case <-ctx.Done():
				case <-time.After(pause):
				}
				pause = min(2*pause, longPause)
			}
		})
	}
	wg.Wait()
	return nil
}
