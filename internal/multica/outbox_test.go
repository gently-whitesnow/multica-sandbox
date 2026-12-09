package multica

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type terminalServer struct {
	mu     sync.Mutex
	status []int
	bodies []map[string]any
}

func (s *terminalServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.bodies = append(s.bodies, body)
	code := 200
	if len(s.status) > 0 {
		code, s.status = s.status[0], s.status[1:]
	}
	w.WriteHeader(code)
}

func instantRetries(t *testing.T) {
	sleep := retrySleep
	retrySleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	t.Cleanup(func() { retrySleep = sleep })
}

func outboxClient(t *testing.T, s *terminalServer) (*Client, string) {
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	c, err := New(server.URL, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "reports")
	if err = c.UseOutbox(dir); err != nil {
		t.Fatal(err)
	}
	return c, dir
}

func queued(t *testing.T, dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() {
			n++
		}
	}
	return n
}

func TestTerminalReportRetriesTransientErrorsOnly(t *testing.T) {
	instantRetries(t)
	for _, tc := range []struct {
		status   []int
		requests int
		ok       bool
	}{{[]int{503, 429, 408}, 4, true}, {[]int{400}, 1, false}, {[]int{502, 502, 502, 502, 502, 502}, 6, false}} {
		s := &terminalServer{status: tc.status}
		server := httptest.NewServer(s)
		c, _ := New(server.URL, "fixture")
		err := c.Deliver(context.Background(), Terminal{Task: testID, Output: "done"})
		server.Close()
		if (err == nil) != tc.ok || len(s.bodies) != tc.requests {
			t.Fatalf("status=%v error=%v requests=%d", tc.status, err, len(s.bodies))
		}
	}
}

func TestQueuedReportSurvivesOutageAndReplays(t *testing.T) {
	instantRetries(t)
	s := &terminalServer{status: []int{503}}
	c, dir := outboxClient(t, s)
	err := c.Deliver(context.Background(), Terminal{Task: testID, Failed: true, Error: "opencode timed out after 1m0s", Reason: "timeout", Session: "ses_x", WorkDir: "volume", Retired: "ses_old"})
	if !errors.Is(err, ErrDeferred) || queued(t, dir) != 1 {
		t.Fatalf("report not durably deferred: %v", err)
	}
	if n, err := c.Replay(context.Background()); n != 0 || err != nil {
		t.Fatal("replayed before backoff elapsed", n, err)
	}
	c.outbox.now = func() time.Time { return time.Now().Add(time.Hour) }
	if n, err := c.Replay(context.Background()); n != 1 || err != nil || queued(t, dir) != 0 {
		t.Fatal("queued report not replayed", n, err)
	}
	last := s.bodies[len(s.bodies)-1]
	if last["failure_reason"] != "timeout" || last["session_id"] != "ses_x" || last["work_dir"] != "volume" || last["retired_session_id"] != "ses_old" || last["session_rollout_missing"] != nil {
		t.Fatalf("replayed payload changed: %v", last)
	}
}

func TestHandoverReplayBypassesBackoffAndAcknowledgesMissingTask(t *testing.T) {
	s := &terminalServer{status: []int{503, 404}}
	c, dir := outboxClient(t, s)
	c.outbox.now = func() time.Time { return time.Unix(100, 0) }
	ack := ""
	c.OnTerminalReplay(func(id string) error { ack = id; return nil })
	if err := c.Deliver(t.Context(), Terminal{Task: testID}); !errors.Is(err, ErrDeferred) {
		t.Fatalf("expected deferred report: %v", err)
	}
	if n, err := c.Replay(t.Context()); n != 0 || err != nil {
		t.Fatalf("normal replay ignored backoff: %d %v", n, err)
	}
	if n, err := c.ReplayNow(t.Context()); n != 1 || err != nil || ack != testID || queued(t, dir) != 0 {
		t.Fatalf("handover replay = %d, %v; ack = %q", n, err, ack)
	}
}

func TestQueuedReportDefersAfterOneAttemptAndReplaysWithBackoff(t *testing.T) {
	sleep := retrySleep
	retrySleep = func(context.Context, time.Duration) error {
		t.Error("a durably queued report waited for online retries")
		return nil
	}
	t.Cleanup(func() { retrySleep = sleep })
	s := &terminalServer{status: []int{503, 502, 500, 429, 503, 503}}
	c, dir := outboxClient(t, s)
	now := time.Now()
	c.outbox.now = func() time.Time { return now }
	if err := c.Deliver(context.Background(), Terminal{Task: testID}); !errors.Is(err, ErrDeferred) || len(s.bodies) != 1 {
		t.Fatalf("deferred=%v requests=%d", err, len(s.bodies))
	}
	// Replay keeps the upstream spacing: 5 s doubling, like the 4 s doubling online schedule.
	for i, delay := range []time.Duration{5, 10, 20, 40, 80, 160} {
		now = now.Add(delay*time.Second - time.Millisecond)
		_, _ = c.Replay(context.Background())
		if len(s.bodies) != i+1 {
			t.Fatalf("replay %d before its %ds backoff", i+1, delay)
		}
		now = now.Add(time.Millisecond)
		_, _ = c.Replay(context.Background())
		if len(s.bodies) != i+2 {
			t.Fatalf("replay %d not due after %ds", i+1, delay)
		}
	}
	if queued(t, dir) != 0 {
		t.Fatal("acknowledged report still queued")
	}
	st, err := c.Pending()
	if err != nil || st.Queued != 0 || st.Quarantined != 0 {
		t.Fatalf("pending after replay=%+v err=%v", st, err)
	}
}

func TestOutboxPendingTracksDeferredAndQuarantinedReports(t *testing.T) {
	s := &terminalServer{status: []int{503}}
	c, _ := outboxClient(t, s)
	now := time.Now()
	c.outbox.now = func() time.Time { return now }
	if st, err := c.Pending(); err != nil || st.Queued != 0 || st.Quarantined != 0 {
		t.Fatalf("initial pending=%+v err=%v", st, err)
	}
	if err := c.Deliver(context.Background(), Terminal{Task: testID}); !errors.Is(err, ErrDeferred) {
		t.Fatalf("expected ErrDeferred, got %v", err)
	}
	if st, err := c.Pending(); err != nil || st.Queued != 1 || st.Quarantined != 0 {
		t.Fatalf("deferred pending=%+v err=%v", st, err)
	}
	now = now.Add(10 * time.Second)
	if delivered, err := c.Replay(context.Background()); err != nil || delivered != 1 {
		t.Fatalf("replay delivered=%d err=%v", delivered, err)
	}
	if st, err := c.Pending(); err != nil || st.Queued != 0 || st.Quarantined != 0 {
		t.Fatalf("post-replay pending=%+v err=%v", st, err)
	}

	// Repeated explicit rejection moves report into failed/; Pending must surface it as quarantined.
	qs := &terminalServer{status: []int{400, 400, 400}}
	qc, _ := outboxClient(t, qs)
	qnow := time.Now()
	qc.outbox.now = func() time.Time { return qnow }
	if err := qc.Deliver(context.Background(), Terminal{Task: testID}); !errors.Is(err, ErrDeferred) {
		t.Fatalf("expected ErrDeferred, got %v", err)
	}
	qnow = qnow.Add(10 * time.Second)
	_, _ = qc.Replay(context.Background())
	qnow = qnow.Add(15 * time.Minute)
	_, _ = qc.Replay(context.Background())
	st, err := qc.Pending()
	if err != nil || st.Queued != 0 || st.Quarantined != 1 {
		t.Fatalf("quarantined pending=%+v err=%v", st, err)
	}
}

func TestUnpersistedReportKeepsOnlineRetries(t *testing.T) {
	instantRetries(t)
	s := &terminalServer{status: []int{503, 503}}
	c, dir := outboxClient(t, s)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := c.Deliver(context.Background(), Terminal{Task: testID}); err != nil || len(s.bodies) != 3 {
		t.Fatalf("error=%v requests=%d", err, len(s.bodies))
	}
}

func TestRepeatedRejectionQuarantinesOnlyAfterAge(t *testing.T) {
	instantRetries(t)
	s := &terminalServer{status: []int{400, 400, 400, 400}}
	c, dir := outboxClient(t, s)
	now := time.Now()
	c.outbox.now = func() time.Time { return now }
	if err := c.Deliver(context.Background(), Terminal{Task: testID}); !errors.Is(err, ErrDeferred) {
		t.Fatal(err)
	}
	for range 2 {
		now = now.Add(time.Minute)
		_, _ = c.Replay(context.Background())
	}
	if queued(t, dir) != 1 {
		t.Fatal("quick rejections quarantined the report")
	}
	now = now.Add(rejectionAge)
	_, _ = c.Replay(context.Background())
	if queued(t, dir) != 0 || queued(t, filepath.Join(dir, "failed")) != 1 {
		t.Fatal("persistent rejection not quarantined")
	}
}

func TestInFlightReportIsNotReplayedTwice(t *testing.T) {
	s := &terminalServer{}
	c, _ := outboxClient(t, s)
	if err := c.outbox.save(pending{Version: 1, Terminal: Terminal{Task: testID}}); err != nil {
		t.Fatal(err)
	}
	c.outbox.begin(testID)
	if n, _ := c.Replay(context.Background()); n != 0 || len(s.bodies) != 0 {
		t.Fatal("concurrent delivery")
	}
}
