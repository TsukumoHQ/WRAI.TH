# [relay/serve] two relays run on one host natively: `serve` takes a listen port (flag + env), default 8090 unchanged

## Team : wraith-backend (tsukumo)
## Branch : wraith-backend/6bf68a70-serve-port (from main)
## Relay task : 6bf68a70-6c14-4504-bb64-837c8cc19d20
## Trace : trace=2143e3a12fea14aaf1e21fc6b7ca5410
## Status : 🔵 SUBMITTED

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
docs/deployment.md             |  14 +++-
 internal/cli/cli.go            |   3 +-
 internal/cli/status.go         |   6 +-
 internal/cli/update.go         |  12 +--
 internal/config/listen.go      |  64 ++++++++++++++
 internal/config/listen_test.go |  79 ++++++++++++++++++
 main.go                        |  82 +++++++++++++++---
 serve_port_test.go             | 185 +++++++++++++++++++++++++++++++++++++++++
 8 files changed, 419 insertions(+), 26 deletions(-)
```

## 4. QA Log

_(no review round yet)_

## 5. Timeline


---
_Auto-assembled by the niwa scribe from the Q&A gate. Task `6bf68a70-6c14-4504-bb64-837c8cc19d20`._
