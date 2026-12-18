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

# eed09e2b — update_agent / PATCH /api/agents/{name}; GET /api/agents budget fields

ROOT_CAUSE: the only agent write over the API was register_agent, which is a respawn: RegisterAgent (internal/db/agents.go) always rewrites role, description, interest_tags and max_context_bytes from the call (blank / defaults when omitted). An orchestrator could not change one field (reports_to) without wiping the others. GET /api/agents built apiAgent without interest_tags / max_context_bytes. So dandori read relay.db directly (DANDORI_RELAY_DB, same-host only).

DECISION: option A + B from the ticket.
- db.UpdateAgent(project, name, AgentPatch): ONE guarded UPDATE on the single writer, SET only the columns present, `WHERE name=? AND project=? AND status != 'deleted'`; RowsAffected 0 -> not found. agentColumns/scanAgent untouched, no schema change, no migration.
- Shared parser parseAgentPatch (MCP + REST): absent = kept; ""/null clears (reports_to/profile_slug -> NULL, role/description -> "", interest_tags -> [], max_context_bytes 0 -> 16384); unknown field -> 400 / INVALID_ARGUMENT; `{}` -> 400; reports_to name@project validated by the same code as register_agent (validateQualifiedReportsTo refactored onto qualifyReportsTo); self reports_to refused.
- MCP update_agent in the agents category + mutatingTools -> guardIdentity: same authorization rule as register_profile (works with as=founder, test through call_tool).
- REST PATCH /api/agents/{name}?project=X, body = fields + optional "as" (default "user"), identity through apiIdentityRefused like the other REST writes.
- Identity cache invalidated after the write (inbox budget reads max_context_bytes/interest_tags from the cached row); MCPEvent register/update emitted for the board.
- apiAgent gains interest_tags (stored JSON text, same as models.Agent) + max_context_bytes on GET /api/agents and /api/agents/all.
- Docs: README (tool table + REST endpoint table), skill/tools-reference.md.

REJECTED: making register_agent keep omitted role/description/tags (changes respawn semantics every agent relies on); returning interest_tags as a native array on REST only (would differ from models.Agent / MCP list shape).

AC1 TestAPIPatchAgentChangesOnlyReportsTo · AC2 TestUpdateAgentMCPAsFounder · AC3 TestAgentPatchAbsentKeptEmptyCleared (+ TestAgentPatchRejectsBadInput) · AC4 TestAPIGetAgentsExposesBudgetFields · AC5 HTTP/MCP only, no relay.db · AC6 `make test` exit 0.
TestToolSchemaBudget: update_agent schema trimmed to keep the 2048-byte headroom (margin 2100).

RED_EVIDENCE:
  cmd: go test -tags fts5 ./internal/relay/ -run 'TestAPIPatchAgentChangesOnlyReportsTo|TestAPIGetAgentsExposesBudgetFields' (tests copied onto an origin/main 1035152 worktree)
  test_sha: b6562d7
  output: |
    --- FAIL: TestAPIPatchAgentChangesOnlyReportsTo (0.05s)
        agent_update_red_test.go:76: patch: want 200, got 404 ({"error":"not found"}
    --- FAIL: TestAPIGetAgentsExposesBudgetFields (0.06s)
        agent_update_red_test.go:115: /agents?project=p1: interest_tags=<nil> max_context_bytes=<nil>
        agent_update_red_test.go:115: /agents/all: interest_tags=<nil> max_context_bytes=<nil>
    FAIL	agent-relay/internal/relay	0.577s

UNCERTAIN: test and code are in one commit (b6562d7); RED shown by running the AC1/AC4 tests on main, the MCP tests do not compile there (HandleUpdateAgent absent).

## review-wraith verdict: SHIP-WITH-NITS
Scope: internal/db/agents.go (UpdateAgent), internal/relay/handlers_agent_update.go (new), api.go (PATCH route + apiAgent fields), handlers_agents.go (qualifyReportsTo refactor), toolset.go (registry + mutatingTools + category summary), tests, README, skill/tools-reference.md.
Gate: build -tags fts5 OK / vet -tags fts5 OK / gofmt OK / test -tags fts5 OK (make test exit 0)

BLOCKERS (must fix before merge):
- none

NITS (non-blocking):
- internal/db/agents.go UpdateAgent: the row is re-read after the UPDATE; a delete landing between the two returns 404 for a write that did apply (harmless, the row is tombstoned anyway).
- reports_to to a plain name is not checked for existence, same as register_agent today.

## 3. Files changed

```
README.md                               |   4 +-
 internal/db/agents.go                   |  93 ++++++++++++
 internal/relay/agent_update_test.go     | 232 +++++++++++++++++++++++++++++
 internal/relay/api.go                   | 148 +++++++++++++------
 internal/relay/handlers_agent_update.go | 250 ++++++++++++++++++++++++++++++++
 internal/relay/handlers_agents.go       |  18 ++-
 internal/relay/toolset.go               |   5 +-
 skill/tools-reference.md                |   2 +
 8 files changed, 702 insertions(+), 50 deletions(-)
```

## 4. QA Log

_(no review round yet)_

## 5. Timeline


---
_Auto-assembled by the niwa scribe from the Q&A gate. Task `eed09e2b-2bd9-433c-9263-d41163c0a00c`._
