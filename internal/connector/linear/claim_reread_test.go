package linear

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agent-relay/internal/connector"
)

// pollOneIssue serves a single routed issue in the given state and returns a
// poll function plus the wakes sent so far.
func pollOneIssue(t *testing.T, c *Connector, stateName, stateType string) (poll func(), wakes *[]string) {
	t.Helper()
	wakes = &[]string{}
	c.SetEventSink(func(e connector.TaskEvent) { *wakes = append(*wakes, e.Type+" "+e.Agent) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(readQuery(r), "TeamOpenIssues") {
			writeData(w, `{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[
				{"id":"i-1","identifier":"SYN-1","number":1,"title":"dragged","url":"u1","state":{"id":"s1","name":"`+stateName+`","type":"`+stateType+`"},"project":{"id":"proj-1","name":"p"},"labels":{"nodes":[]}}
			]}}`)
			return
		}
		writeData(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	c.gql.url = srv.URL
	return func() {
		t.Helper()
		if _, err := c.ReconcileCycle(c.project); err != nil {
			t.Fatalf("ReconcileCycle: %v", err)
		}
	}, wakes
}

// An issue dragged to In Progress wakes its agent once; the agent claims it and
// the next read neither drops the lease nor wakes it again.
func TestReconcileAfterClaimOfInProgressIssue(t *testing.T) {
	database := newTestDB(t)
	c := newTestConn(t, database)
	database.SetSetting("linear_routing", `{"proj-1":"dev-a"}`)
	poll, wakes := pollOneIssue(t, c, "In Progress", "started")

	poll()
	if len(*wakes) != 1 || (*wakes)[0] != "task.dispatched dev-a" {
		t.Fatalf("first read wakes = %v, want one for dev-a", *wakes)
	}
	task, _ := database.GetTaskByLinearIssueID(c.project, "i-1")
	if _, err := database.ClaimTask(task.ID, "dev-a", c.project); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}

	poll()
	got, _ := database.GetTaskByLinearIssueID(c.project, "i-1")
	if got.Status != "in-progress" || got.LeaseHolder == nil || *got.LeaseHolder != "dev-a" || got.LeaseGeneration != 1 {
		t.Errorf("after the next read: status %q holder %v generation %d, want in-progress held by dev-a at 1",
			got.Status, got.LeaseHolder, got.LeaseGeneration)
	}
	if len(*wakes) != 1 {
		t.Errorf("wakes after the next read = %v, want still one", *wakes)
	}
}

// A ticket claimed while still Todo stays claimed through the next read.
func TestReconcileKeepsClaimOfTodoIssue(t *testing.T) {
	database := newTestDB(t)
	c := newTestConn(t, database)
	database.SetSetting("linear_routing", `{"proj-1":"dev-a"}`)
	poll, wakes := pollOneIssue(t, c, "Todo", "unstarted")

	poll()
	task, _ := database.GetTaskByLinearIssueID(c.project, "i-1")
	if _, err := database.ClaimTask(task.ID, "dev-a", c.project); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	poll()
	got, _ := database.GetTaskByLinearIssueID(c.project, "i-1")
	if got.Status != "accepted" || got.LeaseHolder == nil || *got.LeaseHolder != "dev-a" {
		t.Errorf("after the next read: status %q holder %v, want accepted held by dev-a", got.Status, got.LeaseHolder)
	}
	if len(*wakes) != 0 {
		t.Errorf("wakes = %v, want none for a Todo issue", *wakes)
	}
}
