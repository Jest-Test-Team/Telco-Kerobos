package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/counters"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
)

const countersUsage = `usage: telcoguard counters status [--config file] | resume --reason "<why>" [--config file]`

// counterCommand shows or ends the hold that follows a restored or emptied database. It runs as the administrator.
func counterCommand(ctx context.Context, args []string) error {
	usage := exit{2, errors.New(countersUsage)}
	if len(args) == 0 || args[0] != "status" && args[0] != "resume" {
		return usage
	}
	flags := flag.NewFlagSet("counters "+args[0], flag.ContinueOnError)
	path := flags.String("config", "config/demo.yaml", "deployment file")
	reason := flags.String("reason", "", "why the hold may end (resume)")
	if err := flags.Parse(args[1:]); err != nil {
		return exit{2, err}
	}
	why := strings.TrimSpace(*reason)
	if flags.NArg() > 0 || (args[0] == "resume") != (why != "") || len(why) > 500 {
		return usage
	}
	cfg, err := config.Load(*path, getenv)
	if err != nil {
		return err
	}
	admin, err := db.Parse(getenv("TELCOGUARD_DATABASE_URL"))
	if err != nil {
		return err
	}
	conn, err := pgx.ConnectConfig(ctx, admin.ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	if args[0] == "status" {
		return counterStatus(ctx, conn, cfg.KeysDir, *path)
	}
	return counterResume(ctx, conn, cfg, admin, why)
}

func counterStatus(ctx context.Context, conn *pgx.Conn, dir, path string) error {
	mark, markErr := counters.ReadMark(dir)
	var have counters.Mark
	var until, resumed *time.Time
	var cause, reason *string
	var marked bool
	err := conn.QueryRow(ctx, `SELECT epoch, n, CASE WHEN hold_until > tg.clock() THEN hold_until END, cause,
		resumed_at, resumed_reason, tg.counters_marked() FROM tg.counter_state`).
		Scan(&have.Epoch, &have.N, &until, &cause, &resumed, &reason, &marked)
	missing := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !missing {
		return err
	}
	// a database that has never counted needs no file yet
	if errors.Is(markErr, fs.ErrNotExist) && have == (counters.Mark{}) && !missing {
		markErr = nil
	}
	end := "end the hold with: " + counters.ResumeCommand(path)
	switch {
	case markErr != nil:
		fmt.Printf("no copy can start: %v\n%s\n", markErr, end)
	case missing:
		fmt.Printf("no copy can start or send: the database has no counter_state row\n%s\n", end)
	default:
		fmt.Printf("mark beside the keys: epoch %d number %d\ndatabase: epoch %d number %d\n", mark.Epoch, mark.N,
			have.Epoch, have.N)
		switch {
		case have.Less(mark):
			fmt.Printf("sending will be held when a copy next looks: %s\n%s\n", counters.Explain("restored"), end)
		case !marked:
			fmt.Printf("sending will be held when a copy next looks: %s\n%s\n", counters.Explain("emptied"), end)
		case until != nil && cause != nil:
			fmt.Printf("sending is held until %s: %s\n%s\n", until.UTC().Format(time.RFC3339), counters.Explain(*cause), end)
		default:
			fmt.Println("sending is not held")
		}
		if resumed != nil && reason != nil {
			fmt.Printf("last resumed %s: %q\n", resumed.UTC().Format(time.RFC3339), *reason)
		}
	}
	return nil
}

// counterResume ends the hold. A lost mark or state row is repaired first, which runs the detection, so that what
// an old backup may have brought back is closed before anything is sent.
func counterResume(ctx context.Context, conn *pgx.Conn, cfg *config.Config, admin *pgxpool.Config, why string) error {
	ring, err := ring(ctx, cfg, admin)
	if err != nil {
		return err
	}
	state, err := counters.Repair(ctx, conn, cfg.KeysDir)
	if err != nil {
		return err
	}
	if state.HoldUntil == nil {
		return errors.New("sending is not held: nothing to resume")
	}
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE tg.counter_state SET hold_until=NULL, cause=NULL, resumed_at=tg.clock(),
			resumed_reason=$1`, why); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO tg.audit_events (tenant_id, actor_type, actor_id, action, target_id, detail)
			VALUES ('*','admin',session_user,'counters.resume',$1,jsonb_build_object('reason_hmac', $2::text))`,
			state.Cause, hex.EncodeToString(ring.MAC("reason", why)))
		return err
	})
	if err != nil {
		return err
	}
	fmt.Printf("the hold has ended; it was held because %s\n", counters.Explain(state.Cause))
	return nil
}
