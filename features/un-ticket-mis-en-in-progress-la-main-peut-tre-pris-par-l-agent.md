# Un ticket mis en « In Progress » à la main peut être pris par l'agent

## Team : dev-agents (tsukumo)
## Branch : fix/linear-in-progress-claim-4e58aa0e (from main)
## Relay task : 4e58aa0e-4119-409e-b362-34d0387d849c
## Status : 🔵 SUBMITTED

## 1. Product Brief

### Acceptance Criteria
- [ ] 1. `claim_task` réussit sur une tâche de source `linear`, en `in-progress`, sans détenteur ni assigné, quand l'appelant est l'agent visé par la route (`profile_slug`) ; il reçoit le bail et la tâche reste `in-progress`
- [ ] 2. Après cette prise, la mise en relecture et la fin de tâche réussissent pour cet agent, et Linear passe en « In Review » puis « Done »
- [ ] 3. Un autre agent que celui de la route est refusé, et deux prises simultanées donnent un seul détenteur
- [ ] 4. Une tâche déjà détenue, ou une tâche native, garde exactement le comportement actuel
- [ ] 5. La lecture suivante de Linear n'efface pas le bail et n'envoie pas un second réveil
- [ ] 6. Une tâche prise mais pas démarrée, dont le ticket est encore en « Todo », n'est pas remise en `pending` par la lecture suivante
- [ ] 7. Un test échoue avant la correction et passe après, pour chacun des points ci-dessus

## 2. Root cause & decisions

ROOT_CAUSE: a ticket dragged to In Progress in Linear reaches the relay `in-progress` with no lease holder. `claim_task` only knows pending to accepted, so it answered `TASK_STATE_CONFLICT` "already claimed", and the lease fence then refused `review_task` and `complete_task` because nobody held the task. The routed agent was woken for a ticket that nobody could finish. Second cause, same family: a claim writes nothing to Linear, and the mirror update wrote Linear's status without condition, so the next read of a Todo ticket put a claimed task back to pending (seen on this very task on 2026-12-27, 22:53Z).

What changed
- `internal/db/tasks.go` `claimTask`: a Linear mirror that is `in-progress`, with no lease holder and no relay `assigned_to`, claimed by the agent it is routed to (`profile_slug`), takes the new path. Everything else follows the ordinary claim, unchanged.
- `internal/db/task_lease.go` `claimStartedMirror`: one compare-and-swap UPDATE grants the lease and keeps the task `in-progress`. The write lands only if nobody took the task since it was read.
- `internal/db/linear.go` `UpsertLinearMirror`: an `accepted` task with a holder stays `accepted` while Linear still says unstarted. The test is inside the UPDATE, so a claim that lands during the read is kept too. The poll (both passes) and the webhook all go through this function. Any other move in Linear still wins.

Choices
- "No assignee" means no relay `assigned_to`. The Linear `assignee` is a person and does not block the claim: Linear can assign someone when a ticket starts. Told to cto-tsukumo (be52bb1f).
- The WIP limit still applies to this claim, as to any other.

Limits, not changed here
- `start_task` after this claim answers "invalid transition: in-progress → in-progress", as today. It is not needed: the task is already started.
- If Linear is read as "In Progress" just after `review_task`, before the push to In Review has landed, the mirror goes back to `in-progress` and the agent is woken again: `in-review` is not in `isTerminalOrActive`. Existing behaviour, reported to cto-tsukumo.

RED_EVIDENCE:
  cmd: go test -tags fts5 ./internal/db ./internal/connector/linear ./internal/relay -run "ClaimLinearInProgress|KeepsAnUnstartedClaim|ReconcileAfterClaim|ReconcileKeepsClaim"
  test_sha: 52df936477f944e396ba4d9a2d9542a8b3084e11
  output: |
    --- FAIL: TestClaimLinearInProgress_RoutedAgentTakesTheLease
    --- FAIL: TestClaimLinearInProgress_ThenReviewAndDone
    --- FAIL: TestClaimLinearInProgress_OtherAgentRefused
    --- FAIL: TestClaimLinearInProgress_ConcurrentClaimsOneHolder
    --- FAIL: TestUpsertLinearMirror_KeepsAnUnstartedClaim
    --- FAIL: TestReconcileAfterClaimOfInProgressIssue
    --- FAIL: TestReconcileKeepsClaimOfTodoIssue
    --- FAIL: TestClaimLinearInProgressTicketToDone

AC evidence
1. The routed agent claims, gets the lease, the task stays in-progress: `TestClaimLinearInProgress_RoutedAgentTakesTheLease`.
2. Review and completion follow, and Linear is sent in-review then done: `TestClaimLinearInProgress_ThenReviewAndDone`, `TestClaimLinearInProgressTicketToDone` (through the MCP handlers, with a fake connector).
3. Another agent is refused: `TestClaimLinearInProgress_OtherAgentRefused`. Two claims give one holder: `TestClaimLinearInProgress_ConcurrentClaimsOneHolder`, `TestClaimLinearInProgress_StaleReadLosesTheRace` (deterministic; it calls the new function, so it is in the fix commit).
4. Held and native tasks unchanged, same refusal text: `TestClaimInProgress_HeldOrNativeUnchanged`. It passes before the fix too, since nothing changes there; it fails when the guards are removed (see Gate).
5. The next read keeps the lease and sends no second wake: `TestReconcileAfterClaimOfInProgressIssue`.
6. A claim not started yet is not put back to pending: `TestUpsertLinearMirror_KeepsAnUnstartedClaim`, `TestReconcileKeepsClaimOfTodoIssue`.
7. Red before, green after: RED_EVIDENCE for points 1, 2, 3, 5 and 6. Point 4 is unchanged behaviour, so it is proven by the mutations.

Gate: on `d6afc6b`, on main `77e0743`:
- `go build -tags fts5 ./...`: exit 0. `go vet -tags fts5 ./...`: exit 0. `gofmt -l internal`: empty.
- `go test -tags fts5 ./...`: exit 0, all 8 packages ok.
- Nine mutations, one for each guard (native, holder, assignee, routed agent, compare-and-swap, kept status, kept only for unstarted, kept only with a holder, activity stamp): each one makes a test fail. Sources restored after.
- golangci-lint is not installed on this machine: not run.
- No call to the real Linear in the tests, no schema change, nothing installed or restarted.

## review-agent-runtime verdict: SHIP
Scope: internal/db/{tasks,task_lease,linear}.go, CHANGELOG.md, and tests in internal/db, internal/connector/linear, internal/relay
Gate: see above

BLOCKERS (must fix before merge):
- none

NITS (non-blocking):
- the second point under Limits

Confirmed intact:
- native claim, reclaim, release and lease fencing: code not touched
- no title, result or note is sent to Linear by this change

## 3. Files changed

```
CHANGELOG.md                                   |   4 +
 internal/connector/linear/claim_reread_test.go |  85 ++++++++++
 internal/db/linear.go                          |  12 +-
 internal/db/linear_claim_test.go               | 221 +++++++++++++++++++++++++
 internal/db/task_lease.go                      |  42 +++++
 internal/db/tasks.go                           |   7 +
 internal/relay/linear_claim_test.go            |  56 +++++++
 7 files changed, 424 insertions(+), 3 deletions(-)
```

## 4. QA Log

_(no review round yet)_

## 5. Timeline


---
_Auto-assembled by the niwa scribe from the Q&A gate. Task `4e58aa0e-4119-409e-b362-34d0387d849c`._
