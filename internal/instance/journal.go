package instance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Attempt identifies a dispatch without storing its prompt or credentials.
type Attempt struct {
	TaskID       string    `json:"task_id"`
	RuntimeID    string    `json:"runtime_id"`
	DispatchedAt time.Time `json:"dispatched_at"`
}

type AttemptState string

const (
	Claimed        AttemptState = "claimed"
	Starting       AttemptState = "starting"
	Started        AttemptState = "started"
	journalVersion              = 1
)

type AttemptRecord struct {
	Attempt
	Version int          `json:"version"`
	State   AttemptState `json:"state"`
}

func (a Attempt) valid() bool {
	return canonicalID(a.TaskID) && canonicalID(a.RuntimeID) && !a.DispatchedAt.IsZero()
}

func canonicalID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id != uuid.Nil && s == id.String()
}

// Journal serializes access in-process and holds a filesystem lock until Close.
// Recovery additionally requires proof that the slot's workloads have stopped.
type Journal struct {
	mu      sync.Mutex
	dir     string
	release func()
}

func OpenJournal(dir string) (*Journal, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return nil, errors.New("canonical absolute attempt journal directory required")
	}
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("private attempt journal directory required")
	}
	if err := syncDirectory(filepath.Dir(dir)); err != nil {
		return nil, err
	}
	release, err := Lock(filepath.Join(dir, ".lock"))
	if err != nil {
		return nil, err
	}
	return &Journal{dir: dir, release: release}, nil
}

func (j *Journal) Close() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.release != nil {
		j.release()
		j.release = nil
	}
}

// Remember must succeed before sending Start. A different dispatch for the same
// task may not replace an unresolved record.
func (j *Journal) Remember(a Attempt) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.check(a); err != nil {
		return err
	}
	path := filepath.Join(j.dir, a.TaskID+".json")
	if current, err := readAttempt(path); err == nil {
		if !sameAttempt(current.Attempt, a) {
			return errors.New("unresolved dispatch in attempt journal")
		}
		return syncDirectory(j.dir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return publishAttempt(j.dir, path, AttemptRecord{a, journalVersion, Claimed})
}

// MarkStarting records that Start may reach the server even without a response.
func (j *Journal) MarkStarting(a Attempt) error { return j.advance(a, Claimed, Starting) }

// MarkStarted must follow an acknowledged Start and precede workload launch.
func (j *Journal) MarkStarted(a Attempt) error {
	return j.advance(a, Starting, Started)
}

func (j *Journal) advance(a Attempt, from, to AttemptState) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.check(a); err != nil {
		return err
	}
	path := filepath.Join(j.dir, a.TaskID+".json")
	current, err := readAttempt(path)
	if err != nil {
		return err
	}
	if !sameAttempt(current.Attempt, a) {
		return errors.New("attempt journal dispatch mismatch")
	}
	if current.State == to {
		return syncDirectory(j.dir)
	}
	if current.State != from {
		return errors.New("invalid attempt journal transition")
	}
	current.State = to
	return publishAttempt(j.dir, path, current)
}

func (j *Journal) check(a Attempt) error {
	if j.release == nil || !a.valid() {
		return errors.New("closed journal or invalid attempt record")
	}
	return nil
}

func publishAttempt(dir, path string, a AttemptRecord) error {
	f, err := os.CreateTemp(dir, ".attempt-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(a)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDirectory(dir)
}

// Pending fails closed on malformed committed records. Incomplete temporary
// writes cannot precede Start and are ignored.
func (j *Journal) Pending() ([]AttemptRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.release == nil {
		return nil, errors.New("closed attempt journal")
	}
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return nil, err
	}
	var pending []AttemptRecord
	for _, entry := range entries {
		if entry.Name() == ".lock" || strings.HasPrefix(entry.Name(), ".attempt-") && entry.Type().IsRegular() {
			continue
		}
		if !entry.Type().IsRegular() || filepath.Ext(entry.Name()) != ".json" {
			return nil, fmt.Errorf("unexpected attempt journal entry %q", entry.Name())
		}
		a, err := readAttempt(filepath.Join(j.dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		pending = append(pending, a)
	}
	return pending, nil
}

// Forget removes only the recorded dispatch after its outcome has settled.
func (j *Journal) Forget(a Attempt) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.check(a); err != nil {
		return err
	}
	path := filepath.Join(j.dir, a.TaskID+".json")
	current, err := readAttempt(path)
	if errors.Is(err, os.ErrNotExist) {
		return syncDirectory(j.dir)
	}
	if err != nil {
		return err
	}
	if !sameAttempt(current.Attempt, a) {
		return errors.New("attempt journal dispatch mismatch")
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDirectory(j.dir)
}

// Acknowledge removes the confirmed execution whose terminal report was replayed.
// An unconfirmed dispatch must never be removed by a result callback.
func (j *Journal) Acknowledge(id string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.release == nil || !canonicalID(id) {
		return errors.New("closed journal or invalid task ID")
	}
	path := filepath.Join(j.dir, id+".json")
	record, err := readAttempt(path)
	if errors.Is(err, os.ErrNotExist) {
		return syncDirectory(j.dir)
	}
	if err != nil {
		return err
	}
	if record.State != Started {
		return errors.New("cannot acknowledge an unconfirmed start")
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDirectory(j.dir)
}

func sameAttempt(a, b Attempt) bool {
	return a.TaskID == b.TaskID && a.RuntimeID == b.RuntimeID && a.DispatchedAt.Equal(b.DispatchedAt)
}

func readAttempt(path string) (AttemptRecord, error) {
	var a AttemptRecord
	info, err := os.Lstat(path)
	if err != nil {
		return a, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 {
		return a, fmt.Errorf("invalid attempt journal file %q", filepath.Base(path))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return a, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&a) != nil || dec.Decode(new(any)) != io.EOF || !a.valid() || a.TaskID+".json" != filepath.Base(path) ||
		a.Version != journalVersion || (a.State != Claimed && a.State != Starting && a.State != Started) {
		return AttemptRecord{}, fmt.Errorf("invalid attempt journal file %q", filepath.Base(path))
	}
	return a, nil
}

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
