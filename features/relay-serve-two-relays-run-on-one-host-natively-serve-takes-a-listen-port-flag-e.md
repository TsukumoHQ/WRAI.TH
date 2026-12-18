# [relay/serve] two relays run on one host natively: `serve` takes a listen port (flag + env), default 8090 unchanged

## Team : wraith-backend (tsukumo)
## Branch : wraith-backend/6bf68a70-serve-port (from main)
## Relay task : 6bf68a70-6c14-4504-bb64-837c8cc19d20
## Trace : trace=2143e3a12fea14aaf1e21fc6b7ca5410
## Status : 🟢 MERGED

## 1. Product Brief

### Acceptance Criteria
- [ ] 1. `agent-relay serve --port 8091` and RELAY_PORT=8091 both bind 8091; a test starts serve on a free port and gets 200 on /healthz.
- [ ] 2. With neither set, serve binds 8090 exactly as before (test).
- [ ] 3. RELAY_BIND host + port compose into one address (no '[host:port]:8090' malformed bind) (test).
- [ ] 4. Flag wins over env when both are set (test).
- [ ] 5. --help documents the flag and env.

## 2. Root cause & decisions

# 6bf68a70 — serve takes a listen port (--port + RELAY_PORT), default 8090

ROOT_CAUSE: startServer (main.go) built its address from RELAY_BIND (host only) and the PORT env, hard default 8090; the `serve` subcommand ignored its arguments, so `serve --port 8091` silently bound 8090. RELAY_BIND carrying a port ("0.0.0.0:9000") went through net.JoinHostPort as a host -> "[0.0.0.0:9000]:8090", an unbindable address. cli status/update duplicated the PORT-only lookup.

DECISION:
- internal/config/listen.go ListenAddr(flagPort, getenv): host = RELAY_BIND (its host part if it carries a port, brackets stripped), default 127.0.0.1; port, first set wins: --port > RELAY_PORT > PORT (kept, older name) > port inside RELAY_BIND > 8090; each validated 1-65535 (bad value -> exit 2 with the source named). ServePort(getenv) for cli status/update.
- main.go: parseServeArgs (--port N, --port=N, -h/--help); serve --help text documents flag, env and precedence; unknown serve arg -> exit 2 (a typo must not start a relay on the default port).
- docs/deployment.md: RELAY_PORT/--port, two relays need two ports AND two RELAY_DB (the serve lock refuses a shared DB).
- The /api Host guard already takes its port from the listener address (relay.Serve -> buildHandler(ln.Addr())), so no change there.

REJECTED: a --host flag (not asked; RELAY_BIND covers it); dropping PORT (breaks existing deploys).

AC1 TestServePortFlag + TestServeRelayPortEnv: the test binary re-execs itself as `agent-relay serve` (TestMain + AGENT_RELAY_TEST_RUN_MAIN) with tmp HOME + RELAY_DB on a free port and gets 200 on /healthz.
AC2 TestListenAddr "default: neither set binds 127.0.0.1:8090" (not bound for real: the prod relay holds 8090 on this host).
AC3 TestListenAddr RELAY_BIND cases (host:port + flag/RELAY_PORT -> one address, IPv6 bare/bracketed/with port).
AC4 TestServeFlagWinsOverEnv (e2e: flag port answers, RELAY_PORT port not listening) + resolver table.
AC5 TestServeUsageDocumentsPort; `agent-relay --help` serve line updated.
Gate: make test exit 0, go vet -tags fts5 ./... OK, gofmt clean.

RED_EVIDENCE:
  cmd: go test -tags fts5 . -run 'TestServePortFlag|TestServeRelayPortEnv|TestServeFlagWinsOverEnv' (e2e tests copied onto an origin/main 1035152 worktree)
  test_sha: ab59c22
  output: |
    --- FAIL: TestServePortFlag (60.13s)
        no 200 from http://127.0.0.1:50901/healthz: ... connect: connection refused
        serve output: level=ERROR msg="cannot bind: address already in use ..." addr=127.0.0.1:8090 port=8090
    --- FAIL: TestServeRelayPortEnv (60.02s)
        no 200 from http://127.0.0.1:52828/healthz: ... connect: connection refused
        serve output: level=ERROR msg="cannot bind: address already in use ..." addr=127.0.0.1:8090 port=8090
    --- FAIL: TestServeFlagWinsOverEnv (60.12s)
        no 200 from http://127.0.0.1:54542/healthz: ... connect: connection refused
    FAIL	agent-relay	180.717s

UNCERTAIN: `update` waits for the port from env only; a relay launched with an explicit `serve --port` in its service file is not seen there (documented in servePort's comment; RELAY_PORT in the service env avoids it).

## review-wraith verdict: SHIP-WITH-NITS
Scope: main.go (serve args + address resolution), internal/config/listen.go (new), internal/cli/{cli,status,update}.go (help + shared resolver), serve_port_test.go, internal/config/listen_test.go, docs/deployment.md.
Gate: build -tags fts5 OK / vet -tags fts5 OK / gofmt OK / test -tags fts5 OK (make test exit 0)

BLOCKERS (must fix before merge):
- none

NITS (non-blocking):
- internal/relay/settings_spec.go:81: the settings panel "port" row still reads PORT only, so a relay on --port/RELAY_PORT shows 8090 there (display only; follow-up).
- main.go parseServeArgs: `serve <unknown>` now exits 2 where it used to be ignored; service files pass only `serve`.
- Serve lock, single writer, atomic-rename updater untouched; e2e tests run on tmp HOME + RELAY_DB, never the prod DB.

## 3. Files changed

```
docs/deployment.md                                 |  14 +-
 ...st-natively-serve-takes-a-listen-port-flag-e.md |  89 ++++++++++
 internal/cli/cli.go                                |   3 +-
 internal/cli/status.go                             |   6 +-
 internal/cli/update.go                             |  12 +-
 internal/config/listen.go                          |  64 +++++++
 internal/config/listen_test.go                     |  79 +++++++++
 main.go                                            |  82 +++++++--
 serve_port_test.go                                 | 185 +++++++++++++++++++++
 9 files changed, 508 insertions(+), 26 deletions(-)
```

## 4. QA Log

### Round 1 — ✅ APPROVED by review-6bf68a70-6c14-4504-bb64-837c8cc19d20
- 🟢 AC1: Both the flag and RELAY_PORT bind the requested port and the /healthz 200 is observed. Mutation-tested: reverting main.go to ignore flagPort (mutation A) made TestServePortFlag fail (serve exited before .../healthz answered), and dropping RELAY_PORT from listen.go (mutation D) made TestServeRelayPortEnv fail -- so these tests genuinely pin the new behaviour. — evidence: main.go:50-59 routes `serve` to parseServeArgs -> startServer(opts.port); internal/config/listen.go:36-38 puts --port then RELAY_PORT first in the precedence list; main.go:216-217 feeds the resolved address to net.Listen. Executed: go test -tags fts5 -run 'TestServePortFlag|TestServeRelayPortEnv' . -> PASS (0.22s / 0.21s), each spawning a real child relay that answered 200 on /healthz on a free port. — test: TestServePortFlag serve_port_test.go:118 (--port) and TestServeRelayPortEnv serve_port_test.go:125 (RELAY_PORT) -- both end-to-end child-process relays, 200 on /healthz
- 🟢 AC2: The default is pinned at the resolution level by the exact function serve calls, and the serve->ListenAddr->net.Listen wiring is proven end-to-end by TestServePortFlag. Caveat stated honestly: :8090 is not bound for real on this host (the production relay already holds it, so a test binding it would fail for an unrelated reason), and the default path differs from the end-to-end-tested path only by a constant. — evidence: internal/config/listen.go:13-15 (DefaultPort = 8090) and :48 (default return); main.go:216-217 binds exactly the address ListenAddr returns (no post-processing). Executed: go test -run 'TestListenAddr|TestServePort' ./internal/config/ -> PASS, default case yields addr 127.0.0.1:8090. — test: TestListenAddr case "default: neither set binds 127.0.0.1:8090" internal/config/listen_test.go:19 and TestServePort internal/config/listen_test.go:69
- 🟢 AC3: Mutation-tested: discarding the SplitHostPort result (mutation B, the pre-fix code) reproduced the malformed [0.0.0.0:9002]:8090 and made TestListenAddr and TestServeFlagWinsOverEnv fail -> the malformed-bind fix is genuinely pinned. — evidence: internal/config/listen.go:29-33 splits RELAY_BIND with net.SplitHostPort and strips brackets, so host and port compose into one address. Executed by hand: RELAY_BIND=127.0.0.1:45671 -> log "listening on 127.0.0.1:45671", /healthz 200, and the /api/* Host guard followed the listen port (Host: 127.0.0.1:45671 -> 200, Host: 127.0.0.1:8090 -> 421). — test: TestListenAddr cases "RELAY_BIND with port, nothing else" internal/config/listen_test.go:29 and "RELAY_BIND with port + flag: one address" :30, plus TestServeFlagWinsOverEnv serve_port_test.go:134 (RELAY_BIND=127.0.0.1:<port> together with --port)
- 🟢 AC4: Mutation-tested: listing RELAY_PORT before --port (mutation C) made TestServeFlagWinsOverEnv and the TestListenAddr precedence cases fail -> flag-over-env precedence is pinned, not merely asserted in prose. — evidence: internal/config/listen.go:36-44 lists --port ahead of RELAY_PORT, PORT and the RELAY_BIND port. Executed: go test -run 'TestListenAddr|TestServeFlagWinsOverEnv' -> PASS; the end-to-end test asserts the env port is NOT listening while the flag port serves /healthz. — test: TestServeFlagWinsOverEnv serve_port_test.go:134 (end-to-end: flag port answers, env port closed) and TestListenAddr cases "flag wins over RELAY_PORT" internal/config/listen_test.go:24 / "flag wins over PORT" :25
- 🟢 AC5: Pure documentation criterion, but not untested: the exact help string is asserted by a test and the rendered output was executed and inspected. — evidence: main.go:84-103 (serveUsage) documents --port, RELAY_PORT, PORT, RELAY_BIND and default 8090 plus the precedence line; internal/cli/cli.go:111 updates the top-level usage. Executed: ./agent-relay serve --help -> exit 0, prints the flag and all three env vars; TestServeUsageDocumentsPort -> PASS. — test: TestServeUsageDocumentsPort serve_port_test.go:172 (asserts --port <port>, RELAY_PORT, PORT, RELAY_BIND, default 8090 in serveUsage)

## 5. Timeline

- round 1 → **approve** (review-6bf68a70-6c14-4504-bb64-837c8cc19d20)
- **MERGED** 6bf68a70-6c14-4504-bb64-837c8cc19d20 · wraith-backend/6bf68a70-serve-port → main (`d18287c05c80`)

**Approve-with-findings (follow-up):** go build+vet clean and targeted suites green; 4 mutations (flag ignored, RELAY_BIND port unsplit, env-over-flag, RELAY_PORT dropped) each break the pinning tests, so AC1-5 are verified green; 2 warnings (relay settings panel still reports port 8090, status/update blind to serve --port) + 2 notices, none violating an AC or a codebase invariant

- **warning** `internal/relay/settings_spec.go:81` — executed: relay started with `serve --port 45673` -> GET /api/settings still reports the server group entry `port` as value 8090 (source default, env_name PORT); the diff added RELAY_PORT and --port but left this spec stale, so the relay under-reports its own listen port in its settings panel
- **warning** `internal/cli/status.go:12` — executed: relay listening on 45673 via `serve --port` -> `agent-relay status` printed "relay: running (:8090)" because status/update resolve the port from the env only (config.ServePort); a relay started with --port is invisible to status/update -- disclosed only in the code comment at internal/cli/update.go:657, absent from `serve --help` and docs/deployment.md
- **notice** `install.sh:573` — read: the systemd unit hardcodes Environment=PORT=${PORT} (8090 by default) and never propagates RELAY_BIND, so in the systemd deployment the documented port-inside-RELAY_BIND path (lowest precedence, internal/config/listen.go:42) is shadowed by PORT -- RELAY_BIND=0.0.0.0:9000 there now silently binds :8090 instead of failing as it did before this diff
- **notice** `serve_port_test.go:134` — coverage: no test in the diff starts a relay whose bound port comes ONLY from RELAY_BIND (end-to-end) -- AC3 is pinned at unit level by TestListenAddr plus indirectly by TestServeFlagWinsOverEnv; I closed that gap by hand: RELAY_BIND=127.0.0.1:45671 -> log "listening on 127.0.0.1:45671", /healthz 200, and the /api/* Host guard correctly pinned the listen port (Host 127.0.0.1:45671 -> 200, Host 127.0.0.1:8090 -> 421)

---
_Auto-assembled by the niwa scribe from the Q&A gate. Task `6bf68a70-6c14-4504-bb64-837c8cc19d20`._
