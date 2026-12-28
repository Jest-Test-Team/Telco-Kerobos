// Package counters notices a restored or emptied database. Every copy raises a number in the database each second
// and keeps the newest one in a file beside the keys, outside the database: a database behind that mark is an older
// one. Sending is then held (migration 0008; docs/phase4-design.md f).
package counters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
)

const (
	markFile = "counter-mark"
	// staleAfter without a successful tick, a copy stops sending.
	staleAfter  = 10 * time.Second
	tickTimeout = 5 * time.Second
)

// Mark is how far this installation's counters have been seen.
type Mark struct {
	Epoch int64 `json:"epoch"`
	N     int64 `json:"n"`
}

// Less is the order in which marks are raised.
func (m Mark) Less(o Mark) bool { return m.Epoch < o.Epoch || m.Epoch == o.Epoch && m.N < o.N }

// ReadMark reads the mark; no file is the zero mark of a new installation.
func ReadMark(dir string) (m Mark, err error) {
	b, err := os.ReadFile(filepath.Join(dir, markFile))
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	if err == nil && (m.Epoch < 0 || m.N < 1) {
		err = errors.New("no mark in it")
	}
	if err != nil {
		return Mark{}, fmt.Errorf("%s cannot be read: %w", filepath.Join(dir, markFile), err)
	}
	return m, nil
}

// WriteMark replaces the mark. Only the holder of Lock may call it.
func WriteMark(dir string, m Mark) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, markFile+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // nothing left once renamed
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, markFile))
}

// Lock keeps the copies on this machine from comparing and writing the mark at the same time.
func Lock(ctx context.Context, dir string) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(dir, markFile+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("the lock of %s is held: %w", markFile, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Querier is a pool or a connection.
type Querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// State is what one tick found.
type State struct {
	Mark
	Detected  string // set by the one tick that detected it
	Cause     string // while sending is held
	HoldUntil *time.Time
}

// Step reads the mark, then raises the database's number, then writes the mark, all under the lock.
func Step(ctx context.Context, q Querier, dir string) (s State, err error) {
	ctx, cancel := context.WithTimeout(ctx, tickTimeout)
	defer cancel()
	unlock, err := Lock(ctx, dir)
	if err != nil {
		return s, err
	}
	defer unlock()
	mark, err := ReadMark(dir)
	if err != nil {
		return s, err
	}
	var detected, cause *string
	err = q.QueryRow(ctx, "SELECT epoch, n, detected, hold_until, cause FROM tg.counter_tick($1, $2)", mark.Epoch,
		mark.N).Scan(&s.Epoch, &s.N, &detected, &s.HoldUntil, &cause)
	if err != nil {
		return s, err
	}
	if detected != nil {
		s.Detected = *detected
	}
	if cause != nil {
		s.Cause = *cause
	}
	if mark.Less(s.Mark) { // the mark never goes down
		err = WriteMark(dir, s.Mark)
	}
	return s, err
}

// Explain says in words why sending is held.
func Explain(cause string) string {
	switch cause {
	case "restored":
		return "the database is older than what this installation has already counted (restored, replaced or " +
			"recreated beside an old " + markFile + ")"
	case "emptied":
		return "counter tables of the database were emptied or replaced"
	}
	return cause
}

// ResumeCommand ends a hold.
func ResumeCommand(config string) string {
	return "telcoguard counters resume --config " + config + ` --reason "<why>"`
}

// Guard is one running copy's counter loop.
type Guard struct {
	Pool   Querier
	Dir    string
	Config string // the deployment file, for the command a log line names
	Log    *slog.Logger
	last   atomic.Pointer[time.Time]
}

// Fresh says whether the loop has worked recently enough for this copy to send.
func (g *Guard) Fresh() bool {
	t := g.last.Load()
	return t != nil && time.Since(*t) < staleAfter
}

func (g *Guard) held(s State) {
	g.Log.Error("sending is held", "cause", Explain(s.Cause), "until", s.HoldUntil, "command", ResumeCommand(g.Config))
}

// Start does the first tick, which a copy needs before it opens its port.
func (g *Guard) Start(ctx context.Context) error {
	at := time.Now()
	s, err := Step(ctx, g.Pool, g.Dir)
	if err != nil {
		return fmt.Errorf("the counters cannot be checked (%s); look at the database and at %s/%s, then run: %s",
			describe(err), g.Dir, markFile, ResumeCommand(g.Config))
	}
	g.last.Store(&at)
	if s.HoldUntil != nil {
		g.held(s)
	}
	return nil
}

// describe keeps values that a database error may carry out of what is printed.
func describe(err error) string {
	var path *fs.PathError
	var syntax *json.SyntaxError
	if errors.As(err, &path) || errors.As(err, &syntax) {
		return err.Error()
	}
	return db.Safe(err)
}

// Run ticks every second until ctx ends.
func (g *Guard) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		at := time.Now()
		s, err := Step(ctx, g.Pool, g.Dir)
		switch {
		case err != nil && ctx.Err() == nil:
			g.Log.Error("the counters could not be raised; after 10 s this copy stops sending", "error", describe(err))
		case err == nil:
			g.last.Store(&at)
			if s.Detected != "" {
				g.held(s)
			}
		}
	}
}
