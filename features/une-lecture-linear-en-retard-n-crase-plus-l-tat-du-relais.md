# Une lecture Linear en retard n'écrase plus l'état du relais

## Team : dev-agents (tsukumo)
## Branch : fix/linear-late-read-d3e03000 (from main)
## Relay task : d3e03000-d3e5-445a-b05f-2ee504f90757
## Status : 🔵 SUBMITTED

## 1. Product Brief

### Acceptance Criteria
- [ ] 1. Une tâche `in-progress` détenue, lue encore « Todo », garde son statut, son détenteur et son bail
- [ ] 2. Une tâche `in-review`, lue encore « In Progress », garde son statut et n'envoie aucun second réveil
- [ ] 3. Un ticket remis volontairement en « Todo » ou en « In Progress » dans Linear est bien pris en compte, y compris après un redémarrage du relais
- [ ] 4. `start_task` par le détenteur d'une tâche Linear déjà `in-progress` répond sans erreur et ne change rien
- [ ] 5. Retirer le contrôle de génération, ou le contrôle SQL du détenteur, fait échouer au moins un test, ou le contrôle en double est supprimé
- [ ] 6. Les tâches natives gardent exactement le comportement actuel
- [ ] 7. Un test échoue avant la correction et passe après, pour chaque point

## 2. Root cause & decisions

ROOT_CAUSE: every read of Linear wrote Linear's status over the relay's, without asking whether the issue had moved or whether the read was older than the relay's own change. A poll that began before a claim, a start or a submission, or a write to Linear that failed, took the task back to its old status and could wake the agent a second time.

What changed
- `internal/db/linear.go` `SyncLinearMirror`: `linear_state` is now the last Linear state taken into account. The status follows Linear only when the state differs from it (the issue moved) and the read began after the last relay change and after our last write to Linear. A read held back leaves `linear_state` alone, so the next one decides. Closed in Linear, and a refusal lifted, always count. Read and write are in one writer transaction.
- `internal/connector/linear/writer.go` `PushStatus`: the write is marked before it leaves (`linear_unpushed`) and confirmed after (`linear_pushed_at`, `linear_state`). `reconcile.go` writes the status again while the mark stands and Linear still shows the old state. All of it is in the database, so it holds across a relay restart. A move made by hand clears the mark.
- `reconcile.go`, `webhook.go`: a wake needs a move seen in Linear, never a repeated or late read.
- `internal/relay/handlers_tasks.go` `HandleStartTask`: the holder of a Linear task already in progress gets the task back. Nothing is written or sent.
- `internal/db/task_lease.go` `claimStartedMirror`: the `lease_generation` check doubled the holder check, and refused a task claimed then freed. Removed. The holder, assignee and status conditions stay, each with its own test case.

Found on the way, same cause, fixed here
- Workflow states that could not be listed were treated as "no matching Linear state", and a false comment was posted in Linear. Now an error, tried again by the next poll.
- The second reconcile pass wrote a whole raw row to set one parent link, which moved parked tasks. It now writes the link only, and no longer creates a row for an issue the first pass left out.

Limits
- A move by hand back to the state the relay last took into account is not visible as a move. Example: a team with no review state in Linear.
- A webhook delayed past a relay change is left to the next poll. Clock skew with Linear has the same effect, no other.
- Some progress notes stamp the task to the second, so a read begun in that same second waits for the next poll.
- UNCERTAIN: whether Linear can serve a read older than a write it has just confirmed. If it does, that one read is taken for a move by hand.

Data: two columns added to `tasks` at startup (`linear_pushed_at TEXT`, `linear_unpushed INTEGER NOT NULL DEFAULT 0`), nothing rewritten or removed.
- Tried on a temporary database: made by the code of 6c6ac70, copied, opened and used by this branch, opened and used again by 6c6ac70, then by this branch. Same rows, holder and lease generation each time, `integrity_check` ok. The copy restored opens with 6c6ac70, without the new columns.
- Rollback: install the previous binary, it ignores the two columns. Backup before install: `sqlite3 relay.db ".backup relay-before-agt9.db"`.
- Read-only count on the live database, 2026-12-28: no parked Linear task, and no open Linear task whose status and state disagree, so no row changes meaning at the upgrade.

RED_EVIDENCE:
  cmd: go test -tags fts5 -run TestLateLinearRead ./internal/...
  test_sha: 255a5c6ccd328a1490e6690e21ecaed7cd7267d2
  output: |
    --- FAIL: TestLateLinearRead_KeepsTheTask
    --- FAIL: TestLateLinearRead_MoveByHandDuringAPark
    --- FAIL: TestLateLinearRead_FailedWriteIsMadeAgain
    --- FAIL: TestLateLinearRead_KilledDuringTheWrite
    --- FAIL: TestLateLinearRead_LostAnswerIsNotAMoveByHand
    --- FAIL: TestLateLinearRead_KeepsABlockedTask
    --- FAIL: TestLateLinearRead_WebhookSentBeforeOurWrite
    --- FAIL: TestLateLinearRead_ClaimOnlyWhatIsStillFree
    --- FAIL: TestLateLinearRead_StartByTheHolderChangesNothing

AC evidence
1. Held in-progress task read "Todo" keeps status, holder and lease: `TestLateLinearRead_KeepsTheTask`, `_WebhookSentBeforeOurWrite`.
2. In-review task read "In Progress" keeps its status, no second wake: `TestLateLinearRead_KeepsTheTask`.
3. A move by hand to Todo or In Progress counts, after a restart too: `TestLateLinearRead_MoveByHandCounts` (8 cases, with and without restart), `_MoveByHandDuringAPark`, `_MoveByHandBeatsAFailedWrite`.
4. `start_task` by the holder answers without error and changes nothing: `TestLateLinearRead_StartByTheHolderChangesNothing`.
5. Doubled check removed, the others each fail a case when removed: `TestLateLinearRead_ClaimOnlyWhatIsStillFree`.
6. Native tasks unchanged: the native case of `TestLateLinearRead_StartByTheHolderChangesNothing`, and `TestClaimInProgress_HeldOrNativeUnchanged`.
7. Red before, green after, for each point: RED_EVIDENCE. `MoveByHandCounts` and `MoveByHandBeatsAFailedWrite` pass before too: they guard what already worked (point 3); the part of point 3 that failed is `MoveByHandDuringAPark`.
Asked by cto-tsukumo (c8742ea6), our own write failed, or the relay restarted: `TestLateLinearRead_FailedWriteIsMadeAgain`, `_KilledDuringTheWrite`, `_LostAnswerIsNotAMoveByHand`. `_UnknownStatesAreNoAnswer` and `_WritesInTheWrongOrder` were added with the fix; run on the code before it, both fail.
Added later: `_WriteLandsDuringTheRead` (a write confirmed while a read is under way; fails on the code before the fix), `_RulesOfOneRead` (late close, refusal lifted, claim kept from Backlog to Todo, no needless second write, primary mirror only) and `_FailedWriteWaitsForTheUnpark`. The last two were not run on the code before the fix.

Gate (on c06c978fb5be5934adace0cee611ddd5af9fee53, base origin/main 6c6ac70)
- `go test -tags fts5 -timeout 20m ./...`: exit 0, 8 packages ok, no failure (db 218 s, connector/linear 35 s, relay 254 s).
- `go build -tags fts5 ./...` ok, `go vet -tags fts5 ./...` ok, `gofmt -l internal *.go` empty.
- Mutations: 32 of 32 make a test fail (a rule removed or reversed, one at a time, in a throwaway copy). 11 were run on cb332f1 plus the first added test, 21 on c06c978. Four that survived the first run are covered by `TestLateLinearRead_RulesOfOneRead`.
- golangci-lint is not installed here: not run.
- Tests use a fake Linear server only, no call to the real Linear. Nothing installed, the relay was not restarted.

## review-agent-runtime verdict: SHIP
Scope: internal/db/{db,linear,task_lease}.go, internal/connector/linear/{reconcile,webhook,writer}.go, internal/relay/handlers_tasks.go, README.md, CHANGELOG.md, and tests in the same packages
Gate: see above

BLOCKERS (must fix before merge):
- none

NITS (non-blocking):
- the points under Limits

Confirmed intact:
- native tasks: claim, start, release and lease fencing unchanged
- no title, result, note or reason is sent to Linear by this change
- migration is additive, the previous binary opens the migrated database

## 3. Files changed

```
CHANGELOG.md                                |   4 +
 README.md                                   |   2 +-
 internal/connector/linear/late_read_test.go | 602 ++++++++++++++++++++++++++++
 internal/connector/linear/reconcile.go      |  25 +-
 internal/connector/linear/webhook.go        |  10 +-
 internal/connector/linear/writer.go         |  42 +-
 internal/db/db.go                           |   5 +
 internal/db/linear.go                       | 211 +++++++---
 internal/db/linear_late_read_test.go        | 133 ++++++
 internal/db/task_lease.go                   |   6 +-
 internal/relay/handlers_tasks.go            |   9 +-
 internal/relay/linear_claim_test.go         |  75 ++++
 12 files changed, 1058 insertions(+), 66 deletions(-)
```

## 4. QA Log

_(no review round yet)_

## 5. Timeline


---
_Auto-assembled by the niwa scribe from the Q&A gate. Task `d3e03000-d3e5-445a-b05f-2ee504f90757`._
