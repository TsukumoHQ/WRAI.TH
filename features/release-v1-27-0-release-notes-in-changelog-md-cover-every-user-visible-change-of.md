# [release] v1.27.0 release notes in CHANGELOG.md cover every user-visible change of v1.26.0..main, then tag v1.27.0

## Team : wraith-backend (tsukumo)
## Branch : wraith-backend/19d715b3-release-1.27 (from main)
## Relay task : 19d715b3-7ec4-4964-b1d7-9949ccdcab60
## Trace : trace=d002cf2cb38caac37363af46d95b148e
## Status : 🔵 SUBMITTED

## 1. Product Brief

### Acceptance Criteria
- [ ] 1. AC1: [Unreleased] becomes '## [1.27.0] — <merge date>' with an empty [Unreleased] above; each commit in v1.26.0..origin/main maps to a bullet.
- [ ] 2. AC2: schema line honest (no schema change in the range) + commit count.
- [ ] 3. AC3: same voice as v1.26.0: outcome-first, no ticket ids, no agent names.

## 2. Root cause & decisions

ROOT_CAUSE: v1.27.0 release prep. CHANGELOG [Unreleased] was empty while origin/main holds 2 user-visible changes since v1.26.0 (d18287c serve --port/RELAY_PORT, 5a5c933 update_agent + PATCH /api/agents/{name} + GET /api/agents budget fields).

DECISION: one docs-only commit: [1.27.0] — 2026-12-19 section, same voice as v1.26.0 (outcome-first lead lines, then Added/Changed/Fixed), empty [Unreleased] kept above. Every claim checked against the merged code (internal/config/listen.go precedence + exit 2, main.go parseServeArgs, internal/relay/api.go apiPatchAgent, handlers_agent_update.go). Known issues section carries the three gate-reported gaps of the serve-port change (status/update blind to a flag-only --port, settings panel shows 8090, systemd PORT shadows RELAY_BIND port) so users are not surprised.

Commit map v1.26.0..origin/main:
- d18287c serve --port / RELAY_PORT / RELAY_BIND port fix -> lead line + Added + Changed x3 + Fixed + Known issues
- 5a5c933 update_agent / PATCH /api/agents/{name} / GET /api/agents interest_tags + max_context_bytes -> lead lines + Added x2
Schema: none in range (stated). Count: 2 changes.

REJECTED: listing the known issues as fixed or omitting them (the gate verdict on the serve-port change recorded them as open).

RED_EVIDENCE: n/a — docs-only (CHANGELOG.md), no behavior change; go build -tags fts5 ./... OK.

## review-wraith verdict: SHIP
Scope: CHANGELOG.md only (v1.27.0 section). No code, schema, workflow or install change.
Gate: build -tags fts5 OK / vet n/a (no Go change) / gofmt n/a / test n/a (docs-only)

BLOCKERS (must fix before merge):
- none

NITS (non-blocking):
- Tagging v1.27.0 happens after merge on the merge commit (delegated by cto for this release); release.yml builds on the tag push.

## 3. Files changed

```
CHANGELOG.md | 33 +++++++++++++++++++++++++++++++++
 1 file changed, 33 insertions(+)
```

## 4. QA Log

_(no review round yet)_

## 5. Timeline


---
_Auto-assembled by the niwa scribe from the Q&A gate. Task `19d715b3-7ec4-4964-b1d7-9949ccdcab60`._
