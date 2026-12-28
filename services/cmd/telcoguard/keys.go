package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/keys"
)

// exit is an error with the exit code a script can act on: 1 refused or failed and nothing changed, 2 wrong
// usage, 3 done but not recorded.
type exit struct {
	code int
	err  error
}

func (e exit) Error() string { return e.err.Error() }
func (e exit) Unwrap() error { return e.err }

// ring loads the key file. It is created only for a database that belongs to no installation yet, and the two are
// then tied together.
func ring(ctx context.Context, cfg *config.Config, admin *pgxpool.Config) (*keys.Ring, error) {
	if !keys.Exists(cfg.KeysDir) {
		installed, err := db.Installed(ctx, admin)
		if err != nil {
			return nil, err
		}
		if installed {
			return nil, fmt.Errorf("refusing to start: %s/keys.json is missing and the database already belongs to "+
				"an installation; put back its key directory, or recreate the database", cfg.KeysDir)
		}
	}
	r, err := keys.LoadOrCreate(cfg.KeysDir)
	if err != nil {
		return nil, fmt.Errorf("refusing to start: %w", err)
	}
	if err := db.Belongs(ctx, admin, r.Fingerprint()); err != nil {
		return nil, fmt.Errorf("refusing to start: %w", err)
	}
	return r, nil
}

const keysUsage = "usage: telcoguard keys list | new | activate [--emergency] <tg_ks> | retire <tg_ks> | " +
	"revoke <tg_ks> | prune [--config file]"

func keyCommand(ctx context.Context, args []string) error {
	usage := exit{2, errors.New(keysUsage)}
	if len(args) == 0 {
		return usage
	}
	command := args[0]
	flags := flag.NewFlagSet("keys "+command, flag.ContinueOnError)
	path := flags.String("config", "config/demo.yaml", "deployment file")
	emergency := flags.Bool("emergency", false, "activate without waiting 24 h")
	if err := flags.Parse(args[1:]); err != nil {
		return exit{2, err}
	}
	id := flags.Arg(0)
	// flags may follow the key set
	if flags.NArg() > 0 {
		if err := flags.Parse(flags.Args()[1:]); err != nil || flags.NArg() > 0 {
			return usage
		}
	}
	needsID := command == "activate" || command == "retire" || command == "revoke"
	switch command {
	case "list", "new", "prune", "activate", "retire", "revoke":
		if needsID != (id != "") || *emergency && command != "activate" {
			return usage
		}
	default:
		return usage
	}
	cfg, err := config.Load(*path, getenv)
	if err != nil {
		return err
	}
	admin, dbErr := db.Parse(getenv("TELCOGUARD_DATABASE_URL"))
	var revoked []string
	if dbErr == nil {
		revoked, dbErr = db.Revoked(ctx, admin)
	}
	if command == "list" || command == "activate" {
		if dbErr != nil {
			fmt.Println("the database was NOT asked, so this shows what the key file says: a set may be revoked there")
		}
	}
	if command == "list" {
		sets, err := keys.List(cfg.KeysDir)
		if err != nil {
			return err
		}
		day := func(t time.Time) string {
			if t.IsZero() {
				return "-"
			}
			return t.Format(time.RFC3339)
		}
		for _, k := range sets {
			status, from := k.Status, "file"
			if slices.Contains(revoked, k.ID) {
				status, from = "revoked", "database"
				if k.Status != "revoked" {
					from = "database; the file says " + k.Status
				}
			}
			fmt.Printf("%s %-8s published %s retired %s revoked %s (state from the %s)\n", k.ID, status,
				day(k.PublishedAt), day(k.RetiredAt), day(k.RevokedAt), from)
		}
		return nil
	}
	change, err := keys.Manage(cfg.KeysDir, command, id, *emergency, commandClock(), revoked)
	var left *keys.NotDeleted
	if errors.Is(err, fs.ErrNotExist) && !errors.As(err, &left) {
		return fmt.Errorf("there is no key file in %s", cfg.KeysDir)
	}
	if err != nil && !errors.As(err, &left) {
		return err
	}
	// the change is made: it is shown and recorded before anything that went wrong afterwards
	fmt.Println(change.Note)
	var unrecorded error
	if change.Action != "" {
		admin, err := db.Parse(getenv("TELCOGUARD_DATABASE_URL"))
		if err == nil {
			err = db.RecordKeyChange(ctx, admin, change.Action, change.KeySet)
		}
		if err != nil {
			unrecorded = fmt.Errorf("the change is in keys.json but was NOT recorded in the database (%s); "+
				"run the command again when the database is up (%s)", db.Safe(err), change.Action)
		}
	}
	var kept error
	if left != nil {
		kept = fmt.Errorf("the change is in keys.json, but %w; delete that file by hand: it may hold private keys", left)
	}
	if err := errors.Join(unrecorded, kept); err != nil {
		return exit{3, err}
	}
	return nil
}
