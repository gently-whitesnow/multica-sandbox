package instance

import (
	"os"
	"path/filepath"
	"sync"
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
	if another, err := OpenJournal(path); err == nil {
		another.Close()
		t.Fatal("journal opened while held")
	}
	j.Close()
	j, err = OpenJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.Close)
	if got, err := j.Pending(); err != nil || len(got) != 1 || !sameAttempt(got[0].Attempt, a) || got[0].State != Claimed {
		t.Fatalf("pending: %v, %v", got, err)
	}
	newDispatch := a
	newDispatch.DispatchedAt = a.DispatchedAt.Add(time.Second)
	if j.Remember(newDispatch) == nil || j.Forget(newDispatch) == nil || j.MarkStarted(newDispatch) == nil {
		t.Fatal("mismatched dispatch modified ownership")
	}
	if err := j.MarkStarting(a); err != nil {
		t.Fatal(err)
	}
	if err := j.MarkStarted(a); err != nil {
		t.Fatal(err)
	}
	if err := j.Remember(a); err != nil {
		t.Fatal(err)
	}
	j.Close()
	j, err = OpenJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.Close)
	if got, err := j.Pending(); err != nil || len(got) != 1 || got[0].State != Started {
		t.Fatalf("confirmed start not preserved: %v, %v", got, err)
	}
	if err := j.Forget(a); err != nil {
		t.Fatal(err)
	}
	if got, err := j.Pending(); err != nil || len(got) != 0 {
		t.Fatalf("forgotten attempt still pending: %v, %v", got, err)
	}
}

func TestAttemptJournalRejectsNoncanonicalDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blue")
	if j, err := OpenJournal(path + "/"); err == nil {
		j.Close()
		t.Fatal("accepted a directory path with trailing slash")
	}
}

func TestAttemptJournalRejectsCorruptRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blue")
	j, err := OpenJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.Close)
	if err := os.WriteFile(filepath.Join(path, "invalid.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Pending(); err == nil {
		t.Fatal("corrupt committed record did not fail recovery")
	}
}

func TestAttemptJournalSerializesDispatches(t *testing.T) {
	j, err := OpenJournal(filepath.Join(t.TempDir(), "blue"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.Close)
	a := Attempt{"10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002", time.Now().UTC()}
	var wg sync.WaitGroup
	results := make(chan error, 16)
	for i := range cap(results) {
		b := a
		b.DispatchedAt = a.DispatchedAt.Add(time.Duration(i) * time.Second)
		wg.Go(func() { results <- j.Remember(b) })
	}
	wg.Wait()
	close(results)
	var ok int
	for err := range results {
		if err == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("accepted %d concurrent dispatches for one task", ok)
	}
}
