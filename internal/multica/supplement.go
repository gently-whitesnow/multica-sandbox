package multica

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

const taskSupplementV1 = "task-supplement-v1"

func (c *Client) StartWithSupplement(ctx context.Context, task Task) (bool, error) {
	return c.start(ctx, task, true)
}

func (c *Client) start(ctx context.Context, task Task, offer bool) (bool, error) {
	if !validID(task.ID) {
		return false, errors.New("invalid task ID")
	}
	caps := []string{}
	limit := 0
	if offer {
		caps = append(caps, taskSupplementV1)
		limit = responseLimit
	}
	var response struct {
		Capability string `json:"supplement_capability"`
	}
	body := map[string]any{"runtime_id": task.RuntimeID, "dispatched_at": task.DispatchedAt, "capabilities": caps}
	err := retry(ctx, startRetry, func(ctx context.Context) error {
		data, err := c.send(ctx, http.MethodPost, "/api/daemon/tasks/"+task.ID+"/start", body, limit)
		if err == nil && len(data) > 0 && json.Unmarshal(data, &response) != nil {
			return errors.New("invalid Multica start response")
		}
		return err
	})
	return err == nil && response.Capability == taskSupplementV1, err
}

type Supplement struct {
	CommentID   string       `json:"comment_id"`
	AuthorType  string       `json:"author_type"`
	AuthorName  string       `json:"author_name"`
	Content     string       `json:"content"`
	Attachments []Attachment `json:"attachments"`
}

// ClaimSupplement consumes a pending row. Multica v0.15.0 do not replay a lost
// response, so callers must not advance the queue after an uncertain claim.
func (c *Client) ClaimSupplement(ctx context.Context, taskID string) (Supplement, error) {
	var s Supplement
	if !validID(taskID) {
		return s, errors.New("invalid task ID")
	}
	err := c.call(ctx, http.MethodPost, "/api/daemon/tasks/"+taskID+"/supplements/claim",
		map[string]any{"capabilities": []string{"task-supplement-author-v1"}}, &s)
	if err == nil && s.CommentID != "" && !validID(s.CommentID) {
		err = errors.New("invalid supplement comment ID")
	}
	return s, err
}

func (c *Client) AckSupplement(ctx context.Context, taskID, commentID, reason string) error {
	if !validID(commentID) {
		return errors.New("invalid supplement comment ID")
	}
	return retry(ctx, []time.Duration{100 * time.Millisecond, 300 * time.Millisecond}, func(ctx context.Context) error {
		return c.taskPost(ctx, taskID, "supplements/"+commentID+"/ack", map[string]any{"delivered": reason == "", "error": reason})
	})
}
