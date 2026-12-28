package db

import (
	"testing"
	"time"
)

// claimStartedMirror writes only on a mirror still free when it writes. Each
// case is a change made after the claim read the task free.
func TestLateLinearRead_ClaimOnlyWhatIsStillFree(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		wantClaimed  bool
	}{
		{"a holder without an assignee", "UPDATE tasks SET lease_holder = 'dev-b' WHERE id = ?", false},
		{"an assignee without a lease", "UPDATE tasks SET assigned_to = 'dev-b' WHERE id = ?", false},
		{"no longer in progress", "UPDATE tasks SET status = 'pending' WHERE id = ?", false},
		{"claimed and free again", "UPDATE tasks SET lease_generation = lease_generation + 1 WHERE id = ?", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := mirrorTestDB(t)
			read := mustGetTask(t, d, linearMirror(t, d, "i-1", "in-progress", "In Progress"))
			if _, err := d.writerExec(tc.change, read.ID); err != nil {
				t.Fatal(err)
			}
			got, err := d.claimStartedMirror(read, "dev-a")
			if !tc.wantClaimed {
				wantTaskCode(t, err, CodeTaskStateConflict)
				if now := mustGetTask(t, d, read.ID); now.ClaimedBy != nil || now.LeaseGeneration != 0 {
					t.Errorf("refused claim wrote claimed_by %v, generation %d", now.ClaimedBy, now.LeaseGeneration)
				}
				return
			}
			if err != nil {
				t.Fatalf("claimStartedMirror: %v", err)
			}
			if strVal(got.LeaseHolder) != "dev-a" || got.LeaseGeneration != 2 {
				t.Errorf("holder/generation = %q/%d, want dev-a/2", strVal(got.LeaseHolder), got.LeaseGeneration)
			}
		})
	}
}

// What a read may still do when it repeats a state already taken into account,
// or began before the last change of the task.
func TestLateLinearRead_RulesOfOneRead(t *testing.T) {
	sync := func(t *testing.T, d *DB, status, state string, late bool) LinearSync {
		t.Helper()
		seed := linearMirrorSeed("i-1", status, state)
		if late {
			seed.ReadAt = time.Now().Add(-time.Minute)
		}
		got, err := d.SyncLinearMirror(seed)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	started := func(t *testing.T) *DB {
		t.Helper()
		d := mirrorTestDB(t)
		id := linearMirror(t, d, "i-1", "pending", "Todo")
		if _, err := d.ClaimTask(id, "dev-a", "p"); err != nil {
			t.Fatal(err)
		}
		if _, err := d.StartTask(id, "dev-a", "p"); err != nil {
			t.Fatal(err)
		}
		return d
	}

	t.Run("closed in Linear counts even when read late", func(t *testing.T) {
		for _, status := range []string{"done", "cancelled"} {
			// "Todo": a removed issue keeps its state.
			if got := sync(t, started(t), status, "Todo", true); got.Status != status {
				t.Errorf("status = %q, want %q", got.Status, status)
			}
		}
	})
	t.Run("a refusal is lifted without a move", func(t *testing.T) {
		d := mirrorTestDB(t)
		linearMirror(t, d, "i-1", "refused", "In Progress")
		if got := sync(t, d, "in-progress", "In Progress", false); got.Status != "in-progress" || !got.Moved {
			t.Errorf("status/moved = %q/%v, want in-progress/true", got.Status, got.Moved)
		}
	})
	t.Run("a claim survives a move between two unstarted states", func(t *testing.T) {
		d := mirrorTestDB(t)
		id := linearMirror(t, d, "i-1", "pending", "Backlog")
		if _, err := d.ClaimTask(id, "dev-a", "p"); err != nil {
			t.Fatal(err)
		}
		if got := sync(t, d, "pending", "Todo", false); got.Status != "accepted" {
			t.Errorf("status = %q, want accepted", got.Status)
		}
	})
	t.Run("a late read never asks for our write again", func(t *testing.T) {
		d := started(t)
		if err := d.LinearPushStarted("i-1"); err != nil {
			t.Fatal(err)
		}
		// Moved by hand meanwhile: writing now would undo that move.
		if got := sync(t, d, "in-review", "In Review", true); !got.Stale || got.Unpushed {
			t.Errorf("stale/unpushed = %v/%v, want true/false", got.Stale, got.Unpushed)
		}
		if got := sync(t, d, "in-review", "In Review", false); got.Status != "in-review" || got.Unpushed {
			t.Errorf("next read: status/unpushed = %q/%v, want in-review/false", got.Status, got.Unpushed)
		}
	})
	t.Run("our write concerns the primary mirror only", func(t *testing.T) {
		d := started(t)
		seed := linearMirrorSeed("i-1", "pending", "Todo")
		seed.Project, seed.Secondary = "p2", true
		if _, err := d.SyncLinearMirror(seed); err != nil {
			t.Fatal(err)
		}
		if err := d.LinearPushStarted("i-1"); err != nil {
			t.Fatal(err)
		}
		if got, err := d.SyncLinearMirror(seed); err != nil || got.Unpushed {
			t.Errorf("write on its way: unpushed = %v, %v, want false", got.Unpushed, err)
		}
		if err := d.LinearPushConfirmed("i-1", "in-progress", "In Progress"); err != nil {
			t.Fatal(err)
		}
		// The other project follows Linear by itself, as a move.
		state := "In Progress"
		seed.Status, seed.LinearState = "in-progress", &state
		if got, err := d.SyncLinearMirror(seed); err != nil || got.Status != "in-progress" || !got.Moved {
			t.Errorf("write landed: status/moved = %q/%v, %v, want in-progress/true", got.Status, got.Moved, err)
		}
	})
}
