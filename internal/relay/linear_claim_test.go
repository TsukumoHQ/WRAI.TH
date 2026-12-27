package relay

import (
	"context"
	"testing"
	"time"

	"agent-relay/internal/db"

	"github.com/mark3labs/mcp-go/mcp"
)

// A ticket dragged to In Progress in Linear: the routed agent claims it through
// the MCP tools and takes it to review and done, and Linear is moved each time.
func TestClaimLinearInProgressTicketToDone(t *testing.T) {
	h := testHandlers(t)
	pushed := make(chan string, 8)
	h.SetConnector(&fakeTaskConn{onPushStatus: func(issueID, status, _ string) error {
		pushed <- issueID + " " + status
		return nil
	}})
	id, _, err := h.db.UpsertLinearMirror(db.LinearMirrorSeed{
		Project: "p", LinearIssueID: "i-1", ProfileSlug: "dev-a", Title: "dragged", Status: "in-progress",
	})
	if err != nil {
		t.Fatalf("UpsertLinearMirror: %v", err)
	}

	steps := []struct {
		name       string
		tool       func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
		wantStatus string
		wantPush   string
	}{
		{"claim_task", h.HandleClaimTask, "in-progress", "i-1 accepted"}, // a no-op in Linear (W5)
		{"review_task", h.HandleReviewTask, "in-review", "i-1 in-review"},
		{"complete_task", h.HandleCompleteTask, "done", "i-1 done"},
	}
	for _, s := range steps {
		res, err := s.tool(context.Background(), call(map[string]any{"as": "dev-a", "project": "p", "task_id": id}))
		if err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if got := parseJSON(t, res)["status"]; got != s.wantStatus {
			t.Fatalf("%s: status = %v, want %s", s.name, got, s.wantStatus)
		}
		select {
		case got := <-pushed:
			if got != s.wantPush {
				t.Errorf("%s pushed %q, want %q", s.name, got, s.wantPush)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s pushed nothing to Linear", s.name)
		}
	}
}
