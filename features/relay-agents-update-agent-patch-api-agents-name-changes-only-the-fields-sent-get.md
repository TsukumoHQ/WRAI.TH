# [relay/agents] update_agent / PATCH /api/agents/{name} changes only the fields sent; GET /api/agents exposes interest_tags + max_context_bytes

## Team : wraith-backend (tsukumo)
## Branch : wraith-backend/eed09e2b-update-agent (from main)
## Relay task : eed09e2b-2bd9-433c-9263-d41163c0a00c
## Trace : trace=62535895e8a2abfb4bf7541aabc82aab
## Status : 🔵 SUBMITTED

## 1. Product Brief

### Acceptance Criteria
- [ ] 1. Changing an agent's reports_to via PATCH /api/agents/{name} leaves role, description, interest_tags, max_context_bytes, profile_slug and team memberships unchanged (Go test)
- [ ] 2. Same via MCP update_agent called with as=founder (Go test)
- [ ] 3. Absent field = kept, explicit empty = cleared; unknown agent = 404 (test)
- [ ] 4. GET /api/agents includes interest_tags and max_context_bytes (test)
- [ ] 5. Doable over the relay HTTP or MCP API with no access to relay.db
- [ ] 6. go test ./... green with the fts5 build tags

## 2. Root cause & decisions

ROOT_CAUSE: register_agent is a respawn: it rewrites role, description, interest_tags and max_context_bytes from the call, so an orchestrator could not change one field without wiping the others, and GET /api/agents lacked interest_tags + max_context_bytes (dandori read relay.db directly). Gate r1: apiPatchAgent did a lossy type assertion on the body "project" routing param (non-string/null/blank silently dropped, write landed in the default namespace), and HandleUpdateAgent attributed token usage to the raw `as` instead of resolveAgent.

DECISION:
- Option A + B (round 1, unchanged): db.UpdateAgent one guarded UPDATE of only the present columns; MCP update_agent + REST PATCH /api/agents/{name}; GET /api/agents exposes interest_tags + max_context_bytes.
- r1 fix 1: a present body "project" must be a non-empty string, else 400; a body project that differs from ?project= is 400. Same rule as guardRoutingParamTypes on MCP. Pinned by TestAPIPatchAgentBodyProjectRefusedNotDropped.
- r1 fix 2: update_agent usage recorded under resolveAgent(ctx, req), as sleep_agent/send_message do. Pinned by TestUpdateAgentTokenUsageAttributedToResolvedAgent.

REJECTED: deleting the body-level project entirely (an MCP-style caller sending project in the body would then hit the default namespace via projectFromRequest — refusing bad values keeps it safe and usable).

RED_EVIDENCE:
  cmd: go test -tags fts5 ./internal/relay/ -run 'TestAPIPatchAgentBodyProjectRefusedNotDropped|TestUpdateAgentTokenUsageAttributedToResolvedAgent' (fix reverted, tests kept)
  test_sha: 8c7e48e
  output: |
    agent_update_test.go:256: /agents/bot-a {"project":5,"role":"patched"}: want 400, got 200
    agent_update_test.go:256: /agents/bot-a {"project":null,"role":"patched"}: want 400, got 200
    agent_update_test.go:256: /agents/bot-a {"project":"  ","role":"patched"}: want 400, got 200
    agent_update_test.go:311: usage buckets = map[:true Founder:true], want founder + lead only

Gate: make test exit 0, go vet -tags fts5 ./... clean, gofmt clean.

## review-wraith verdict: SHIP
Scope: internal/relay/api.go (apiPatchAgent body-project validation), internal/relay/handlers_agent_update.go (usage attribution via resolveAgent), internal/relay/agent_update_test.go (2 regression tests). Round-1 code (db.UpdateAgent, parseAgentPatch, routes, GET fields) unchanged.
Gate: build -tags fts5 OK / vet -tags fts5 OK / gofmt OK / test -tags fts5 OK (make test exit 0)

BLOCKERS (must fix before merge):
- none

NITS (non-blocking):
- internal/relay/api.go apiPatchAgent: a blank-but-present ?project=%20 with a body project counts as a mismatch (400) rather than "no query project"; conservative, no wrong-namespace write possible.
- No schema change, no new writer, no hot-path write: usage still goes through the token batcher (tokenCh -> flush); agentColumns/scanAgent untouched.

## 3. Files changed

```
README.md                                          |   4 +-
 ...agents-name-changes-only-the-fields-sent-get.md |  85 ++++++
 internal/db/agents.go                              |  93 ++++++
 internal/relay/agent_update_test.go                | 313 +++++++++++++++++++++
 internal/relay/api.go                              | 160 ++++++++---
 internal/relay/handlers_agent_update.go            | 252 +++++++++++++++++
 internal/relay/handlers_agents.go                  |  18 +-
 internal/relay/toolset.go                          |   5 +-
 skill/tools-reference.md                           |   2 +
 9 files changed, 882 insertions(+), 50 deletions(-)
```

## 4. QA Log

### Round 1 — ❌ REJECTED by review-eed09e2b-2bd9-433c-9263-d41163c0a00c
- 🟢 AC1: executed and green: role, description, interest_tags, max_context_bytes, profile_slug and team memberships are byte-identical after a reports_to PATCH; my own probe also confirmed the agent token, cwd and project isolation survive the patch — evidence: internal/db/agents.go:189 UpdateAgent (ONE guarded UPDATE, SET only the patched columns, WHERE name/project AND status != 'deleted'); internal/relay/handlers_agent_update.go:40 parseAgentPatch; internal/relay/api.go:256 route -> api.go:2547 apiPatchAgent; I ran the test: PASS — test: TestAPIPatchAgentChangesOnlyReportsTo internal/relay/agent_update_test.go:71 (real HTTP path doAPI -> ServeAPI; asserts the whole models.Agent DeepEqual with only ReportsTo swapped + team memberships unchanged)
- 🟢 AC2: executed and green: same only-reports_to semantics over MCP as=founder — evidence: internal/relay/handlers_agent_update.go:213 HandleUpdateAgent; internal/relay/toolset.go:236 registers the tool and toolset.go:349 adds it to mutatingTools so toolset.go:267 wraps it with guardIdentity; I ran the test: PASS (log line 'identity.unverified project=p1 as=founder' proves the guard ran) — test: TestUpdateAgentMCPAsFounder internal/relay/agent_update_test.go:100 (goes through HandleCallTool, i.e. the guarded inner dispatch, as=founder)
- 🟢 AC3: executed and green; my probes confirmed reports_to:'' really NULLs the column and 'lead@p1' (same project, qualified) is refused — evidence: internal/relay/handlers_agent_update.go:40-124 (a field absent from the request never reaches AgentPatch; ""/null become an explicit clear) + internal/db/agents.go:189 nullable() (reports_to/profile_slug -> NULL, interest_tags -> [], max_context_bytes 0 -> DefaultMaxContextBytes); a nil agent -> 404 REST (api.go:2590) / NOT_FOUND MCP (handlers_agent_update.go:224); I ran the test: PASS — test: TestAgentPatchAbsentKeptEmptyCleared internal/relay/agent_update_test.go:130 (absent kept, explicit empty cleared, ghost -> 404 REST + NOT_FOUND MCP, tombstoned agent -> 404) plus TestAgentPatchRejectsBadInput internal/relay/agent_update_test.go:180 (unknown field / bad types -> 400 and nothing written)
- 🟢 AC4: executed and green; the value is the stored JSON text (same shape as models.Agent / MCP list_agents), which the provenance doc records as a deliberate choice — evidence: internal/relay/api.go:667-668 (apiAgent gains interest_tags + max_context_bytes), filled at api.go:715-716 (GET /api/agents) and api.go:848-849 (GET /api/agents/all); I ran the test: PASS — test: TestAPIGetAgentsExposesBudgetFields internal/relay/agent_update_test.go:215 (checks /agents?project=p1 AND /agents/all)
- 🟢 AC5: executed and green: the whole flow is reachable over the relay's own HTTP/MCP surfaces, no relay.db access needed — evidence: internal/relay/api.go:256 (PATCH /api/agents/{name}) and internal/relay/toolset.go:236 (MCP update_agent) both reach the write only through internal/db.UpdateAgent; my probes drove both surfaces over HTTP/MCP with no sqlite handle and no relay.db path — test: TestAPIPatchAgentChangesOnlyReportsTo (HTTP) + TestUpdateAgentMCPAsFounder (MCP) internal/relay/agent_update_test.go:71,100
- 🟢 AC6: executed and green; I also checked that no pre-existing test was weakened or deleted (the diff adds one new test file and touches no other test) and that the new tests are not env-fragile beyond the repo norm (RELAY_IDENTITY_MODE=enforce already breaks 32 pre-existing tests, so the 4 new ones are the same status quo, not a regression) — evidence: daemon machine verify: make test -> exit 0 (CGO_ENABLED=1 go test -tags "fts5" ./... all packages ok); I re-ran the 5 new tests (PASS) and go vet -tags fts5 + gofmt -l on the 4 changed Go files (clean) — test: the full suite via make test

## 5. Timeline

- round 1 → **reject** (review-eed09e2b-2bd9-433c-9263-d41163c0a00c)

---
_Auto-assembled by the niwa scribe from the Q&A gate. Task `eed09e2b-2bd9-433c-9263-d41163c0a00c`._
