package keys

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
)

var now = time.Now().UTC().Truncate(time.Second)

func fresh(t *testing.T) (dir string, r *Ring, first string) {
	t.Helper()
	dir = t.TempDir()
	r, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, r, sets(t, dir)[0].ID
}

func sets(t *testing.T, dir string) []Info {
	t.Helper()
	out, err := List(dir)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func run(t *testing.T, dir, command, id string, emergency bool, at time.Time) Change {
	t.Helper()
	c, err := Manage(dir, command, id, emergency, at, nil)
	if err != nil {
		t.Fatalf("%s %s: %v", command, id, err)
	}
	return c
}

func signer(t *testing.T, r *Ring, revoked ...string) (string, error) {
	t.Helper()
	token, err := r.Sign(evidence.Claims{Iat: now.Unix()}, revoked)
	if err != nil {
		return "", err
	}
	head, err := evidence.Decode64(token.Signatures[0].Protected)
	if err != nil {
		t.Fatal(err)
	}
	_, after, _ := strings.Cut(string(head), `"tg_ks":"`)
	id, _, _ := strings.Cut(after, `"`)
	return id, nil
}

// private lists the key sets whose private keys are still on disk, inline or in a file.
func private(t *testing.T, dir string) (ids []string) {
	t.Helper()
	s, _, err := read(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range s.Sets {
		_, missing := os.Stat(privatePath(dir, k.ID))
		if len(k.ES256) > 0 || len(k.MLDSA) > 0 || missing == nil {
			ids = append(ids, k.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

func sorted(ids ...string) []string { slices.Sort(ids); return ids }

func TestEveryStateByEveryCommand(t *testing.T) {
	later := now.Add(25 * time.Hour)
	// each state, then what each command does to it: the state afterwards, or "" when it is refused
	for state, want := range map[string]map[string]string{
		"next":    {"activate": "active", "emergency": "active", "retire": "", "revoke": "revoked"},
		"active":  {"activate": "active", "emergency": "active", "retire": "", "revoke": "revoked"},
		"retired": {"activate": "", "emergency": "", "retire": "retired", "revoke": "revoked"},
		"revoked": {"activate": "", "emergency": "", "retire": "", "revoke": "revoked"},
	} {
		for command, after := range want {
			t.Run(state+"/"+command, func(t *testing.T) {
				dir, _, first := fresh(t)
				id := run(t, dir, "new", "", false, now).KeySet
				switch state {
				case "active":
					id = first
				case "retired":
					run(t, dir, "activate", id, true, now)
					id = first
				case "revoked":
					run(t, dir, "revoke", id, false, now)
				}
				before, _ := os.ReadFile(filepath.Join(dir, "keys.json"))
				verb, emergency := command, false
				if command == "emergency" {
					verb, emergency = "activate", true
				}
				_, err := Manage(dir, verb, id, emergency, later, nil)
				got := sets(t, dir)[slices.IndexFunc(sets(t, dir), func(k Info) bool { return k.ID == id })].Status
				switch {
				case after == "":
					raw, _ := os.ReadFile(filepath.Join(dir, "keys.json"))
					if err == nil || got != state || !bytes.Equal(raw, before) {
						t.Errorf("not refused: %v, now %s", err, got)
					}
				case err != nil || got != after:
					t.Errorf("%v, now %s, want %s", err, got, after)
				}
			})
		}
	}
}

func TestRotationWaitsADayAndDeletesPrivateKeys(t *testing.T) {
	dir, r, first := fresh(t)
	// reading changes nothing
	before, _ := os.ReadFile(filepath.Join(dir, "keys.json"))
	sets(t, dir)
	if raw, _ := os.ReadFile(filepath.Join(dir, "keys.json")); !bytes.Equal(raw, before) {
		t.Fatal("list wrote the file")
	}
	next := run(t, dir, "new", "", false, now).KeySet
	if got := private(t, dir); !slices.Equal(got, sorted(first, next)) {
		t.Fatalf("private: %v", got)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "keys.json")); bytes.Contains(raw, []byte("pkcs8")) || bytes.Contains(raw, []byte("seed")) {
		t.Fatal("private keys are still in keys.json")
	}
	if id, err := signer(t, r); err != nil || id != first {
		t.Fatalf("a next set signs: %s %v", id, err)
	}
	if _, err := Manage(dir, "activate", next, false, now.Add(24*time.Hour-time.Second), nil); err == nil {
		t.Fatal("activated before 24 h")
	}
	run(t, dir, "activate", next, false, now.Add(24*time.Hour))
	if id, err := signer(t, r); err != nil || id != next {
		t.Fatalf("after activate, without a restart: %s %v", id, err)
	}
	if got := private(t, dir); !slices.Equal(got, []string{next}) {
		t.Errorf("private keys after activate: %v", got)
	}
	doc, err := r.Published(nil)
	if err != nil || len(doc.KeySets) != 2 || doc.KeySets[0].Status != "retired" || doc.KeySets[1].Status != "active" {
		t.Fatalf("%v %+v", err, doc.KeySets)
	}

	// a file left by a command that died goes with the next command
	if err := os.WriteFile(privatePath(dir, first), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, dir, "prune", "", false, now)
	if got := private(t, dir); !slices.Equal(got, []string{next}) {
		t.Errorf("left over: %v", got)
	}
	if n := len(sets(t, dir)); n != 2 {
		t.Fatalf("pruned too early: %d", n)
	}
	run(t, dir, "prune", "", false, now.Add(24*time.Hour+keepRetired))
	if got := sets(t, dir); len(got) != 1 || got[0].ID != next {
		t.Errorf("after 30 days: %+v", got)
	}
}

func TestRevokingTheSignerLeavesNothingThatSigns(t *testing.T) {
	dir, r, first := fresh(t)
	if _, err := signer(t, r); err != nil {
		t.Fatal(err)
	}
	c := run(t, dir, "revoke", first, false, now)
	if !strings.Contains(c.Note, "NOTHING SIGNS") || !strings.Contains(c.Note, "activate --emergency") {
		t.Error(c.Note)
	}
	if _, err := signer(t, r); !errors.Is(err, ErrNoSigner) {
		t.Errorf("signed with a revoked set: %v", err)
	}
	if got := private(t, dir); len(got) != 0 {
		t.Errorf("private keys: %v", got)
	}
	next := run(t, dir, "new", "", false, now).KeySet
	run(t, dir, "activate", next, true, now)
	if id, err := signer(t, r); err != nil || id != next {
		t.Errorf("%s %v", id, err)
	}
	// a revocation the database holds counts even where the file says active
	if _, err := signer(t, r, next); !errors.Is(err, ErrNoSigner) {
		t.Errorf("%v", err)
	}
	if doc, _ := r.Published([]string{next}); doc.KeySets[1].Status != "revoked" {
		t.Errorf("%+v", doc.KeySets)
	}
}

func TestADamagedOrForeignKeyFileStopsSigningAndPublishing(t *testing.T) {
	dir, r, _ := fresh(t)
	path := filepath.Join(dir, "keys.json")
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	other, _, _ := fresh(t)
	foreign, err := os.ReadFile(filepath.Join(other, "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{"cut": good[:len(good)/2], "empty": nil, "another master": foreign, "gone": []byte("-")} {
		if name == "gone" {
			os.Remove(path)
		} else if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := signer(t, r); err == nil {
			t.Errorf("%s: signed", name)
		}
		if _, err := r.Published(nil); err == nil {
			t.Errorf("%s: published", name)
		}
		if err := os.WriteFile(path, good, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := signer(t, r); err != nil {
			t.Errorf("%s, put back: %v", name, err)
		}
	}
}

func TestCommandsAtOnceLoseNothing(t *testing.T) {
	dir, _, _ := fresh(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := Manage(dir, "new", "", false, now, nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := len(sets(t, dir)); n != 9 {
		t.Errorf("%d sets", n)
	}
	if n := len(private(t, dir)); n != 9 {
		t.Errorf("%d with private keys", n)
	}
}

func TestAFileThatCannotBeDeletedIsReportedWithTheChange(t *testing.T) {
	dir, _, first := fresh(t)
	run(t, dir, "new", "", false, now) // the private keys are files now
	private := filepath.Join(dir, "private")
	if err := os.Chmod(private, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(private, 0o700) })
	c, err := Manage(dir, "revoke", first, false, now, nil)
	var left *NotDeleted
	if !errors.As(err, &left) || left.Path != privatePath(dir, first) {
		t.Fatalf("%v", err)
	}
	if c.Action != "keys.revoke" || c.Note == "" || sets(t, dir)[0].Status != "revoked" {
		t.Errorf("the change was lost: %+v", c)
	}
}

func TestLeftOverTemporaryFilesAreRemoved(t *testing.T) {
	dir, _, _ := fresh(t)
	left := filepath.Join(dir, "keys-123")
	if err := os.WriteFile(left, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, dir, "prune", "", false, now)
	if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%v", err)
	}
}

func TestRevocationsOfTheDatabaseCountForCommands(t *testing.T) {
	dir, _, first := fresh(t)
	if _, err := Manage(dir, "activate", first, false, now, []string{first}); err == nil {
		t.Error("a set the database holds as revoked was called active")
	}
	next := run(t, dir, "new", "", false, now).KeySet
	if _, err := Manage(dir, "activate", next, true, now, []string{next}); err == nil {
		t.Error("activated a set the database holds as revoked")
	}
	if _, err := Manage(dir, "activate", next, true, now, []string{first}); err != nil {
		t.Fatal(err)
	}
	if got := sets(t, dir)[0].Status; got != "revoked" {
		t.Errorf("the old set became %s", got)
	}
}
