package processes_test

// The hold after a restored database, with the real binaries (docs/phase4-design.md, f).

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/counters"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/keys"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/seed"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// run runs one telcoguard command and gives its output and exit code.
func (c *cluster) run(args ...string) (string, int) {
	c.t.Helper()
	cmd := exec.CommandContext(c.t.Context(), binary.path, args...)
	cmd.Env = append(os.Environ(), "TELCOGUARD_DATABASE_URL="+c.db)
	out, err := cmd.CombinedOutput()
	var e *exec.ExitError
	if errors.As(err, &e) {
		return string(out), e.ExitCode()
	}
	if err != nil {
		c.t.Fatal(err)
	}
	return string(out), 0
}

// follow runs a command exactly as a message names it, with a reason filled in.
func (c *cluster) follow(command, reason string) (string, int) {
	c.t.Helper()
	rest, ok := strings.CutPrefix(command, "telcoguard ")
	if !ok || !strings.HasSuffix(rest, ` "<why>"`) {
		c.t.Fatalf("not a command: %q", command)
	}
	return c.run(append(strings.Fields(strings.TrimSuffix(rest, ` "<why>"`)), reason)...)
}

func (c *cluster) dir() string { return filepath.Join(filepath.Dir(c.config), "keys") }

// heldLine is what the service said when it began to hold, or found itself held.
func heldLine(t *testing.T, p *process) (cause, command string) {
	t.Helper()
	for range 100 {
		for line := range strings.SplitSeq(p.log.String(), "\n") {
			var l struct{ Msg, Cause, Command string }
			if json.Unmarshal([]byte(line), &l) == nil && l.Msg == "sending is held" {
				return l.Cause, l.Command
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("no line about the hold: " + p.log.String())
	return "", ""
}

// attempt starts a verification of the nth number and asks for a code.
func attempt(p *process, n int) testenv.Response {
	p.T.Helper()
	v := p.Start(testenv.Number(n), []string{"sms_otp"}, nil)
	if v.Status != 201 {
		p.T.Fatalf("start: %s", v.Raw)
	}
	return p.SendCode(v.String("verification_id"), "sms")
}

func pg(t *testing.T, tool string, args ...string) {
	t.Helper()
	bin := os.Getenv("PG_BIN") // as scripts/pg-start.sh
	if bin == "" {
		bin = "/opt/homebrew/opt/postgresql@17/bin"
	}
	if out, err := exec.CommandContext(t.Context(), filepath.Join(bin, tool), args...).CombinedOutput(); err != nil {
		t.Fatalf("%s (set PG_BIN to the directory of PostgreSQL 17): %v: %s", tool, err, out)
	}
}

// replace drops the cluster's database and makes an empty one of the same name.
func (c *cluster) replace() {
	c.t.Helper()
	cfg, err := db.Parse(c.db)
	if err != nil {
		c.t.Fatal(err)
	}
	for _, q := range []string{"DROP DATABASE " + cfg.ConnConfig.Database + " WITH (FORCE)",
		"CREATE DATABASE " + cfg.ConnConfig.Database} {
		if _, err := c.outside().Exec(context.Background(), q); err != nil {
			c.t.Fatal(err)
		}
	}
	c.admin.Reset()
}

func TestARestoredDumpHoldsSendingUntilResumed(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	p := c.start("")
	p.Verified(testenv.Number(1))
	dump := filepath.Join(t.TempDir(), "old.dump")
	pg(t, "pg_dump", "--format=custom", "--file="+dump, c.db)
	p.Verified(testenv.Number(2))
	time.Sleep(2 * time.Second) // the counter loop goes on past the dump
	p.stop()
	c.replace()
	pg(t, "pg_restore", "--exit-on-error", "--dbname="+c.db, dump)

	out, code := c.run("counters", "status", "--config", c.config)
	if code != 0 || !strings.Contains(out, "older than what this installation has already counted") ||
		!strings.Contains(out, "telcoguard counters resume --config "+c.config) {
		t.Fatal(code, out)
	}
	p = c.start("")
	cause, command := heldLine(t, p)
	if !strings.Contains(cause, "older than") {
		t.Fatal(cause)
	}
	if r := attempt(p, 3); r.Status != 503 || r.String("code") != "service_unavailable" {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
	out, code = c.run("counters", "status", "--config", c.config)
	if code != 0 || !strings.Contains(out, "sending is held until") || !strings.Contains(out, command) {
		t.Fatal(code, out)
	}
	if out, code := c.run("counters", "resume", "--config", c.config); code != 2 {
		t.Fatal("without a reason:", code, out)
	}
	if out, code := c.follow(command, "the dump was put back for a test"); code != 0 ||
		!strings.Contains(out, "the hold has ended") {
		t.Fatal(code, out)
	}
	if r := attempt(p, 4); r.Status != 200 {
		t.Fatalf("after resume: %d %s", r.Status, r.Raw)
	}
	if got := c.one(`SELECT count(*)::text || ' ' || min(actor_type) || ' ' || bool_and(detail ? 'reason_hmac')::text
		FROM tg.audit_events WHERE action='counters.resume'`); got != "1 admin true" {
		t.Fatal(got)
	}
	out, code = c.run("counters", "status", "--config", c.config)
	if code != 0 || !strings.Contains(out, "sending is not held") || !strings.Contains(out, "put back for a test") {
		t.Fatal(code, out)
	}
	if out, code := c.follow(command, "again"); code != 1 || !strings.Contains(out, "nothing to resume") {
		t.Fatal(code, out)
	}

	// restored under a running service: its next tick sees it
	mark, err := counters.ReadMark(c.dir())
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := counters.Lock(context.Background(), c.dir())
	if err != nil {
		t.Fatal(err)
	}
	err = counters.WriteMark(c.dir(), counters.Mark{Epoch: mark.Epoch, N: mark.N + 1000})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	if r := attempt(p, 5); r.Status != 503 {
		t.Fatalf("under a running service: %d %s", r.Status, r.Raw)
	}
}

// A developer recreates the demo database and keeps the key directory: held, and told why and what to run.
func TestAnOldMarkBesideANewDatabaseHoldsSending(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	p := c.start("")
	p.Verified(testenv.Number(1))
	p.stop()
	c.replace()
	cfg, err := db.Parse(c.db)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	ring, err := keys.LoadOrCreate(c.dir())
	if err != nil {
		t.Fatal(err)
	}
	if c.tenants, err = seed.Run(context.Background(), cfg, ring, tenantNames...); err != nil {
		t.Fatal(err)
	}
	p = c.start("")
	cause, command := heldLine(t, p)
	if !strings.Contains(cause, "recreated beside an old counter-mark") {
		t.Fatal(cause)
	}
	if r := attempt(p, 2); r.Status != 503 {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
	if out, code := c.follow(command, "recreated the demo database"); code != 0 {
		t.Fatal(code, out)
	}
	if r := attempt(p, 3); r.Status != 200 {
		t.Fatalf("after resume: %d %s", r.Status, r.Raw)
	}
}

func TestAnUnreadableMarkStopsTheStart(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.start("").stop()
	if err := os.WriteFile(filepath.Join(c.dir(), "counter-mark"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := c.run("serve", "--config", c.config)
	_, command, found := strings.Cut(out, "then run: ")
	if code != 1 || !found || !strings.Contains(out, "counter-mark") {
		t.Fatal(code, out)
	}
	if out, code := c.follow(strings.TrimSpace(command), "the file was damaged"); code != 0 {
		t.Fatal(code, out)
	}
	if r := attempt(c.start(""), 1); r.Status != 200 {
		t.Fatalf("after the repair: %d %s", r.Status, r.Raw)
	}
}

// Deleting the mark does not switch the check off: no copy starts, a running one stops sending, resume repairs.
func TestADeletedMarkStopsSending(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	p := c.start("")
	if r := attempt(p, 1); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
	mark := filepath.Join(c.dir(), "counter-mark")
	remove := func() {
		unlock, err := counters.Lock(context.Background(), c.dir())
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if err := os.Remove(mark); err != nil {
			t.Fatal(err)
		}
	}
	remove()
	time.Sleep(3 * time.Second)
	if r := attempt(p, 2); r.Status != 503 {
		t.Fatalf("a running copy sent without a mark: %d %s", r.Status, r.Raw)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the mark was written again by itself")
	}
	p.stop()
	out, code := c.run("serve", "--config", c.config)
	_, command, found := strings.Cut(out, "then run: ")
	if code != 1 || !found {
		t.Fatal(code, out)
	}
	out, code = c.run("counters", "status", "--config", c.config)
	if code != 0 || !strings.Contains(out, "no copy can start") {
		t.Fatal(code, out)
	}
	if out, code := c.follow(strings.TrimSpace(command), "the file was deleted"); code != 0 ||
		!strings.Contains(out, "how new the database is cannot be checked") {
		t.Fatal(code, out)
	}
	if r := attempt(c.start(""), 3); r.Status != 200 {
		t.Fatalf("after the repair: %d %s", r.Status, r.Raw)
	}
}

// A first start that dies between its first count and the write of the file must not look like a deleted mark.
func TestAFirstStartKilledBeforeTheMarkIsWritten(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	cmd := exec.CommandContext(t.Context(), binary.path, "serve", "--config", c.config)
	cmd.Env = append(os.Environ(), "TELCOGUARD_DATABASE_URL="+c.db, "TELCOGUARD_CRASH_AT=counters.before_mark")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("not killed: %s", out)
	}
	if got := c.one("SELECT n::text FROM tg.counter_state"); got != "1" {
		t.Fatal("counted", got)
	}
	if r := attempt(c.start(""), 1); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
}
