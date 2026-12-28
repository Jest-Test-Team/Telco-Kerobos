package keys

// The key commands (docs/phase4-design.md, d). Each change takes a file lock, writes a new keys.json, renames it
// into place and then deletes the private files of sets that may not sign again.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	publishFirst = 24 * time.Hour      // a set is published this long before it signs
	keepRetired  = 30 * 24 * time.Hour // and stays published this long after it last could
)

// Pending is a change that still has to be recorded in the database. ID makes recording it twice the same as once.
type Pending struct {
	ID        string `json:"id"`
	Action    string `json:"action"`
	KeySet    string `json:"tg_ks"`
	ChangedAt int64  `json:"changed_at"`
}

// Unrecorded lists the changes the database does not have yet, oldest first.
func Unrecorded(dir string) ([]Pending, error) {
	s, _, err := read(dir)
	return s.Unrecorded, err
}

// Recorded takes a change out of the list, after the database has it.
func Recorded(dir, id string) error {
	unlock, err := lockDir(dir)
	if err != nil {
		return err
	}
	defer unlock()
	s, _, err := read(dir)
	if err != nil {
		return err
	}
	n := len(s.Unrecorded)
	s.Unrecorded = slices.DeleteFunc(s.Unrecorded, func(p Pending) bool { return p.ID == id })
	if len(s.Unrecorded) == n {
		return nil
	}
	return save(dir, &s)
}

// lockDir keeps key commands from changing keys.json at the same time.
func lockDir(dir string) (unlock func(), err error) {
	lock, err := os.OpenFile(filepath.Join(dir, "keys.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		lock.Close()
		return nil, err
	}
	return func() { lock.Close() }, nil // closing releases the lock
}

// Info is one key set as a command shows it.
type Info struct {
	ID, Status                        string
	PublishedAt, RetiredAt, RevokedAt time.Time
}

// Change is what a command did. Action is empty when the command changes nothing that needs recording.
type Change struct {
	Action, KeySet string
	Note           string // for the person who ran the command
}

func at(unix int64) time.Time {
	if unix == 0 {
		return time.Time{}
	}
	return time.Unix(unix, 0).UTC()
}

// List reads the key sets and changes nothing.
func List(dir string) ([]Info, error) {
	s, _, err := read(dir)
	if err != nil {
		return nil, err
	}
	var out []Info
	for _, k := range s.Sets {
		out = append(out, Info{k.ID, k.Status, at(k.PublishedAt), at(k.RetiredAt), at(k.RevokedAt)})
	}
	return out, nil
}

// NotDeleted is a private key or temporary file that a command could not delete. The command's change is made.
type NotDeleted struct {
	Path string
	Err  error
}

func (e *NotDeleted) Error() string { return "could not delete " + e.Path + ": " + e.Err.Error() }
func (e *NotDeleted) Unwrap() error { return e.Err }

// revokedIn marks the sets the database holds as revoked, whatever the file says.
func revokedIn(s *stored, revoked []string, now time.Time) (marked bool) {
	for i := range s.Sets {
		if k := &s.Sets[i]; k.Status != "revoked" && slices.Contains(revoked, k.ID) {
			k.Status, k.RevokedAt, marked = "revoked", now.Unix(), true
		}
	}
	return marked
}

// Manage runs one changing command: new, activate, retire, revoke or prune. revoked names the sets the database
// holds as revoked, nil when it was not asked. A refused command writes nothing. With a *NotDeleted error the
// change is made and returned all the same.
func Manage(dir, command, id string, emergency bool, now time.Time, revoked []string) (Change, error) {
	var none Change
	if _, err := os.Stat(filepath.Join(dir, "keys.json")); err != nil {
		return none, err
	}
	unlock, err := lockDir(dir)
	if err != nil {
		return none, err
	}
	defer unlock()
	s, _, err := read(dir)
	if err != nil {
		return none, err
	}
	// the file catches up with the database, but not for a revoke, which is about to say so itself
	marked := command != "revoke" && revokedIn(&s, revoked, now)
	change, write, err := apply(&s, command, id, emergency, now)
	if err != nil {
		return none, err
	}
	if change.Action != "" { // in the same write as the change
		id := make([]byte, 16)
		rand.Read(id)
		s.Unrecorded = append(s.Unrecorded, Pending{hex.EncodeToString(id), change.Action, change.KeySet, now.Unix()})
		write = true
	}
	if write || marked {
		if err := save(dir, &s); err != nil {
			return none, err
		}
	}
	return change, tidy(dir, s)
}

// apply is the transition table. write says whether the sets changed.
func apply(s *stored, command, id string, emergency bool, now time.Time) (c Change, write bool, err error) {
	if command == "new" {
		set, err := newSet(now, "next")
		if err != nil {
			return c, false, err
		}
		set.PublishedAt = now.Unix()
		s.Sets = append(s.Sets, set)
		return Change{"keys.new", set.ID, set.ID + " is published as next; it may sign from " +
			now.Add(publishFirst).UTC().Format(time.RFC3339)}, true, nil
	}
	if command == "prune" {
		var gone []string
		s.Sets = slices.DeleteFunc(s.Sets, func(k storedSet) bool {
			old := k.Status == "retired" && now.Sub(at(k.RetiredAt)) >= keepRetired
			if old {
				gone = append(gone, k.ID)
			}
			return old
		})
		if len(gone) == 0 {
			return Change{Note: "nothing has been retired for 30 days"}, false, nil
		}
		return Change{"keys.prune", strings.Join(gone, ","), "removed " + strings.Join(gone, ", ")}, true, nil
	}
	i := slices.IndexFunc(s.Sets, func(k storedSet) bool { return k.ID == id })
	if i < 0 {
		return c, false, fmt.Errorf("there is no key set %q", id)
	}
	k := &s.Sets[i]
	switch command {
	case "activate":
		switch {
		case k.Status == "active":
			return Change{Note: id + " is already active"}, false, nil
		case k.Status != "next":
			return c, false, fmt.Errorf("%s is %s and cannot sign again", id, k.Status)
		case !emergency && now.Sub(at(k.PublishedAt)) < publishFirst:
			return c, false, fmt.Errorf("%s was published less than 24 h ago; it may sign from %s "+
				"(--emergency skips the wait, for after a revocation)", id,
				at(k.PublishedAt).Add(publishFirst).Format(time.RFC3339))
		case now.Unix() > k.NotAfter:
			return c, false, fmt.Errorf("%s has expired", id)
		}
		note := id + " signs now"
		for j := range s.Sets {
			if s.Sets[j].Status == "active" {
				s.Sets[j].Status, s.Sets[j].RetiredAt = "retired", now.Unix()
				note += "; " + s.Sets[j].ID + " is retired and its private keys are deleted"
			}
		}
		k.Status = "active"
		return Change{"keys.activate", id, note}, true, nil
	case "retire":
		switch k.Status {
		case "retired":
			return Change{Note: id + " is already retired"}, false, nil
		case "active":
			return c, false, fmt.Errorf("nothing else would sign; use activate with the set that takes over from %s", id)
		}
		return c, false, fmt.Errorf("%s is %s and cannot be retired", id, k.Status)
	case "revoke":
		if k.Status == "revoked" {
			return Change{"keys.revoke", id, id + " was already revoked; recorded again"}, false, nil
		}
		note := id + " is revoked"
		if k.Status == "active" {
			note += "; NOTHING SIGNS NOW: run \"telcoguard keys new\" (unless a next set exists) and then " +
				"\"telcoguard keys activate --emergency <tg_ks>\""
		}
		k.Status, k.RevokedAt = "revoked", now.Unix()
		return Change{"keys.revoke", id, note}, true, nil
	}
	return c, false, errors.New("unknown key command " + command)
}

// save moves any private keys still in the file to files of their own, and then writes keys.json.
func save(dir string, s *stored) error {
	if err := os.MkdirAll(filepath.Join(dir, "private"), 0o700); err != nil {
		return err
	}
	sets, err := publics(s.Sets)
	if err != nil {
		return err
	}
	for i := range s.Sets {
		k := &s.Sets[i]
		if len(k.ES256) == 0 {
			continue
		}
		if k.ES256Public, err = sets[i].ec.Bytes(); err != nil {
			return err
		}
		k.MLDSAPublic = sets[i].pq.Bytes()
		if k.Status == "next" || k.Status == "active" {
			raw, err := json.Marshal(privateKeys{k.ES256, k.MLDSA})
			if err != nil {
				return err
			}
			if err := replace(privatePath(dir, k.ID), raw); err != nil {
				return err
			}
		}
		k.ES256, k.MLDSA = nil, nil
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return replace(filepath.Join(dir, "keys.json"), raw)
}

// tidy deletes the private files of every set that may not sign again, and temporary files, also those a command
// that died left: one of them can hold private keys. The caller holds the lock. It deletes what it can and
// reports the first that it could not.
func tidy(dir string, s stored) error {
	var first error
	remove := func(path string) {
		err := os.Remove(path)
		if err == nil {
			err = syncDir(filepath.Dir(path))
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) && first == nil {
			first = &NotDeleted{path, err}
		}
	}
	temporaries, err := filepath.Glob(filepath.Join(dir, "keys-*"))
	if err != nil {
		return err
	}
	for _, path := range temporaries {
		remove(path)
	}
	files, err := os.ReadDir(filepath.Join(dir, "private"))
	if errors.Is(err, fs.ErrNotExist) {
		return first
	}
	if err != nil {
		return &NotDeleted{filepath.Join(dir, "private"), err}
	}
	for _, f := range files {
		may := slices.ContainsFunc(s.Sets, func(k storedSet) bool {
			return f.Name() == k.ID+".json" && (k.Status == "next" || k.Status == "active")
		})
		if !may {
			remove(filepath.Join(dir, "private", f.Name()))
		}
	}
	return first
}
