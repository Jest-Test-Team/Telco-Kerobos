package processes_test

// Key commands run against two serving processes (docs/phase4-design.md, d).

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// keys runs a key command as an operator would and gives its output and exit code.
func (c *cluster) keys(database string, args ...string) (string, int) {
	c.t.Helper()
	cmd := exec.CommandContext(c.t.Context(), binary.path, append(append([]string{"keys"}, args...), "--config", c.config)...)
	cmd.Env = append(os.Environ(), "TELCOGUARD_DATABASE_URL="+database)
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

func (c *cluster) keyFile() string {
	return filepath.Join(filepath.Dir(c.config), "keys", "keys.json")
}

// issued runs a whole verification and returns its id and the evidence.
func issued(t *testing.T, c *cluster, p *process, n int) (string, any) {
	t.Helper()
	vid := p.Verified(testenv.Number(n))
	r := p.Issue(vid, testenv.Nonce)
	if r.Status != 201 {
		t.Fatal(string(r.Raw))
	}
	return vid, r.Body["evidence"]
}

func keySets(p *process) (status []string, code int) {
	r := p.Do(testenv.Request{Method: "GET", Path: "/.well-known/telcoguard/jwks.json", Key: "-"})
	sets, _ := r.Body["tg_key_sets"].([]any)
	for _, s := range sets {
		status = append(status, s.(map[string]any)["status"].(string))
	}
	return status, r.Status
}

func first(out string) string {
	_, after, _ := strings.Cut(out, "ks_")
	id := "ks_" + after
	return id[:15]
}

func TestKeyCommandsReachEveryRunningProcess(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	one, two := c.start(""), c.start("")
	list, code := c.keys(c.db, "list")
	if code != 0 || !strings.Contains(list, "ks_") {
		t.Fatal(code, list)
	}
	old := first(list)
	_, before := issued(t, c, one, 1)
	var out string

	out, code = c.keys(c.db, "new")
	if code != 0 {
		t.Fatal(out)
	}
	next := first(out)
	if out, code := c.keys(c.db, "activate", next); code != 1 || !strings.Contains(out, "24 h") {
		t.Fatal(code, out)
	}
	if out, code := c.keys(c.db, "activate", "--emergency"); code != 2 {
		t.Fatal(code, out)
	}
	if out, code := c.keys(c.db, "activate", "--emergency", next); code != 0 {
		t.Fatal(code, out)
	}
	// the other process signs with the new set, and the old set's evidence still verifies
	_, after := issued(t, c, two, 2)
	for _, evidence := range []any{before, after} {
		if r := two.Verify(testenv.VerifyBody(evidence)); r.Body["valid"] != true {
			t.Errorf("after activate: %s", r.Raw)
		}
	}
	saved, err := os.ReadFile(c.keyFile())
	if err != nil {
		t.Fatal(err)
	}
	unused, held := issued(t, c, one, 3)

	out, code = c.keys(c.db, "revoke", next)
	if code != 0 || !strings.Contains(out, "NOTHING SIGNS NOW") {
		t.Fatal(code, out)
	}
	for _, p := range []*process{one, two} {
		r := p.Verify(testenv.VerifyBody(held))
		if reasons, _ := r.Body["reasons"].([]any); r.Body["valid"] != false || len(reasons) == 0 || reasons[0] != "key_revoked" {
			t.Errorf("verify at the next request: %s", r.Raw)
		}
		if s, _ := keySets(p); len(s) != 2 || s[0] != "retired" || s[1] != "revoked" {
			t.Errorf("published: %v", s)
		}
	}
	if r := one.Issue(unused, testenv.Nonce); r.Status != 503 || r.Header.Get("Retry-After") != "5" {
		t.Errorf("issue with no signer: %d %v %s", r.Status, r.Header, r.Raw)
	}

	// an older key file comes back: the database still says revoked
	if err := os.WriteFile(c.keyFile(), saved, 0o600); err != nil {
		t.Fatal(err)
	}
	if s, _ := keySets(one); len(s) != 2 || s[1] != "revoked" {
		t.Errorf("after restoring the file: %v", s)
	}
	if got := c.one("SELECT count(*)::text FROM tg.audit_events WHERE tenant_id='*' AND target_id=$1 AND action='keys.revoke'", next); got != "1" {
		t.Errorf("%s audit events", got)
	}

	// a damaged file: what needs it answers 503
	if err := os.WriteFile(c.keyFile(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, code := keySets(one); code != 503 {
		t.Errorf("published a damaged file: %d", code)
	}
	if r := one.Verify(testenv.VerifyBody(held)); r.Status != 503 {
		t.Errorf("verified on a damaged file: %s", r.Raw)
	}
	if err := os.WriteFile(c.keyFile(), saved, 0o600); err != nil {
		t.Fatal(err)
	}

	// with the database down a revocation still takes effect, and says that it was not recorded
	down := "postgres://postgres@127.0.0.1:1/telcoguard?sslmode=disable"
	if out, code := c.keys(down, "revoke", old); code != 3 || !strings.Contains(out, "NOT recorded") {
		t.Fatal(code, out)
	}
	if s, _ := keySets(two); s[0] != "revoked" {
		t.Errorf("%v", s)
	}
	if out, code := c.keys(c.db, "revoke", old); code != 0 {
		t.Fatal(code, out)
	}
	if got := c.one("SELECT count(*)::text FROM tg.revoked_key_sets"); got != "2" {
		t.Errorf("%s revocations recorded", got)
	}
}

func TestServeNeverReplacesALostMasterSecret(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.start("").stop()
	serve := func(want string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), binary.path, "serve", "--config", c.config)
		cmd.Env = append(os.Environ(), "TELCOGUARD_DATABASE_URL="+c.db)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), want) {
			t.Errorf("%v: %s", err, out)
		}
	}
	saved, err := os.ReadFile(c.keyFile())
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(c.keyFile())
	serve("keys.json is missing")
	if _, err := os.Stat(c.keyFile()); err == nil {
		t.Fatal("a new master secret was made")
	}
	if err := os.WriteFile(c.keyFile(), saved[:20], 0o600); err != nil {
		t.Fatal(err)
	}
	serve("damaged")
	c.exec("UPDATE tg.installation SET fingerprint = '\\x00'")
	if err := os.WriteFile(c.keyFile(), saved, 0o600); err != nil {
		t.Fatal(err)
	}
	serve("another master secret")
}

// A change that is made is shown and recorded even when an old private file cannot be deleted, and the exit code
// does not say that nothing changed. keys list shows what the database holds.
func TestKeyCommandThatCannotDelete(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.start("").stop()
	list, _ := c.keys(c.db, "list")
	old := first(list)
	if out, code := c.keys(c.db, "new"); code != 0 {
		t.Fatal(out)
	}
	saved, err := os.ReadFile(c.keyFile())
	if err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(filepath.Dir(c.keyFile()), "private")
	if err := os.Chmod(private, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(private, 0o700) })
	out, code := c.keys(c.db, "revoke", old)
	if code != 3 || !strings.Contains(out, "is revoked") || !strings.Contains(out, filepath.Join(private, old+".json")) {
		t.Fatal(code, out)
	}
	if got := c.one("SELECT count(*)::text FROM tg.revoked_key_sets WHERE key_set=$1", old); got != "1" {
		t.Error("the revocation was not recorded")
	}
	if err := os.WriteFile(c.keyFile(), saved, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, _ := c.keys(c.db, "list"); !strings.Contains(out, "revoked") || !strings.Contains(out, "database; the file says active") {
		t.Error(out)
	}
	if out, code := c.keys(c.db, "activate", old); code != 1 || strings.Contains(out, "already active") {
		t.Error(code, out)
	}
	down := "postgres://postgres@127.0.0.1:1/telcoguard?sslmode=disable"
	if out, _ := c.keys(down, "list"); !strings.Contains(out, "NOT asked") {
		t.Error(out)
	}
}

// A change the database missed is kept in keys.json and recorded later, exactly once.
func TestAKeyChangeIsRecordedOnce(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.start("").stop() // makes the key file
	const down = "postgres://postgres@127.0.0.1:1/telcoguard?sslmode=disable"
	events := func(action, set string) string {
		return c.one("SELECT count(*)::text FROM tg.audit_events WHERE action=$1 AND target_id=$2", action, set)
	}
	list, _ := c.keys(c.db, "list")
	old := first(list)
	// away: a command with the database gone; it must say how to record it, and nothing must be recorded yet
	away := func(args ...string) string {
		t.Helper()
		out, code := c.keys(down, args...)
		if code != 3 || !strings.Contains(out, "telcoguard keys record") {
			t.Fatal(args, code, out)
		}
		if list, _ := c.keys(c.db, "list"); !strings.Contains(list, "NOT recorded") {
			t.Fatal(list)
		}
		return out
	}
	// later is how it gets recorded: "keys record", or any other changing command (here one that changes nothing)
	for name, later := range map[string][]string{"record": {"record"}, "the next command": {"prune"}} {
		out, code := c.keys(c.db, "new")
		if code != 0 {
			t.Fatal(out)
		}
		spare := first(out)
		record := func(action, set string, want int) {
			t.Helper()
			if got := events(action, set); got != fmt.Sprint(want-1) {
				t.Fatal(name, action, "before:", got)
			}
			for range 2 {
				if out, code := c.keys(c.db, later...); code != 0 {
					t.Fatal(name, out)
				}
			}
			if got := events(action, set); got != fmt.Sprint(want) {
				t.Fatal(name, action, "after:", got)
			}
		}
		next := first(away("new"))
		record("keys.new", next, 1)
		away("activate", "--emergency", next)
		record("keys.activate", next, 1)
		away("revoke", spare)
		record("keys.revoke", spare, 1)
		if got := c.one("SELECT count(*)::text FROM tg.revoked_key_sets WHERE key_set=$1", spare); got != "1" {
			t.Fatal(name, "revocation", got)
		}
	}
	// retire changes nothing in any state, so it has nothing of its own to record; it still records what is left
	out, code := c.keys(c.db, "new")
	if code != 0 {
		t.Fatal(out)
	}
	last := first(away("new"))
	if out, code := c.keys(c.db, "retire", old); code != 0 || events("keys.new", last) != "1" {
		t.Fatal(code, out)
	}

	// the database has the change and the answer of the commit is lost: still one event
	cmd := exec.CommandContext(t.Context(), binary.path, "keys", "new", "--config", c.config)
	cmd.Env = append(os.Environ(), "TELCOGUARD_DATABASE_URL="+c.db, "TELCOGUARD_CRASH_AT=keys.recorded")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("not killed: %s", out)
	}
	list, _ = c.keys(c.db, "list")
	if !strings.Contains(list, "1 change(s) NOT recorded") {
		t.Fatal(list)
	}
	if out, code := c.keys(c.db, "record"); code != 0 {
		t.Fatal(out)
	}
	if got := c.one(`SELECT count(*)::text FROM (SELECT detail->>'change_id' FROM tg.audit_events
		WHERE action LIKE 'keys.%' GROUP BY 1 HAVING count(*) > 1) x`); got != "0" {
		t.Fatal("recorded twice:", got)
	}
	if list, _ = c.keys(c.db, "list"); strings.Contains(list, "NOT recorded") {
		t.Fatal(list)
	}
}
