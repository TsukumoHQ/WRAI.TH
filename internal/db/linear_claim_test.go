package db

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"agent-relay/internal/models"
)

// linearMirror seeds a mirror the way a Linear read does and returns its id.
func linearMirror(t *testing.T, d *DB, issueID, status, linearState string) string {
	t.Helper()
	id, _, err := d.UpsertLinearMirror(linearMirrorSeed(issueID, status, linearState))
	if err != nil {
		t.Fatalf("UpsertLinearMirror: %v", err)
	}
	return id
}

// linearMirrorSeed is an issue routed to dev-a and assigned in Linear to a
// person, who is no relay agent and never stands in for the lease holder.
func linearMirrorSeed(issueID, status, linearState string) LinearMirrorSeed {
	person := "loic"
	return LinearMirrorSeed{
		Project: "p", LinearIssueID: issueID, ProfileSlug: "dev-a", Title: issueID,
		Status: status, LinearState: &linearState, Assignee: &person,
	}
}

func mustGetTask(t *testing.T, d *DB, id string) *models.Task {
	t.Helper()
	task, err := d.GetTask(id, "p")
	if err != nil || task == nil {
		t.Fatalf("GetTask(%s) = %v, %v", id, task, err)
	}
	return task
}

func wantTaskCode(t *testing.T, err error, code string) {
	t.Helper()
	var te *TaskError
	if !errors.As(err, &te) || te.Code != code {
		t.Fatalf("err = %v, want %s", err, code)
	}
}

func TestClaimLinearInProgress_RoutedAgentTakesTheLease(t *testing.T) {
	d := mirrorTestDB(t)
	id := linearMirror(t, d, "i-1", "in-progress", "In Progress")

	got, err := d.ClaimTask(id, "dev-a", "p")
	if err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	for name, task := range map[string]*models.Task{"returned": got, "stored": mustGetTask(t, d, id)} {
		if task.Status != "in-progress" {
			t.Errorf("%s status = %q, want in-progress", name, task.Status)
		}
		if strVal(task.LeaseHolder) != "dev-a" || strVal(task.AssignedTo) != "dev-a" || strVal(task.ClaimedBy) != "dev-a" {
			t.Errorf("%s holder/assigned/claimed = %q/%q/%q, want dev-a", name,
				strVal(task.LeaseHolder), strVal(task.AssignedTo), strVal(task.ClaimedBy))
		}
		if task.LeaseGeneration != 1 || strVal(task.LeaseExpiresAt) == "" || strVal(task.StartedAt) == "" {
			t.Errorf("%s generation/expiry/started = %d/%q/%q, want 1 and both stamped", name,
				task.LeaseGeneration, strVal(task.LeaseExpiresAt), strVal(task.StartedAt))
		}
	}
}

func TestClaimLinearInProgress_ThenReviewAndDone(t *testing.T) {
	d := mirrorTestDB(t)
	id := linearMirror(t, d, "i-1", "in-progress", "In Progress")
	if _, err := d.ClaimTask(id, "dev-a", "p"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	if _, err := d.ReviewTask(id, "dev-a", "p"); err != nil {
		t.Fatalf("ReviewTask: %v", err)
	}
	if _, err := d.CompleteTask(id, "dev-a", "p", nil); err != nil {
		t.Fatalf("CompleteTask: %v", err)
	}
	if got := mustGetTask(t, d, id); got.Status != "done" {
		t.Errorf("status = %q, want done", got.Status)
	}
}

func TestClaimLinearInProgress_OtherAgentRefused(t *testing.T) {
	d := mirrorTestDB(t)
	id := linearMirror(t, d, "i-1", "in-progress", "In Progress")

	_, err := d.ClaimTask(id, "dev-b", "p")
	wantTaskCode(t, err, CodeTaskStateConflict)
	if got := mustGetTask(t, d, id); got.LeaseHolder != nil || got.AssignedTo != nil || got.LeaseGeneration != 0 {
		t.Errorf("refused claim wrote holder %v, assigned %v, generation %d", got.LeaseHolder, got.AssignedTo, got.LeaseGeneration)
	}
	if _, err := d.ClaimTask(id, "dev-a", "p"); err != nil {
		t.Errorf("routed agent after the refusal: %v", err)
	}
}

func TestClaimLinearInProgress_ConcurrentClaimsOneHolder(t *testing.T) {
	d := mirrorTestDB(t)
	id := linearMirror(t, d, "i-1", "in-progress", "In Progress")

	const claimers = 8
	errs := make([]error, claimers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range claimers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = d.ClaimTask(id, "dev-a", "p")
		}()
	}
	close(start)
	wg.Wait()

	won := 0
	for _, err := range errs {
		if err == nil {
			won++
			continue
		}
		wantTaskCode(t, err, CodeTaskStateConflict)
	}
	if won != 1 {
		t.Errorf("%d claims succeeded, want 1", won)
	}
	if got := mustGetTask(t, d, id); got.LeaseGeneration != 1 || strVal(got.LeaseHolder) != "dev-a" {
		t.Errorf("generation/holder = %d/%q, want 1/dev-a", got.LeaseGeneration, strVal(got.LeaseHolder))
	}
}

// Two claims that both read the ticket free: the second write must not land.
func TestClaimLinearInProgress_StaleReadLosesTheRace(t *testing.T) {
	d := mirrorTestDB(t)
	read := mustGetTask(t, d, linearMirror(t, d, "i-1", "in-progress", "In Progress"))

	if _, err := d.claimStartedMirror(read, "dev-a"); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	_, err := d.claimStartedMirror(read, "dev-b")
	wantTaskCode(t, err, CodeTaskStateConflict)
	if got := mustGetTask(t, d, read.ID); got.LeaseGeneration != 1 || strVal(got.LeaseHolder) != "dev-a" {
		t.Errorf("generation/holder = %d/%q, want 1/dev-a", got.LeaseGeneration, strVal(got.LeaseHolder))
	}
}

// A held or assigned mirror and a native task keep today's answer:
// TASK_STATE_CONFLICT, nothing written. One database per case, so the project's
// WIP limit never answers first.
func TestClaimInProgress_HeldOrNativeUnchanged(t *testing.T) {
	cases := []struct {
		name, setup string // setup is the row change made before the claim
		wantHolder  string
	}{
		{"held", "UPDATE tasks SET lease_holder = 'dev-a', assigned_to = 'dev-a' WHERE id = ?", "dev-a"},
		{"held by another agent", "UPDATE tasks SET lease_holder = 'dev-b', assigned_to = 'dev-b' WHERE id = ?", "dev-b"},
		{"held without an assignee", "UPDATE tasks SET lease_holder = 'dev-b' WHERE id = ?", "dev-b"},
		{"assigned without a lease", "UPDATE tasks SET assigned_to = 'dev-b' WHERE id = ?", ""},
		{"native", "UPDATE tasks SET source = 'native' WHERE id = ?", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := mirrorTestDB(t)
			id := linearMirror(t, d, "i-1", "in-progress", "In Progress")
			if _, err := d.writerExec(tc.setup, id); err != nil {
				t.Fatal(err)
			}
			_, err := d.ClaimTask(id, "dev-a", "p")
			wantTaskCode(t, err, CodeTaskStateConflict)
			if !strings.Contains(err.Error(), `already claimed (status "in-progress")`) {
				t.Errorf("refusal changed: %v", err)
			}
			got := mustGetTask(t, d, id)
			if got.Status != "in-progress" || strVal(got.LeaseHolder) != tc.wantHolder || got.LeaseGeneration != 0 {
				t.Errorf("after the refusal: status/holder/generation = %q/%q/%d, want in-progress/%q/0",
					got.Status, strVal(got.LeaseHolder), got.LeaseGeneration, tc.wantHolder)
			}
		})
	}
}

// A claim writes nothing to Linear, so the next read still says Todo: it must
// not take the claimed task back to pending, nor count as activity.
func TestUpsertLinearMirror_KeepsAnUnstartedClaim(t *testing.T) {
	d := mirrorTestDB(t)
	id := linearMirror(t, d, "i-1", "pending", "Todo")
	if _, err := d.ClaimTask(id, "dev-a", "p"); err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	const old = "2020-01-01T00:00:00.000000Z"
	if _, err := d.writerExec("UPDATE tasks SET last_activity_at = ? WHERE id = ?", old, id); err != nil {
		t.Fatal(err)
	}

	linearMirror(t, d, "i-1", "pending", "Todo")
	got := mustGetTask(t, d, id)
	if got.Status != "accepted" || strVal(got.LeaseHolder) != "dev-a" {
		t.Errorf("after the read: status/holder = %q/%q, want accepted/dev-a", got.Status, strVal(got.LeaseHolder))
	}
	if strVal(got.LastActivityAt) != old {
		t.Errorf("last_activity_at = %q, want it unmoved", strVal(got.LastActivityAt))
	}

	// Any other move in Linear still wins over the claim, and an accepted row
	// that nobody holds follows Linear as before.
	linearMirror(t, d, "i-1", "cancelled", "Canceled")
	if got := mustGetTask(t, d, id); got.Status != "cancelled" {
		t.Errorf("cancelled in Linear: status = %q, want cancelled", got.Status)
	}
	unheld := linearMirror(t, d, "i-2", "accepted", "Todo")
	linearMirror(t, d, "i-2", "pending", "Todo")
	if got := mustGetTask(t, d, unheld); got.Status != "pending" {
		t.Errorf("accepted without a holder: status = %q, want pending", got.Status)
	}
}
