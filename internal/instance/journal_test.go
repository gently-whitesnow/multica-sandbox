package instance

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAttemptJournalSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blue")
	a := Attempt{"10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002", time.Now().UTC()}
	j, err := OpenJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Remember(a); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, ".attempt-incomplete"), []byte("unfinished"), 0600); err != nil {
		t.Fatal(err)
	}
	j, err = OpenJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := j.Pending(); err != nil || len(got) != 1 || !sameAttempt(got[0], a) {
		t.Fatalf("pending: %v, %v", got, err)
	}
	newDispatch := a
	newDispatch.DispatchedAt = a.DispatchedAt.Add(time.Second)
	if j.Remember(newDispatch) == nil || j.Forget(newDispatch) == nil {
		t.Fatal("mismatched dispatch modified ownership")
	}
	if err := j.Forget(a); err != nil {
		t.Fatal(err)
	}
	if got, err := j.Pending(); err != nil || len(got) != 0 {
		t.Fatalf("forgotten attempt still pending: %v, %v", got, err)
	}
}

func TestAttemptJournalRejectsCorruptRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blue")
	j, err := OpenJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "invalid.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Pending(); err == nil {
		t.Fatal("corrupt committed record did not fail recovery")
	}
}
