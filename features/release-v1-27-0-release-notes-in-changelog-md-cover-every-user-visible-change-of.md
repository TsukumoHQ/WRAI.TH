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

Round 2 (gate r1 fixes): F1 the GET /api/agents bullet no longer claims list_agents returns interest_tags (it does not; handlers_agents.go keeps them REST-only) and says to read them over REST. F2 'Full diff: .../compare/v1.26.0...v1.27.0' line added. F3 '### Documentation' section (docs/deployment.md, README + skill/tools-reference.md) and '### Upgrade notes' (no schema change, serve refuses unknown args, update_agent vs register_agent) added, same shape as v1.26.0.

## review-wraith verdict: SHIP
Scope: CHANGELOG.md only (v1.27.0 section). No code, schema, workflow or install change.
Gate: build -tags fts5 OK / vet n/a (no Go change) / gofmt n/a / test n/a (docs-only)

BLOCKERS (must fix before merge):
- none

NITS (non-blocking):
- Tagging v1.27.0 happens after merge on the merge commit (delegated by cto for this release); release.yml builds on the tag push.

## 3. Files changed

```
CHANGELOG.md                                       | 43 +++++++++++++++++
 ...ngelog-md-cover-every-user-visible-change-of.md | 56 ++++++++++++++++++++++
 2 files changed, 99 insertions(+)
```

## 4. QA Log

### Round 1 — ❌ REJECTED by review-19d715b3-7ec4-4964-b1d7-9949ccdcab60
- 🔴 AC1: Header, empty [Unreleased] and the 2/2 commit-to-bullet mapping are verified, but the bullet that maps 5a5c933 misdescribes a user-visible behaviour: list_agents does not return interest_tags (or max_context_bytes) at all, so a relay user reading the notes is told to expect a field the tool never sends - the notes are not trustworthy on that point. — evidence: CHANGELOG.md:6 '## [Unreleased]' is empty (script: next non-blank line is CHANGELOG.md:8 '## [1.27.0] - 2026-12-19', today's date) and 'git log --oneline v1.26.0..origin/main' = 2 commits (d18287c, 5a5c933), both shas present in the section (CHANGELOG.md:20,25,26,29,30,31,34) - structure and per-commit mapping hold. BUT one mapped bullet (CHANGELOG.md:25) states a behaviour the code contradicts: executed overlay probe TestZZProbeListAgentsFields shows MCP list_agents returns only name|role|status|executive|last_seen|activity|description, no interest_tags and no max_context_bytes (internal/relay/handlers_agents.go:318-330), while the bullet claims interest_tags is returned 'as list_agents returns it'. Same treatment as the sibling task's r1 red (a false claim in the notes = AC1 partial). — test: NONE in this diff - AC1 is a pure-docs criterion (release notes), the stated exception; the described behaviours are pinned by PRE-EXISTING tests, all executed PASS here: TestAPIPatchAgentChangesOnlyReportsTo internal/relay/agent_update_test.go:71, TestUpdateAgentMCPAsFounder :100, TestAgentPatchAbsentKeptEmptyCleared :130, TestAgentPatchRejectsBadInput :180, TestAPIGetAgentsExposesBudgetFields :215, TestAPIPatchAgentBodyProjectRefusedNotDropped :238, TestUpdateAgentTokenUsageAttributedToResolvedAgent :284, TestListenAddr internal/config/listen_test.go:10, TestListenAddrRejectsBadPort :47, TestServePort :69, TestServePortFlag/TestServeRelayPortEnv/TestServeFlagWinsOverEnv/TestParseServeArgs/TestServeUsageDocumentsPort serve_port_test.go:118-179 - plus my own overlay probe TestZZProbeListAgentsFields (PASS) which DISPROVES the list_agents claim on CHANGELOG.md:25.
- 🟢 AC2: Both halves of AC2 hold as written: the schema sentence is honest (no DDL in the range, verified) and the commit count matches the range. — evidence: CHANGELOG.md:17 'This release holds 2 changes since v1.26.0, release-notes commits excluded. There is no schema change: an existing database works as is.' - executed: 'git rev-list --count v1.26.0..origin/main' = 2 (d18287c, 5a5c933), so the count 2 is honest and stays true once v1.27.0 is tagged (the two release-notes commits 30a2e4f/766d212 are excluded by the sentence); 'git diff --name-only v1.26.0..origin/main' touches only internal/db/agents.go (+93 lines, query code) among the db files, and 'git show <sha> -- internal/db internal/models | grep -E CREATE TABLE|ALTER TABLE|CREATE INDEX|DROP TABLE|migrate:' over both commits returns NONE; no schema or migration file is in the range, so 'no schema change' is honest. — test: NONE in this diff - AC2 is a pure-docs criterion, the stated exception; the schema and count facts were verified by execution instead (git rev-list --count, git diff --name-only, git show | grep on DDL keywords), and the relay still opens an existing database unchanged (the executed relay tests above each migrate an existing db: 'migrate: short parent_task_id backfill - 0 repaired, 0 left as-is').
- 🟢 AC3: Outcome-first voice, no internal ticket ids and no agent names all hold; the missing Full diff link and Documentation sub-section are shape gaps, not voice breaches (same reading as the v1.26.0 task r1), and are filed as a warning and a notice. — evidence: CHANGELOG.md:10-15 leads with outcome-first lines in the v1.26.0 shape ('Change one field of an agent without wiping the others:', 'Two relays can run on one host without Docker:' - v1.26.0 uses the same outcome-first lead lines at CHANGELOG.md:10-36); executed grep over the v1.27.0 section (lines 8-39) for 'task:<hex>', bare 8-hex tokens and lane/agent names (wraith|trovex|tsukumo|niwa|yoru|dokan|synergix) returns NONE - only 7-char commit shas in parentheses (5a5c933, d18287c), exactly as the v1.26.0 section does. — test: NONE - AC3 is inherently untestable by behaviour (pure-docs voice), the stated exception; verified by grep over CHANGELOG.md:8-39 and by a shape comparison against the v1.26.0 section (CHANGELOG.md:41-...).

## 5. Timeline

- round 1 → **reject** (review-19d715b3-7ec4-4964-b1d7-9949ccdcab60)

---
_Auto-assembled by the niwa scribe from the Q&A gate. Task `19d715b3-7ec4-4964-b1d7-9949ccdcab60`._
