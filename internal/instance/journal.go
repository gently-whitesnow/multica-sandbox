package instance

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

// Attempt identifies a dispatch without storing its prompt or credentials.
type Attempt struct {
	TaskID       string    `json:"task_id"`
	RuntimeID    string    `json:"runtime_id"`
	DispatchedAt time.Time `json:"dispatched_at"`
}

func (a Attempt) valid() bool {
	return canonicalID(a.TaskID) && canonicalID(a.RuntimeID) && !a.DispatchedAt.IsZero()
}

func canonicalID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id != uuid.Nil && s == id.String()
}

// Journal records ownership before Start. Its directory belongs to a single
// slot and the caller must hold that slot's process lock, including on recovery.
type Journal struct{ dir string }

func OpenJournal(dir string) (Journal, error) {
	if !filepath.IsAbs(dir) {
		return Journal{}, errors.New("absolute attempt journal directory required")
	}
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return Journal{}, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return Journal{}, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return Journal{}, errors.New("private attempt journal directory required")
	}
	if err := syncDirectory(filepath.Dir(dir)); err != nil {
		return Journal{}, err
	}
	return Journal{dir: dir}, nil
}

// Remember must succeed before sending Start. A different dispatch for the same
// task may not replace an unresolved record.
func (j Journal) Remember(a Attempt) error {
	if !a.valid() {
		return errors.New("invalid attempt journal record")
	}
	path := filepath.Join(j.dir, a.TaskID+".json")
	if current, err := readAttempt(path); err == nil {
		if !sameAttempt(current, a) {
			return errors.New("unresolved dispatch in attempt journal")
		}
		return syncDirectory(j.dir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return publishAttempt(j.dir, path, a)
}

func publishAttempt(dir, path string, a Attempt) error {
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
func (j Journal) Pending() ([]Attempt, error) {
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return nil, err
	}
	var pending []Attempt
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			continue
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
func (j Journal) Forget(a Attempt) error {
	if !a.valid() {
		return errors.New("invalid attempt journal record")
	}
	path := filepath.Join(j.dir, a.TaskID+".json")
	current, err := readAttempt(path)
	if errors.Is(err, os.ErrNotExist) {
		return syncDirectory(j.dir)
	}
	if err != nil {
		return err
	}
	if !sameAttempt(current, a) {
		return errors.New("attempt journal dispatch mismatch")
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDirectory(j.dir)
}

func sameAttempt(a, b Attempt) bool {
	return a.TaskID == b.TaskID && a.RuntimeID == b.RuntimeID && a.DispatchedAt.Equal(b.DispatchedAt)
}

func readAttempt(path string) (Attempt, error) {
	var a Attempt
	data, err := os.ReadFile(path)
	if err != nil {
		return a, err
	}
	if err := json.Unmarshal(data, &a); err != nil || !a.valid() || a.TaskID+".json" != filepath.Base(path) {
		return Attempt{}, fmt.Errorf("invalid attempt journal file %q", filepath.Base(path))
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
