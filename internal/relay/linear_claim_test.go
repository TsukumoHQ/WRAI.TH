package relay

import (
	"context"
	"reflect"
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

// start_task by the agent already on a Linear ticket in progress answers with
// the task as it is: nothing written, no event, nothing sent to Linear. Anyone
// else, and a native task, keep the refusal.
func TestLateLinearRead_StartByTheHolderChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name, agent string
		native      bool
		wantErr     bool
	}{
		{"holder", "dev-a", false, false},
		{"another agent", "dev-b", false, true},
		{"holder of a native task", "dev-a", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := testHandlers(t)
			pushed := make(chan string, 8)
			h.SetConnector(&fakeTaskConn{onPushStatus: func(_, status, _ string) error {
				pushed <- status
				return nil
			}})
			var id string
			if tc.native {
				task, err := h.db.DispatchTask("p", "dev-a", "lead", "native", "", "P2", nil, nil, db.TypedTicket{}, false, nil)
				if err != nil {
					t.Fatal(err)
				}
				id = task.ID
				if _, err := h.db.StartTask(id, "dev-a", "p"); err != nil {
					t.Fatal(err)
				}
			} else {
				var err error
				id, _, err = h.db.UpsertLinearMirror(db.LinearMirrorSeed{
					Project: "p", LinearIssueID: "i-1", ProfileSlug: "dev-a", Title: "dragged", Status: "in-progress",
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.db.ClaimTask(id, "dev-a", "p"); err != nil {
					t.Fatal(err)
				}
			}
			before, err := h.db.GetTask(id, "p")
			if err != nil {
				t.Fatal(err)
			}
			events := len(h.events.Recent("p", 100))

			res, err := h.HandleStartTask(context.Background(), call(map[string]any{"as": tc.agent, "project": "p", "task_id": id}))
			if err != nil {
				t.Fatal(err)
			}
			if res.IsError != tc.wantErr {
				t.Errorf("refused = %v, want %v: %v", res.IsError, tc.wantErr, res.Content)
			}
			after, err := h.db.GetTask(id, "p")
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Errorf("the task changed:\nbefore %+v\nafter  %+v", before, after)
			}
			if got := len(h.events.Recent("p", 100)); got != events {
				t.Errorf("%d event(s) emitted, want 0", got-events)
			}
			select {
			case got := <-pushed:
				t.Errorf("pushed %q to Linear, want nothing", got)
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}
