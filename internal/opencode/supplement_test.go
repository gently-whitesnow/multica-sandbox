package opencode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
)

func TestActiveSupplementAcknowledgementReplay(t *testing.T) {
	const task = "20000000-0000-4000-8000-000000000001"
	const first = "30000000-0000-4000-8000-000000000001"
	const second = "30000000-0000-4000-8000-000000000002"
	const attachment = "40000000-0000-4000-8000-000000000001"
	prefix := "/api/daemon/tasks/" + task + "/supplements/"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var mu sync.Mutex
	var traffic, injected []string
	claims := []multica.Supplement{
		{CommentID: first, AuthorType: "member", Content: "first guidance", Attachments: []multica.Attachment{{ID: attachment, Filename: "proof.txt"}}},
		{CommentID: first},
		{CommentID: second, AuthorType: "agent", Content: "second guidance"},
	}
	acked := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		action := strings.TrimPrefix(req.URL.Path, prefix)
		traffic = append(traffic, action)
		if action == "claim" {
			if len(claims) == 0 {
				_, _ = w.Write([]byte("{}"))
				return
			}
			_ = json.NewEncoder(w).Encode(claims[0])
			claims = claims[1:]
			return
		}
		var ack struct{ Delivered bool }
		if err := json.NewDecoder(req.Body).Decode(&ack); err != nil || !ack.Delivered {
			t.Error("expected positive acknowledgement")
		}
		if len(traffic) == 2 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
			} else {
				_ = conn.Close()
			}
			return
		}
		if action == second+"/ack" {
			close(acked)
		}
	}))
	defer server.Close()
	api, err := multica.New(server.URL, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	agent := &fakeAgent{version: "2.5.1",
		updates: []map[string]any{{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "working"}}},
		steer: func(raw json.RawMessage) any {
			mu.Lock()
			defer mu.Unlock()
			injected = append(injected, string(raw))
			return map[string]string{"outcome": "injected"}
		},
	}
	go func() {
		select {
		case <-acked:
			cancel()
		case <-ctx.Done():
		}
	}()
	taskClaim := safeTask()
	taskClaim.ID, taskClaim.SupplementNegotiated = task, true
	run := &running{adapter: &Adapter{Supplements: api}, task: taskClaim}
	if err := turnWith(t, ctx, agent, run); err != context.Canceled {
		t.Fatalf("active turn did not cancel: %v", err)
	}
	if _, ok := agent.called("session/cancel"); !ok {
		t.Fatal("cancellation did not reach ACP")
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"claim", first + "/ack", first + "/ack", "claim", first + "/ack", "claim", second + "/ack"}
	if len(traffic) < len(want) || !reflect.DeepEqual(traffic[:len(want)], want) {
		t.Fatalf("claim and ack order: %v", traffic)
	}
	if len(injected) != 2 || !strings.Contains(injected[0], "first guidance") || !strings.Contains(injected[0], attachment) ||
		!strings.Contains(injected[1], "second guidance") || !strings.Contains(injected[1], "An agent") {
		t.Fatalf("injected %v", injected)
	}
}
