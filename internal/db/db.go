package db

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
)

type DB struct {
	conn   *sql.DB // writer: single connection, serializes all writes
	reader *sql.DB // reader: multiple connections for concurrent reads
	path   string
	clock  func() time.Time // nil = time.Now; see Now/SetClock
}

// Now is the ACK checker's clock: the obligations sweep and the legacy ACK
// marks read it, so one instant stamps both (DEC-wraith-obligations-1).
func (d *DB) Now() time.Time {
	if d.clock != nil {
		return d.clock().UTC()
	}
	return time.Now().UTC()
}

// SetClock pins Now to fn (nil restores time.Now). Test seam: the ACK
// equivalence test runs the legacy checker and the engine at one instant so
// their mark timestamps compare byte-for-byte.
func (d *DB) SetClock(fn func() time.Time) { d.clock = fn }

// resolveDBPath returns the database file path. RELAY_DB overrides the default
// (~/.agent-relay/relay.db) — set it in dev / CI / tests so a local `agent-relay`
// run never opens (and migrates) the production database. This is the guard
// against the footgun where a dev `agent-relay send` mutates prod.
func resolveDBPath() (string, error) {
	if p := os.Getenv("RELAY_DB"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home dir: %w", err)
	}
	return filepath.Join(home, ".agent-relay", "relay.db"), nil
}

// analyticsDBPath derives the sibling analytics DB path for a coordination DB
// path: relay.db -> relay.analytics.db. Telemetry (token_usage) lives here, off
// the coordination hot path, so hourly backups + 5-min checkpoints never churn
// its ~1.6M rows (R0 relay-perf split).
func analyticsDBPath(coordPath string) string {
	if strings.HasSuffix(coordPath, ".db") {
		return strings.TrimSuffix(coordPath, ".db") + ".analytics.db"
	}
	return coordPath + ".analytics.db"
}

var (
	attachDriverMu   sync.Mutex
	attachDriverDone = map[string]bool{}
)

// registerAttachDriver registers (once per analytics path) a sqlite3 driver whose
// every new connection ATTACHes the analytics DB as schema "analytics". Because a
// connection pool opens connections lazily, the ATTACH must run per-connection —
// a ConnectHook is the only reliable place. SQLite opens the attached file with
// the main connection's access mode, so a read-only pool attaches it read-only
// (and a read-only attach of a *missing* file fails — callers must ensure the
// writer creates it first, or guard with os.Stat). Returns the driver name.
func registerAttachDriver(analyticsPath string) string {
	name := "sqlite3_analytics_" + shortHash(analyticsPath)
	attachDriverMu.Lock()
	defer attachDriverMu.Unlock()
	if attachDriverDone[name] {
		return name
	}
	sql.Register(name, &sqlite3.SQLiteDriver{
		ConnectHook: func(c *sqlite3.SQLiteConn) error {
			_, err := c.Exec("ATTACH DATABASE ? AS analytics", []driver.Value{analyticsPath})
			return err
		},
	})
	attachDriverDone[name] = true
	return name
}

func shortHash(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:6])
}

func New() (*DB, error) {
	dbPath, err := resolveDBPath()
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(dbPath), 0700); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}

	// Every connection ATTACHes the analytics DB (telemetry lives there, off the
	// coordination hot path). The writer creates the analytics file on its first
	// connection; the reader pool is opened AFTER migrate() so the file already
	// exists when its read-only connections attach it.
	driverName := registerAttachDriver(analyticsDBPath(dbPath))

	// Writer pool: single connection serializes writes at Go level (SQLite only allows 1 writer).
	writer, err := sql.Open(driverName, dbPath+"?_journal_mode=WAL&_busy_timeout=10000&_synchronous=NORMAL&_cache_size=-20000&_foreign_keys=ON&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("open writer db: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	_, _ = writer.Exec("PRAGMA temp_store = MEMORY")

	if err := migrate(writer); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}

	// Reader pool: multiple connections for concurrent reads via WAL. Opened after
	// migrate so the analytics file exists for the read-only ATTACH.
	reader, err := sql.Open(driverName, dbPath+"?mode=ro&_journal_mode=WAL&_busy_timeout=10000&_foreign_keys=ON")
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("open reader db: %w", err)
	}
	reader.SetMaxOpenConns(10)
	reader.SetMaxIdleConns(5)
	_, _ = reader.Exec("PRAGMA mmap_size = 268435456") // 256MB
	_, _ = reader.Exec("PRAGMA temp_store = MEMORY")
	_, _ = reader.Exec("PRAGMA cache_size = -20000") // 20MB

	d := &DB{conn: writer, reader: reader, path: dbPath}

	// Referential-integrity reconcile (Phase 1, task 536ecc40). One-shot,
	// settings-marker guarded, snapshot-backed. Lives here (not migrate()) because
	// it needs *DB for the pre-mutation Backup()-style snapshot. Non-fatal: a
	// reconcile hiccup logs and leaves the marker unset (retry next boot) but never
	// blocks the relay from booting.
	d.maybeReconcileOrphans()

	return d, nil
}

func (d *DB) Close() error {
	_, _ = d.conn.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	// Checkpoint the attached analytics WAL too (no-op if not attached, e.g. a
	// plain read-only handle) so its -wal file is folded back on shutdown.
	_, _ = d.conn.Exec("PRAGMA analytics.wal_checkpoint(TRUNCATE)")
	if d.reader != nil && d.reader != d.conn {
		_ = d.reader.Close()
	}
	return d.conn.Close()
}

// ro returns the read-only connection pool, with Query/QueryRow bounded by
// readerTimeout (see roPool).
func (d *DB) ro() roPool {
	return roPool{d.reader}
}

// readerTimeout bounds every reader-pool Query/QueryRow: the wait to check a
// connection out of the pool AND the statement itself. Without it a saturated
// pool wedged the whole relay (2026-10-02, task 55323073): the 10 reader
// connections sat in sqlite3_step on ListProjectsWithInfoFiltered
// (projects.go:417) while the host was IO-stalled, and ~170 handlers queued
// forever in database/sql's conn wait (sql.go:1369) — including the ingest
// resolver holding Detector.mu, which then parked every hook. With a deadline
// a starved read errors out (context deadline exceeded) and its handler
// returns, instead of leaving a CLOSE_WAIT socket behind.
// var, not const: tests shrink it (same trick as writerTimeout).
var readerTimeout = 10 * time.Second

// roPool wraps the reader *sql.DB so the plain Query/QueryRow every read site
// calls (d.ro().Query(...)) runs under readerTimeout. QueryContext and friends
// pass through untouched: a caller that brings its own ctx owns its deadline.
type roPool struct{ *sql.DB }

// readerCtx returns a context bounded by readerTimeout. Its cancel is not
// returned on purpose: the *sql.Rows / *sql.Row outlive the call that created
// them, and cancelling early would abort the caller's iteration/Scan. The
// context's own timer releases it at the deadline (the AfterFunc only hands
// cancel to that moment, where it is a no-op, to keep the vet lostcancel check
// honest); Rows.Close stops database/sql's watcher goroutine before that.
func readerCtx() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), readerTimeout)
	_ = context.AfterFunc(ctx, cancel)
	return ctx
}

func (p roPool) Query(query string, args ...any) (*sql.Rows, error) {
	return p.DB.QueryContext(readerCtx(), query, args...)
}

func (p roPool) QueryRow(query string, args ...any) *sql.Row {
	return p.DB.QueryRowContext(readerCtx(), query, args...)
}

// writerTimeout bounds every writer-pool call (Exec and transactions). The
// writer pool is a single connection (SetMaxOpenConns(1)) shared by every
// write in the app; without a bound, a caller waiting to acquire it — or a
// call that starts running — blocks forever behind whatever else is holding
// or using it (a long-running op, a leaked tx, pool exhaustion). go-sqlite3
// honors context cancellation by calling sqlite3_interrupt on the connection,
// so a timeout here actually aborts the call server-side instead of quietly
// finishing after the caller has already errored out.
// var, not const: tests shrink it to exercise the timeout path without a real
// 15s wait.
var writerTimeout = 15 * time.Second

// writerSlowWait is the threshold above which a single-writer op is logged as a
// `writer wait:` line. Writer starvation was invisible before this: a scan or
// flush that held the sole writer connection (SetMaxOpenConns(1)) just made every
// other write silently wait out its timeout — the 91 `context deadline exceeded`
// lines of 2026-09-02 had no attributable cause in the log. Observability only:
// nothing about writerTimeout, the pool, or any SQL changes. A var, not a const,
// so tests shrink it (same trick as writerTimeout in wedge_test.go).
var writerSlowWait = 2 * time.Second

// writerQueryPrefix renders the first 48 chars of a query with internal
// whitespace collapsed, so a writer-wait line is one grep-able line.
func writerQueryPrefix(query string) string {
	q := strings.Join(strings.Fields(query), " ")
	if len(q) > 48 {
		q = q[:48]
	}
	return q
}

// shortFuncName strips the package path from a runtime function name
// ("agent-relay/internal/db.(*DB).SweepDanglingBoards" -> "SweepDanglingBoards").
func shortFuncName(full string) string {
	if i := strings.LastIndex(full, "."); i >= 0 {
		return full[i+1:]
	}
	return full
}

// writerExec runs Exec on the writer connection bounded by writerTimeout. It logs
// one `writer wait:` line — on the success path AND the error/deadline path — when
// the call, including the wait to acquire the single writer connection from the
// pool, takes at least writerSlowWait. The returned result/error are unchanged.
func (d *DB) writerExec(query string, args ...interface{}) (sql.Result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), writerTimeout)
	defer cancel()
	start := time.Now()
	// Acquire the single writer connection explicitly so the time it is HELD
	// (the statement) is measured apart from the time spent queueing for it.
	conn, err := d.conn.Conn(ctx)
	var res sql.Result
	if err == nil {
		acquired := time.Now()
		res, err = conn.ExecContext(ctx, query, args...)
		logWriterHold("op="+writerQueryPrefix(query), time.Since(acquired))
		_ = conn.Close() // return it to the pool
	}
	if waited := time.Since(start); waited >= writerSlowWait {
		log.Printf("writer wait: %s waited=%s", writerQueryPrefix(query), waited.Round(time.Millisecond))
	}
	return res, err
}

// writerHoldSlow is the threshold above which the HOLDER of the single writer
// connection is logged (`writer hold:` op/caller + held ms). The `writer wait:`
// lines only name the victims queueing behind the writer; the 2026-11-10 field
// window (task 33dab33d) showed 15-23s waits with no attributable holder. A var
// so tests shrink it.
var writerHoldSlow = 2 * time.Second

// logWriterHold logs one `writer hold:` line when the writer connection was held
// for at least writerHoldSlow. who is "op=<query prefix>" or "caller=<func>".
func logWriterHold(who string, held time.Duration) {
	if held >= writerHoldSlow {
		log.Printf("writer hold: %s held=%dms", who, held.Milliseconds())
	}
}

// writerTx wraps *sql.Tx to release the ctx bounding its lifetime as soon as
// the transaction is finished, instead of leaking it until writerTimeout
// fires. If the caller never calls Commit/Rollback within writerTimeout, the
// ctx expires and database/sql rolls the transaction back automatically.
//
// conn is the dedicated writer connection the tx runs on, checked out of the
// pool by beginWriterTx and returned to it on Commit/Rollback. Holding an
// explicit connection lets the pool-acquire wait and the transaction body use
// SEPARATE deadlines (see beginWriterTx): a slow acquire can no longer eat into
// the body's budget and guillotine an already-open tx mid-statement.
type writerTx struct {
	*sql.Tx
	cancel context.CancelFunc
	conn   *sql.Conn

	// caller and acquired attribute the hold (`writer hold:` line) on release.
	caller   string
	acquired time.Time
}

func (t *writerTx) Commit() error {
	err := t.Tx.Commit()
	t.cancel()
	t.release()
	return err
}

func (t *writerTx) Rollback() error {
	err := t.Tx.Rollback()
	t.cancel()
	t.release()
	return err
}

// release returns the dedicated writer connection to the pool exactly once, so
// the common Commit()-then-deferred-Rollback() pattern doesn't double-close it.
func (t *writerTx) release() {
	if t.conn != nil {
		logWriterHold("caller="+t.caller, time.Since(t.acquired))
		_ = t.conn.Close()
		t.conn = nil
	}
}

// beginWriterTx starts a transaction on the writer connection. It bounds the
// pool-acquire and the transaction body with SEPARATE writerTimeout budgets:
//
//   - acqCtx bounds only checking the single writer connection out of the pool,
//     so a wedged/held writer can never hang the caller forever (serve-wedge
//     fix, task 34037526).
//   - the body context (cancelled only by Commit/Rollback) starts fresh once the
//     connection is in hand, giving every statement + the commit a full budget.
//
// Previously a single shared ctx bounded both: under writer contention (the
// 2026-09-02 window) a slow acquire consumed most of the deadline, then the
// deadline fired mid-body, database/sql rolled the tx back on its own
// goroutine, and the following Exec/Commit hit an already-finished tx —
// "sql: transaction has already been committed or rolled back". Splitting the
// budgets means the body is never reused after a background rollback.
func (d *DB) beginWriterTx() (*writerTx, error) {
	acqCtx, acqCancel := context.WithTimeout(context.Background(), writerTimeout)
	start := time.Now()
	conn, err := d.conn.Conn(acqCtx)
	acqCancel()
	acquired := time.Now()
	caller := "?"
	if pc, _, _, ok := runtime.Caller(1); ok {
		if fn := runtime.FuncForPC(pc); fn != nil {
			caller = shortFuncName(fn.Name())
		}
	}
	if waited := acquired.Sub(start); waited >= writerSlowWait {
		log.Printf("writer wait: begin-tx caller=%s waited=%s", caller, waited.Round(time.Millisecond))
	}
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), writerTimeout)
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		cancel()
		_ = conn.Close() // return the connection to the pool
		return nil, err
	}
	return &writerTx{Tx: tx, cancel: cancel, conn: conn, caller: caller, acquired: acquired}, nil
}

// Path returns the database file path.
func (d *DB) Path() string {
	return d.path
}

// Optimize runs PRAGMA optimize and a passive WAL checkpoint on the writer.
// Safe to call periodically (e.g. every 5 minutes).
func (d *DB) Optimize() {
	// Not writerExec (no writerTimeout: optimize/checkpoint must finish), but the
	// writer connection is checked out once so each statement's HOLD is logged
	// apart from the queueing — a slow optimize/checkpoint is attributable as a
	// writer holder (33dab33d).
	conn, err := d.conn.Conn(context.Background())
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	for _, q := range []string{
		"PRAGMA optimize",
		"PRAGMA wal_checkpoint(PASSIVE)",
		// The analytics WAL is small (telemetry deltas) and separate from the
		// coord DB — checkpointing it here never churns the coordination file (R0).
		"PRAGMA analytics.wal_checkpoint(PASSIVE)",
	} {
		start := time.Now()
		_, _ = conn.ExecContext(context.Background(), q)
		logWriterHold("op="+q, time.Since(start))
	}
}

// Backup writes a consistent snapshot of the database next to it via SQLite's
// VACUUM INTO (safe on a live WAL database), rotating through `keep` numbered
// files: relay.db.bak.0 (newest) .. relay.db.bak.(keep-1). Returns the path of
// the new snapshot. Gives a recovery point against corruption or an accidental
// destructive operation — the single DB file was previously the only copy.
func (d *DB) Backup(keep int) (string, error) {
	if keep < 1 {
		keep = 1
	}
	// Rotate older snapshots up by one slot; the oldest drops off.
	for i := keep - 1; i > 0; i-- {
		older := fmt.Sprintf("%s.bak.%d", d.path, i)
		newer := fmt.Sprintf("%s.bak.%d", d.path, i-1)
		_ = os.Remove(older)
		if _, err := os.Stat(newer); err == nil {
			_ = os.Rename(newer, older)
		}
	}
	dst := fmt.Sprintf("%s.bak.0", d.path)
	_ = os.Remove(dst) // VACUUM INTO fails if the target already exists

	// VACUUM INTO runs on a dedicated ad-hoc connection, NOT d.conn (the
	// single-connection writer pool every app write serializes behind).
	// VACUUM INTO on a large DB can take minutes; running it on the writer
	// pool would check that connection out of the pool for the whole copy,
	// wedging every other write behind Go's database/sql pool wait (which has
	// no timeout on any call site) — the serve-wedge root cause.
	backupConn, err := sql.Open("sqlite3", d.path+"?_busy_timeout=10000&mode=ro")
	if err != nil {
		return "", fmt.Errorf("open backup connection: %w", err)
	}
	defer func() { _ = backupConn.Close() }()
	backupConn.SetMaxOpenConns(1)

	if _, err := backupConn.Exec("VACUUM INTO ?", dst); err != nil {
		return "", fmt.Errorf("vacuum into %s: %w", dst, err)
	}
	return dst, nil
}

// Probe is the /healthz liveness check: one trivial read on the reader pool and
// one checkout of the single writer connection, each bounded by timeout. It
// fails exactly when a real request would hang — a saturated reader pool or a
// held/leaked writer — which /api/health (unbounded COUNT(*)s) could not show.
// The returned map names each pool's outcome ("ok" or the error).
func (d *DB) Probe(timeout time.Duration) (map[string]string, error) {
	out := map[string]string{}
	var firstErr error
	fail := func(pool string, err error) {
		out[pool] = err.Error()
		if firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", pool, err)
		}
	}

	rctx, rcancel := context.WithTimeout(context.Background(), timeout)
	defer rcancel()
	var one int
	// Touches a real page (not a bare SELECT 1) so a stalled disk shows too;
	// always exactly one row, even on an empty DB.
	if err := d.reader.QueryRowContext(rctx, "SELECT COUNT(*) FROM (SELECT 1 FROM projects LIMIT 1)").Scan(&one); err != nil {
		fail("reader", err)
	} else {
		out["reader"] = "ok"
	}

	wctx, wcancel := context.WithTimeout(context.Background(), timeout)
	defer wcancel()
	if c, err := d.conn.Conn(wctx); err != nil {
		fail("writer", err)
	} else {
		_ = c.Close()
		out["writer"] = "ok"
	}
	return out, firstErr
}

// GetHealthStats returns aggregate database statistics for the /health endpoint.
func (d *DB) GetHealthStats() map[string]int64 {
	stats := map[string]int64{}
	tables := []string{"agents", "messages", "tasks", "projects", "memories", "boards", "conversations"}
	for _, t := range tables {
		var c int64
		_ = d.ro().QueryRow("SELECT COUNT(*) FROM " + t).Scan(&c)
		stats[t] = c
	}
	return stats
}

// DBPath returns the database path (RELAY_DB override or default) without
// opening it.
func DBPath() (string, error) {
	return resolveDBPath()
}

// NewReadOnly opens the database in read-only mode for CLI queries.
// Does not run migrations or create the directory.
func NewReadOnly() (*DB, error) {
	dbPath, err := DBPath()
	if err != nil {
		return nil, fmt.Errorf("get db path: %w", err)
	}

	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("database not found at %s (relay never started?)", dbPath)
	}

	// Attach the analytics DB read-only so CLI queries that read token_usage still
	// resolve it (it moved out of the coordination DB, R0). Only when the file
	// exists — a read-only attach of a missing file fails, and a box that never
	// wrote telemetry has no analytics DB and no token_usage rows to query.
	driverName := "sqlite3"
	if apath := analyticsDBPath(dbPath); fileExists(apath) {
		driverName = registerAttachDriver(apath)
	}

	conn, err := sql.Open(driverName, dbPath+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("open db readonly: %w", err)
	}

	conn.SetMaxOpenConns(1)

	return &DB{conn: conn, reader: conn, path: dbPath}, nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// ensureColumns checks a table for missing columns and adds them via ALTER TABLE.
func ensureColumns(conn *sql.DB, table string, columns map[string]string) {
	rows, err := conn.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return
	}
	defer func() { _ = rows.Close() }()

	existing := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull int
		var dflt sql.NullString
		var pk int
		_ = rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk)
		existing[name] = true
	}

	for col, def := range columns {
		if !existing[col] {
			_, _ = conn.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, col, def))
		}
	}
}

func migrate(conn *sql.DB) error {
	schema := `
	CREATE TABLE IF NOT EXISTS agents (
		id              TEXT PRIMARY KEY,
		name            TEXT NOT NULL,
		role            TEXT NOT NULL DEFAULT '',
		description     TEXT NOT NULL DEFAULT '',
		registered_at   TEXT NOT NULL,
		last_seen       TEXT NOT NULL,
		project         TEXT NOT NULL DEFAULT 'default',
		reports_to      TEXT,
		profile_slug    TEXT,
		status          TEXT NOT NULL DEFAULT 'active',
		deactivated_at  TEXT,
		is_executive    INTEGER NOT NULL DEFAULT 0,
		session_id      TEXT
	);

	CREATE TABLE IF NOT EXISTS messages (
		id         TEXT PRIMARY KEY,
		from_agent TEXT NOT NULL,
		to_agent   TEXT NOT NULL,
		reply_to   TEXT,
		type       TEXT NOT NULL DEFAULT 'notification',
		subject    TEXT NOT NULL DEFAULT '',
		content    TEXT NOT NULL,
		metadata   TEXT NOT NULL DEFAULT '{}',
		created_at TEXT NOT NULL,
		read_at    TEXT,
		project    TEXT NOT NULL DEFAULT 'default'
	);

	CREATE INDEX IF NOT EXISTS idx_messages_to ON messages(to_agent);
	CREATE INDEX IF NOT EXISTS idx_messages_from ON messages(from_agent);
	CREATE INDEX IF NOT EXISTS idx_messages_unread ON messages(to_agent, read_at) WHERE read_at IS NULL;
	CREATE INDEX IF NOT EXISTS idx_messages_thread ON messages(reply_to);

	-- Conversations
	CREATE TABLE IF NOT EXISTS conversations (
		id          TEXT PRIMARY KEY,
		title       TEXT NOT NULL,
		created_by  TEXT NOT NULL,
		created_at  TEXT NOT NULL,
		archived_at TEXT,
		project     TEXT NOT NULL DEFAULT 'default'
	);

	CREATE TABLE IF NOT EXISTS conversation_members (
		conversation_id TEXT NOT NULL,
		agent_name      TEXT NOT NULL,
		joined_at       TEXT NOT NULL,
		left_at         TEXT,
		PRIMARY KEY (conversation_id, agent_name)
	);
	CREATE INDEX IF NOT EXISTS idx_conv_members_agent ON conversation_members(agent_name);

	CREATE TABLE IF NOT EXISTS conversation_reads (
		conversation_id TEXT NOT NULL,
		agent_name      TEXT NOT NULL,
		last_read_at    TEXT NOT NULL,
		PRIMARY KEY (conversation_id, agent_name)
	);
	`

	if _, err := conn.Exec(schema); err != nil {
		return err
	}

	// --- Ensure all columns exist on every table (safe for old and new DBs) ---

	ensureColumns(conn, "agents", map[string]string{
		"project":           "TEXT NOT NULL DEFAULT 'default'",
		"reports_to":        "TEXT",
		"profile_slug":      "TEXT",
		"status":            "TEXT NOT NULL DEFAULT 'active'",
		"deactivated_at":    "TEXT",
		"is_executive":      "INTEGER NOT NULL DEFAULT 0",
		"session_id":        "TEXT",
		"org_id":            "TEXT",
		"interest_tags":     "TEXT NOT NULL DEFAULT '[]'",
		"max_context_bytes": "INTEGER NOT NULL DEFAULT 16384",
		"avatar_url":        "TEXT",
		// is_service marks a system/daemon identity (monitoring/QA) that is always
		// eligible to send, exempt from the sender-liveness gate (T2). Additive,
		// default 0; agentColumns/scanAgent scan it as the last agent column.
		"is_service": "INTEGER NOT NULL DEFAULT 0",
		// cwd is the stable identity key for hook-based session binding: a Claude
		// Code session_id rotates on /clear, but the worktree cwd does not. Kept
		// out of agentColumns/scanAgent on purpose (dedicated queries only).
		"cwd": "TEXT NOT NULL DEFAULT ''",
		// token_hash is the sha256 (hex) of the agent's relay token (S3b
		// 05525713): minted by register_agent, returned once, never stored in
		// clear. NULL = no token minted. Kept out of agentColumns/scanAgent
		// (dedicated queries only), so no read path can ever serialize it.
		"token_hash": "TEXT",
	})

	// Projects table (planet_type assigned per project)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS projects (
		name        TEXT PRIMARY KEY,
		planet_type TEXT NOT NULL DEFAULT '',
		created_at  TEXT NOT NULL DEFAULT ''
	)`)

	// Settings table (key-value, e.g. sun_type)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS settings (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL DEFAULT ''
	)`)

	// Backfill projects from existing agents
	backfillProjects(conn)

	// The implicit 'default' project is gone: every call must resolve a real
	// project or be rejected (guardIdentity). The row is no longer auto-created,
	// and migratePurgeDefaultProject removes any legacy 'default' data on boot.
	nowStr := time.Now().UTC().Format("2006-01-02T15:04:05Z")

	// Typed-ticket enforcement flag (V-lifecycle). Per-project opt-in: the relay
	// serves many projects, so a hard "no goal/AC/dod → refuse" default would
	// break every free-form dispatcher. Default 0 (off); niwa and tsukumo are
	// seeded on as the rollout projects. Flip others with require_typed_ticket = 1.
	ensureColumns(conn, "projects", map[string]string{
		"require_typed_ticket": "INTEGER NOT NULL DEFAULT 0",
		// wip_limit (task e2273dc3): how many accepted / in-progress tasks one
		// agent may hold in this project; 0 = unlimited. Default 1.
		"wip_limit": "INTEGER NOT NULL DEFAULT 1",
	})
	// ONE-SHOT seed per project, guarded by a settings marker. The old code re-ran
	// the UPDATE on every boot, so an operator who deliberately opted a project out
	// (SetProjectRequiresTypedTicket false) was silently re-enabled at the next
	// relay restart. Seed each rollout default exactly once; after that the flag is
	// operator-owned and survives restarts.
	seedTypedTicketOn := func(project, planet, marker string) {
		_, _ = conn.Exec("INSERT OR IGNORE INTO projects (name, planet_type, created_at) VALUES (?, ?, ?)", project, planet, nowStr)
		var seeded string
		_ = conn.QueryRow("SELECT value FROM settings WHERE key = ?", marker).Scan(&seeded)
		if seeded == "" {
			_, _ = conn.Exec("UPDATE projects SET require_typed_ticket = 1 WHERE name = ?", project)
			_, _ = conn.Exec("INSERT INTO settings (key, value) VALUES (?, 'done') ON CONFLICT(key) DO UPDATE SET value = 'done'", marker)
		}
	}
	seedTypedTicketOn("niwa", "forest/1", "seed_niwa_typed_ticket")
	// tsukumo is the fleet's own project — enforce typed tickets so a bare
	// self-dispatch (the 43189533 loophole) is refused for us, not just niwa.
	seedTypedTicketOn("tsukumo", "forest/1", "seed_tsukumo_typed_ticket")

	// Memory Protocol v2 write-side guard (DEC-governance-memory-protocol-2):
	// same opt-in + debrayable philosophy and one-shot seed pattern as
	// require_typed_ticket above — an operator's later opt-out survives restart.
	ensureColumns(conn, "projects", map[string]string{
		"require_memory_discipline": "INTEGER NOT NULL DEFAULT 0",
	})
	seedMemoryDisciplineOn := func(project, planet, marker string) {
		_, _ = conn.Exec("INSERT OR IGNORE INTO projects (name, planet_type, created_at) VALUES (?, ?, ?)", project, planet, nowStr)
		var seeded string
		_ = conn.QueryRow("SELECT value FROM settings WHERE key = ?", marker).Scan(&seeded)
		if seeded == "" {
			_, _ = conn.Exec("UPDATE projects SET require_memory_discipline = 1 WHERE name = ?", project)
			_, _ = conn.Exec("INSERT INTO settings (key, value) VALUES (?, 'done') ON CONFLICT(key) DO UPDATE SET value = 'done'", marker)
		}
	}
	seedMemoryDisciplineOn("niwa", "forest/1", "seed_niwa_memory_discipline")
	seedMemoryDisciplineOn("tsukumo", "forest/1", "seed_tsukumo_memory_discipline")

	// Soft-archive (DEC-wraith-archive-project-1). NULL = active, RFC3339 = archived.
	// A COLUMN (not a side-table): projects has no scanProject lockstep and already
	// carries ensureColumns lifecycle flags, so the Q2 side-table rationale does not
	// apply. Additive + old-binary-compatible (an older binary never selects it and
	// treats every project as active). Mirrors tasks.archived_at.
	ensureColumns(conn, "projects", map[string]string{
		"archived_at": "TEXT",
	})

	ensureColumns(conn, "messages", map[string]string{
		"conversation_id": "TEXT",
		"project":         "TEXT NOT NULL DEFAULT 'default'",
		"task_id":         "TEXT",
		"priority":        "TEXT NOT NULL DEFAULT 'P2'",
		"ttl_seconds":     "INTEGER NOT NULL DEFAULT 14400",
		"expired_at":      "TEXT",
		// --- Comms-discipline (DEC-relay-comms-discipline-1) — the sender's
		// declared action intent {ask|do|decide|none}. Derived server-side at
		// insert from (type, reply_to) when the caller omits it. 'none' routes a
		// message no-wake (still peekable in get_inbox, excluded from the wake
		// COUNT). Additive + nullable: an old row / older client reads NULL and,
		// per the wake predicate's COALESCE(...,'do'), keeps WAKING — no fleet
		// break. A guard clause makes 'none' unable to suppress a
		// P0/question/task/blocked wake even if mis-tagged.
		"action_required": "TEXT",
		// --- Correlation (trace_id v1) — inherited, never caller-required: a
		// reply takes its parent message's trace_id, a task-announcement message
		// takes its task's. See deriveTraceID (messages.go). NULL = no trace.
		"trace_id": "TEXT",
		// --- Idempotency (outbox-replay fix, task ac328091/34037526 part B) — an
		// OPTIONAL caller-supplied key. A retry of the same logical send (e.g.
		// after a client-side timeout that actually landed) reuses the same key
		// and InsertMessageWithDeliveries short-circuits to the ORIGINAL message
		// instead of creating a new one — no new delivery_id, no fleet-wide
		// duplicate wake. NULL/empty (the default) = no dedup, unchanged behavior;
		// legitimate identical-content resends (heartbeats, repeated status) never
		// pass a key and are completely unaffected.
		"idempotency_key": "TEXT",
	})

	ensureColumns(conn, "conversations", map[string]string{
		"project": "TEXT NOT NULL DEFAULT 'default'",
	})

	// Indexes (all idempotent)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_agents_project ON agents(project)`)
	_, _ = conn.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_agents_project_name ON agents(project, name)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_agents_cwd ON agents(cwd)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_agents_token_hash ON agents(token_hash)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_project ON messages(project)`)
	// Hot path: the legacy get_inbox direct-DM / broadcast branches select by
	// (project, to_agent) ordered by created_at. Without this the OR-query fell
	// back to idx_messages_project and SCANNED every message in the project; the
	// UNION-split branches SEARCH this index by agent instead (relay-perf R1).
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_project_to ON messages(project, to_agent, created_at)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_conversation ON messages(conversation_id)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_task ON messages(task_id)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_priority ON messages(priority)`)
	// Drives the retention GC purge of soft-expired messages (PurgeExpiredMessages).
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_expired ON messages(expired_at) WHERE expired_at IS NOT NULL`)
	// Backs InsertMessageWithDeliveries' dedup lookup — partial index, only the
	// small minority of messages that actually carry an idempotency_key pay for it.
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_idempotency ON messages(project, from_agent, idempotency_key) WHERE idempotency_key IS NOT NULL AND idempotency_key != ''`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_conversations_project ON conversations(project)`)

	// Remove old global UNIQUE constraint on agents.name (existing DBs only).
	migrateDropGlobalUnique(conn)

	// Memory system
	if err := migrateMemories(conn); err != nil {
		return fmt.Errorf("migrate memories: %w", err)
	}

	// Per-agent read receipts
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS message_reads (
		message_id TEXT NOT NULL,
		agent_name TEXT NOT NULL,
		project    TEXT NOT NULL DEFAULT 'default',
		read_at    TEXT NOT NULL,
		UNIQUE(message_id, agent_name)
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_message_reads_agent ON message_reads(agent_name, project)`)

	// Deliveries (per-recipient message tracking)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS deliveries (
		id              TEXT PRIMARY KEY,
		message_id      TEXT NOT NULL,
		to_agent        TEXT NOT NULL,
		state           TEXT NOT NULL DEFAULT 'queued',
		sequence_number INTEGER NOT NULL DEFAULT 0,
		created_at      TEXT NOT NULL,
		surfaced_at     TEXT,
		acknowledged_at TEXT,
		expired_at      TEXT,
		project         TEXT NOT NULL DEFAULT 'default',
		FOREIGN KEY (message_id) REFERENCES messages(id)
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_deliveries_message ON deliveries(message_id)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_deliveries_agent_state ON deliveries(to_agent, project, state)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_deliveries_state ON deliveries(state)`)

	// Deadletter (T6): a durable journal of expired-UNREAD deliveries. The
	// message-retention GC (PurgeExpiredMessages) hard-deletes expired messages +
	// their deliveries, so an unread P0/P1 that TTL-expires would otherwise vanish
	// with no trace. This table is captured at expiry time (ExpireDeliveries) and
	// SURVIVES that GC. It has its own long-horizon retention sweep
	// (PurgeOldDeadletter) so it stays bounded — non-P0/P1 reclaimed after
	// DeadletterShortRetention, P0/P1 kept far longer (DeadletterLongRetention).
	// UNIQUE(message_id,to_agent) makes the capture idempotent.
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS deadletter (
		id          TEXT PRIMARY KEY,
		message_id  TEXT NOT NULL,
		to_agent    TEXT NOT NULL,
		from_agent  TEXT NOT NULL,
		priority    TEXT NOT NULL DEFAULT 'P2',
		subject     TEXT NOT NULL DEFAULT '',
		project     TEXT NOT NULL DEFAULT 'default',
		created_at  TEXT NOT NULL,
		expired_at  TEXT NOT NULL,
		UNIQUE(message_id, to_agent)
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_deadletter_agent ON deadletter(to_agent, project, expired_at)`)

	// Message tombstones (DEC-wraith-tombstones-1): PurgeExpiredMessages leaves
	// one content-free row per hard-deleted message, written in the purge tx, so
	// a purged id stays resolvable for reply_to and replay. Graph + routing
	// facts only — never subject/content/metadata. Never read by inbox/wake.
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS message_tombstones (
		id              TEXT PRIMARY KEY,
		project         TEXT NOT NULL,
		from_agent      TEXT NOT NULL,
		to_agent        TEXT NOT NULL,
		type            TEXT NOT NULL,
		reply_to        TEXT,
		task_id         TEXT,
		trace_id        TEXT,
		action_required TEXT,
		priority        TEXT,
		created_at      TEXT NOT NULL,
		purged_at       TEXT NOT NULL
	) WITHOUT ROWID`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_message_tombstones_reply ON message_tombstones(reply_to) WHERE reply_to IS NOT NULL`)

	// Obligations engine (DEC-wraith-obligations-1, slice 1): norms are seeded
	// templates whose trigger/what/while/bearer are closed Go enums (see
	// obligations.go), obligations their instances. UNIQUE(norm_id,
	// bindings_hash) + INSERT OR IGNORE: one instance per circumstance.
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS norms (
		id                 TEXT PRIMARY KEY,
		version            INTEGER NOT NULL DEFAULT 1,
		project            TEXT,
		subject_kind       TEXT NOT NULL,
		trigger            TEXT NOT NULL,
		what               TEXT NOT NULL,
		while_pred         TEXT NOT NULL,
		deadline_kind      TEXT NOT NULL,
		deadline_anchor    TEXT,
		deadline_setting   TEXT,
		deadline_default_s INTEGER,
		deadline_min_s     INTEGER,
		deadline_max_s     INTEGER,
		bearer_kind        TEXT NOT NULL,
		sanction           TEXT NOT NULL,
		sanction_template  TEXT NOT NULL,
		on_unfulfilled     TEXT,
		max_depth          INTEGER NOT NULL DEFAULT 0,
		irreducible        INTEGER NOT NULL DEFAULT 0,
		eval_order         INTEGER NOT NULL,
		enabled            INTEGER NOT NULL DEFAULT 1
	)`)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS obligations (
		id                   TEXT PRIMARY KEY,
		project              TEXT NOT NULL,
		norm_id              TEXT NOT NULL,
		norm_version         INTEGER NOT NULL,
		bindings_hash        TEXT NOT NULL,
		subject_kind         TEXT NOT NULL,
		subject_id           TEXT NOT NULL,
		bearer_kind          TEXT NOT NULL,
		bearer               TEXT NOT NULL,
		state                TEXT NOT NULL,
		created_at           TEXT NOT NULL,
		deadline_at          TEXT,
		closed_at            TEXT,
		done_at              TEXT,
		late_by_ms           INTEGER,
		escalation_depth     INTEGER NOT NULL DEFAULT 0,
		parent_obligation_id TEXT,
		discharge_evidence   TEXT,
		decline_reason_class TEXT,
		UNIQUE (norm_id, bindings_hash)
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_obligations_active ON obligations(state, deadline_at) WHERE state = 'active'`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_obligations_bearer ON obligations(project, bearer, state)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_obligations_subject ON obligations(subject_kind, subject_id)`)
	// The two ACK norms reproduce the legacy checker (design §4.1): texts,
	// settings, clamps and the escalate-before-notify order are the legacy ones.
	_, _ = conn.Exec(`INSERT OR IGNORE INTO norms (id, subject_kind, trigger, what, while_pred, deadline_kind, deadline_anchor,
		deadline_setting, deadline_default_s, deadline_min_s, deadline_max_s, bearer_kind, sanction, sanction_template, eval_order)
		VALUES
		('ack.escalate', 'task', 'task_pending_unclaimed', 'task_left_pending', 'task_pending_live', 'time', 'dispatched_at',
		 'ack_escalate_age', 2700, 60, 86400, 'assignee_profile', 'notify_dispatcher_push',
		 'ESCALATED: Task ''%s'' no ACK for %dmin. Consider re-dispatching.', 1),
		('ack.notify', 'task', 'task_pending_unclaimed', 'task_left_pending', 'task_pending_live', 'time', 'dispatched_at',
		 'ack_notify_age', 900, 60, 86400, 'assignee_profile', 'notify_dispatcher_push',
		 'Task ''%s'' no ACK after %dmin. Profile: %s', 2)`)
	// Slice 1 stored escalation_depth 0 on every ACK obligation; the chain's
	// lower-rung close relies on the real depth. Idempotent backfill.
	_, _ = conn.Exec(`UPDATE obligations SET escalation_depth = 1 WHERE norm_id = 'ack.escalate' AND escalation_depth = 0`)
	// Rungs 2/3 of the ACK chain (slice 2a): a resolvable agent before the
	// human, the human only last. Own settings, independent of the 1/2 ages.
	_, _ = conn.Exec(`INSERT OR IGNORE INTO norms (id, subject_kind, trigger, what, while_pred, deadline_kind, deadline_anchor,
		deadline_setting, deadline_default_s, deadline_min_s, deadline_max_s, bearer_kind, sanction, sanction_template, max_depth, eval_order)
		VALUES
		('ack.manager', 'task', 'task_pending_unclaimed', 'task_left_pending', 'task_pending_live', 'time', 'dispatched_at',
		 'ack_manager_age', 5400, 60, 172800, 'assignee_profile', 'message',
		 'Task ''%s'' still no ACK after %dmin; dispatcher %s has not re-dispatched it.', 3, 0),
		('ack.human', 'task', 'task_pending_unclaimed', 'task_left_pending', 'task_pending_live', 'time', 'dispatched_at',
		 'ack_human_age', 14400, 60, 172800, 'assignee_profile', 'message',
		 'Task ''%s'' still no ACK after %dmin; the agent escalation chain did not resolve it.', 3, -1)`)
	// Answer chain (roadmap item 10, task 044a4876): every direct/team message
	// tagged ask or decide opens answer.reply on each recipient. Rungs 1/2
	// (the recipient's role, then the human at max depth) are seeded here and
	// opened by the breach sweep (slice B). No backfill: only messages sent
	// after this row exists get obligations.
	_, _ = conn.Exec(`INSERT OR IGNORE INTO norms (id, subject_kind, trigger, what, while_pred, deadline_kind, deadline_anchor,
		deadline_setting, deadline_default_s, deadline_min_s, deadline_max_s, bearer_kind, sanction, sanction_template,
		on_unfulfilled, max_depth, eval_order)
		VALUES
		('answer.reply', 'message', 'message_ask', 'message_answered', 'message_open', 'time', 'created_at',
		 'answer_reply_age', 3600, 60, 86400, 'recipient', 'open_child',
		 'Unanswered %s from %s to %s after %dmin: %s', 'answer.role', 2, 2),
		('answer.role', 'message', 'message_ask', 'message_answered', 'message_open', 'time', 'created_at',
		 'answer_role_age', 7200, 60, 172800, 'recipient_role', 'open_child',
		 'Unanswered %s from %s to %s after %dmin (escalated to you as %s''s lead): %s', 'answer.human', 2, 1),
		('answer.human', 'message', 'message_ask', 'message_answered', 'message_open', 'time', 'created_at',
		 NULL, NULL, NULL, NULL, 'human', 'message',
		 'Unanswered %s from %s to %s after %dmin; the agent escalation chain did not resolve it: %s', NULL, 2, 0)`)

	// Backfill deliveries for existing messages
	migrateDeliveries(conn)

	// File locks
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS file_locks (
		id          TEXT PRIMARY KEY,
		agent_name  TEXT NOT NULL,
		project     TEXT NOT NULL,
		file_paths  TEXT NOT NULL,
		claimed_at  TEXT NOT NULL,
		released_at TEXT,
		ttl_seconds INTEGER NOT NULL DEFAULT 1800
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_file_locks_project ON file_locks(project)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_file_locks_agent ON file_locks(agent_name, project)`)

	// Profiles
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS profiles (
		id           TEXT PRIMARY KEY,
		slug         TEXT NOT NULL,
		name         TEXT NOT NULL,
		role         TEXT NOT NULL DEFAULT '',
		context_pack TEXT NOT NULL DEFAULT '',
		soul_keys    TEXT NOT NULL DEFAULT '[]',
		project      TEXT NOT NULL DEFAULT 'default',
		org_id       TEXT,
		created_at   TEXT NOT NULL,
		updated_at   TEXT NOT NULL
	)`)
	_, _ = conn.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_profiles_project_slug ON profiles(project, slug)`)
	ensureColumns(conn, "profiles", map[string]string{
		"skills":        "TEXT NOT NULL DEFAULT '[]'",
		"vault_paths":   "TEXT NOT NULL DEFAULT '[]'",
		"allowed_tools": "TEXT NOT NULL DEFAULT '[]'",
		"pool_size":     "INTEGER NOT NULL DEFAULT 3",
		"exit_prompt":   "TEXT NOT NULL DEFAULT ''",
	})

	// Tasks
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS tasks (
		id              TEXT PRIMARY KEY,
		profile_slug    TEXT NOT NULL,
		assigned_to     TEXT,
		dispatched_by   TEXT NOT NULL,
		title           TEXT NOT NULL,
		description     TEXT NOT NULL DEFAULT '',
		priority        TEXT NOT NULL DEFAULT 'P2',
		status          TEXT NOT NULL DEFAULT 'pending',
		result          TEXT,
		blocked_reason  TEXT,
		project         TEXT NOT NULL DEFAULT 'default',
		dispatched_at   TEXT NOT NULL,
		accepted_at     TEXT,
		started_at      TEXT,
		completed_at    TEXT,
		reply_to_task   TEXT
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_tasks_project_status ON tasks(project, status)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_tasks_profile ON tasks(project, profile_slug)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_tasks_priority ON tasks(project, priority, status)`)
	ensureColumns(conn, "tasks", map[string]string{
		"ack_notified_at":  "TEXT",
		"ack_escalated_at": "TEXT",
		"parent_task_id":   "TEXT",
		"board_id":         "TEXT",
		"archived_at":      "TEXT",

		// --- Linear zone (read-only, replicated from Linear SSOT) ---
		"source":            "TEXT NOT NULL DEFAULT 'native'", // 'native' | 'linear'
		"linear_issue_id":   "TEXT",
		"linear_key":        "TEXT", // e.g. SYN-123
		"external_url":      "TEXT",
		"points":            "INTEGER",
		"labels":            "TEXT NOT NULL DEFAULT '[]'", // json array
		"linear_state":      "TEXT",
		"assignee":          "TEXT",
		"cycle_id":          "TEXT",
		"cycle_name":        "TEXT",
		"cycle_start":       "TEXT",
		"cycle_end":         "TEXT",
		"linear_project_id": "TEXT", // Linear project UUID — drives project→agent routing
		// linear_secondary marks a fan-out mirror (linear_project_map value is an
		// array of relay projects) that is NOT the write-back driver: only the
		// PRIMARY mirror (index 0 of the target list) pushes state/comment changes
		// back to Linear — see UpsertLinearMirror's Secondary field and the
		// pushStatusAsync / HandleComment / apiTaskComment gates. DEFAULT 0 so every
		// existing single-target mirror (and every native task) reads as primary —
		// back-compat, byte-identical write-back behavior pre-fan-out.
		"linear_secondary": "INTEGER NOT NULL DEFAULT 0",
		// Our own writes to Linear (d3e03000): when the last one was confirmed,
		// and whether the current status is still to be written there. DEFAULT 0:
		// nothing is written again for the rows of an older database.
		"linear_pushed_at": "TEXT",
		"linear_unpushed":  "INTEGER NOT NULL DEFAULT 0",
		// priority already exists on the base table.

		// --- Execution overlay (relay-owned, auto-stamped temporal trail) ---
		// dispatched_at / started_at / completed_at already exist — reused, not duplicated.
		// done_at is an explicit alias of completed_at (stamped together on → done).
		"claimed_by":      "TEXT",
		"claimed_at":      "TEXT",
		"blocked_periods": "TEXT NOT NULL DEFAULT '[]'", // json array of {start,end} (blocked_at[])
		"in_review_at":    "TEXT",
		"done_at":         "TEXT",
		// last_activity_at bumps on any agent activity (transition / comment /
		// progress note) so the stale-scanner measures idle-since-activity, not
		// idle-since-dispatch — a heads-down lead on a multi-hour build isn't stale.
		"last_activity_at": "TEXT",

		// --- Lease zone (T1) — atomic ownership. lease_holder is the agent that
		// currently owns the task; lease_expires_at is when the lease lapses
		// (claim/start/review by the holder sets now + lease TTL; complete/block/
		// cancel clear both). lease_heartbeat_at records the instant the lease was
		// last extended — the implicit heartbeat is any forward transition by the
		// holder, so heartbeat_at is that transition's timestamp (distinct from
		// expires_at = that timestamp + TTL). A dead holder's task is re-claimable
		// only once the lease has expired or the holder is deregistered/inactive.
		// Additive + nullable: an older fleet DB with no lease columns reads as
		// "unheld", so a newer binary and an old DB both boot.
		"lease_holder":       "TEXT",
		"lease_expires_at":   "TEXT",
		"lease_heartbeat_at": "TEXT",
		// lease_generation fences terminal writes (S3 0b980988): bumped on every
		// ownership grant (claim, reclaim, reassign with lease transfer), never
		// reset, so a replaced worker holding an older generation cannot publish.
		// NOT NULL DEFAULT 0: an old row reads as generation 0.
		"lease_generation": "INTEGER NOT NULL DEFAULT 0",

		// --- Git zone (review gate) — branch/worktree/target of the work,
		// set at review_task time so an external supervisor can merge it.
		"git_branch":   "TEXT",
		"git_worktree": "TEXT",
		"git_target":   "TEXT",

		// --- GitHub PR zone (PR-link, DEC-wraith-pr-linking-1) — the linked PR
		// this task tracks. Set via link_pr and synced from pull_request webhooks.
		// Additive + nullable: a task with no PR reads pr_* = null. pr_repo is
		// owner/name (a task's PR may live in any repo); pr_state is the last
		// observed open|merged|closed.
		"pr_url":    "TEXT",
		"pr_number": "INTEGER",
		"pr_state":  "TEXT",
		"pr_repo":   "TEXT",

		// --- Run zone (changeset-per-factory-run S1) — when this task is the
		// PARENT of a multi-agent run it doubles as the run container:
		// integration_branch is the run's shared branch (niwa-set), run_state is
		// the run lifecycle (open|gating|merging|merged|blocked|amputated). run =
		// parent + its subtasks; no separate runs table. Additive + nullable: a
		// non-run task reads run_* = null. A row with run_state set is a container
		// and is not claimable as work (ClaimTask/StartTask guard).
		"integration_branch": "TEXT",
		"run_state":          "TEXT",

		// --- Typed ticket zone (V-lifecycle) — goal / acceptance criteria / dod
		// stamped at dispatch. Additive with safe defaults so existing rows and
		// clients that never send a ticket keep working; enforcement is opt-in
		// per project (projects.require_typed_ticket), not on these columns.
		"goal":                "TEXT NOT NULL DEFAULT ''",
		"acceptance_criteria": "TEXT NOT NULL DEFAULT '[]'", // json array of testable items
		"dod":                 "TEXT NOT NULL DEFAULT ''",

		// verify_cmd is the OPTIONAL sibling of goal/acceptance_criteria/dod (task
		// 6c1c5167's follow-up, DEC-niwa-goal-validate-1): a daemon-run command the
		// niwa gate reviewer validates the ticket against. Nullable (not NOT NULL
		// DEFAULT '') — absence is a real, common, unenforced state, unlike the
		// other three which the enforced-project path can require. Deliberately
		// excluded from TypedTicket.Missing() (db/tasks.go): its absence must never
		// trigger a TypedTicketError, even on a project with require_typed_ticket.
		// The relay stores + serves it opaquely; agentd validates the command shape.
		"verify_cmd": "TEXT",

		// pending_since is the ACK clock (task c933b2f1): when the task last
		// entered 'pending'. Stamped = dispatched_at at dispatch and = now on every
		// transition INTO pending (promote from backlog, unblock, reset), so a task
		// promoted after weeks in backlog starts its ACK chain at rung 0 instead of
		// inheriting dispatched_at. Nullable; readers COALESCE to dispatched_at, so
		// rows written without it (linear mirror, old binaries) keep the old clock.
		// Kept OUT of taskColumns/scanTask, like trace_id.
		"pending_since": "TEXT",

		// --- Linear refusal marker (V-lifecycle) — anti-spam for the loud
		// non-conforming refusal. A Linear issue missing its typed ticket mirrors
		// as a REFUSED row (status 'refused', never dispatched); this stamps when
		// the one loud comment was posted, so neither the webhook nor any poll
		// cycle re-comments. Cleared when the issue becomes conforming, so a later
		// regression re-notifies exactly once. Nullable, additive.
		"refusal_notified_at": "TEXT",

		// stale_notified_at stamps the stale-held alert (task 887351ac): an
		// accepted / in-progress task silent past stale_task_age alerts its
		// dispatcher once per stale episode — re-armed by any later activity.
		// Kept out of taskColumns/scanTask (dedicated queries only).
		"stale_notified_at": "TEXT",

		// --- Correlation (trace_id v1) — the W3C-trace-id-shaped (32 lowercase
		// hex, crypto/rand) grouping key for one dispatch's causal chain: task ->
		// messages -> events -> gate. NULL = no trace. Deliberately kept OUT of
		// taskColumns/scanTask (see tasks.go DispatchTask/GetTask) — a dedicated
		// query populates it only where read, never a widened shared column list.
		"trace_id": "TEXT",
	})
	// Backfill the ACK clock for rows that predate pending_since (idempotent:
	// only NULLs are touched, and a second pass finds none).
	_, _ = conn.Exec(`UPDATE tasks SET pending_since = dispatched_at WHERE pending_since IS NULL`)
	// Migrate legacy reply_to_task -> parent_task_id
	_, _ = conn.Exec(`UPDATE tasks SET parent_task_id = reply_to_task WHERE reply_to_task IS NOT NULL AND parent_task_id IS NULL`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_tasks_board ON tasks(board_id)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_tasks_linear_issue ON tasks(linear_issue_id)`)
	// Index the Linear-key resolution fallback (ResolveTaskID) so a get_task on a
	// SYN-xxxx key is a single indexed lookup, not a table scan.
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_tasks_linear_key ON tasks(linear_key)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_tasks_cycle ON tasks(cycle_id)`)
	// R2 relay-perf: index the two periodic sweeper queries that were full-table
	// SCANs (EQP-confirmed). Partial index for ListStrandedPRTasks — scoped to the
	// PR-linked, non-archived candidate set, so it stays tiny (most tasks have no
	// PR) and the query's WHERE implies its partial predicate.
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_tasks_pr ON tasks(pr_state) WHERE pr_number IS NOT NULL AND archived_at IS NULL`)
	// Composite for GetUnackedTasks: SEARCH status='pending' then range dispatched_at.
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_tasks_status_dispatched ON tasks(status, dispatched_at)`)
	// Goals subsystem removed — drop the table and its stale index for existing DBs.
	_, _ = conn.Exec(`DROP INDEX IF EXISTS idx_tasks_goal`)
	_, _ = conn.Exec(`DROP TABLE IF EXISTS goals`)

	// Task progress notes (surfaced in web UI between claim and complete)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS task_progress_notes (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		task_id    TEXT NOT NULL,
		project    TEXT NOT NULL DEFAULT 'default',
		agent      TEXT NOT NULL,
		note       TEXT NOT NULL,
		created_at TEXT NOT NULL
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_task_progress_notes_task ON task_progress_notes(task_id, created_at)`)

	// Audit log — the "why" trail behind orchestrator/agent actions on the board.
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS audit_log (
		id            TEXT PRIMARY KEY,
		project       TEXT NOT NULL DEFAULT 'default',
		actor         TEXT NOT NULL,
		action        TEXT NOT NULL,
		resource_type TEXT NOT NULL DEFAULT 'task',
		resource_id   TEXT NOT NULL,
		summary       TEXT NOT NULL DEFAULT '',
		details       TEXT NOT NULL DEFAULT '',
		reason        TEXT NOT NULL DEFAULT '',
		created_at    TEXT NOT NULL
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_audit_resource ON audit_log(project, resource_id, created_at)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_audit_project ON audit_log(project, created_at)`)
	// Correlation (trace_id v1) — auto-derived in RecordAudit from the task's
	// trace_id when resource_type="task", never a required caller field.
	ensureColumns(conn, "audit_log", map[string]string{"trace_id": "TEXT"})

	// Linear connector sync log (capped audit trail of write-back outcomes).
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS linear_sync_log (
		id        INTEGER PRIMARY KEY AUTOINCREMENT,
		ts        TEXT NOT NULL,
		issue_id  TEXT NOT NULL DEFAULT '',
		action    TEXT NOT NULL DEFAULT '',
		outcome   TEXT NOT NULL DEFAULT '',
		detail    TEXT NOT NULL DEFAULT ''
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_linear_sync_log_ts ON linear_sync_log(id DESC)`)

	// Referential-integrity quarantine (Phase 0, task 536ecc40). A SIDE-TABLE (not
	// flag columns on tasks/agents) so the taskColumns↔scanTask / agentColumns↔
	// scanAgent lockstep is never touched and every ref class logs uniformly. It is
	// pure OBSERVABILITY: a row here records that some referencing row points at an
	// identity that does not resolve (or resolves to a dead one). NOTHING reads it to
	// change behavior in Phase 0 — the offending task/agent keeps its real status and
	// stays claimable/visible exactly as before. resolved_at stamps when a ref later
	// resolves (audit trail, never a delete). UNIQUE(table_name,row_id,ref_col,class)
	// makes the scan an idempotent upsert. See internal/db/integrity.go.
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS integrity_quarantine (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		table_name  TEXT NOT NULL,
		row_id      TEXT NOT NULL,
		ref_col     TEXT NOT NULL,
		ref_value   TEXT NOT NULL DEFAULT '',
		class       TEXT NOT NULL,
		project     TEXT NOT NULL DEFAULT '',
		detected_at TEXT NOT NULL,
		resolved_at TEXT,
		UNIQUE(table_name, row_id, ref_col, class)
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_integrity_open ON integrity_quarantine(class, resolved_at)`)
	// Narrow covering index for the 8 tasks-table classes of the referential scan
	// (refChecks, referential_integrity.go). Without it each class is a full SCAN
	// of tasks (wide rows: descriptions, ACs) — ~2.9k pages per class, ~24k pages
	// (~94MB) per 2-min scan on the live DB (task 33dab33d). Under host memory
	// pressure those pages are evicted between scans, so every scan re-read them
	// from disk: the 5-25s "integrity scan: took" lines, slowest class always the
	// first (orphan_dispatcher, cold cache). Partial on archived_at IS NULL (every
	// tasks class filters on it) and carrying archived_at + id so each class is a
	// COVERING index scan (~90 pages) that never touches the table. Plan pinned by
	// TestRefScan_TasksClassesUseCoveringIndex.
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_tasks_refscan ON tasks(
		project, status, dispatched_by, assigned_to, claimed_by, profile_slug,
		parent_task_id, board_id, archived_at, id) WHERE archived_at IS NULL`)

	// Exceptions + exception classes (design 220f4f3d). After integrity_quarantine:
	// the exception_occurrences view unions it in.
	migrateExceptions(conn)

	// Typed edges + readiness holds (design d523e74e). tasks.depends_on (dead
	// since ade0c39, 0 non-empty rows) is left in place: columns are never dropped.
	migrateOrgEdges(conn)
	// Parked tasks + founder gates (task d43d844e), on top of task_holds.
	migrateParking(conn)
	// 'deploying' merge sha per task (W8 D1).
	migrateDeploying(conn)
	// Tasks that drifted to the delegating service before N3 (03958111).
	repairDelegateHeldTasks(conn)
	// Busy-lane ACK digests (ruling wraith-park-ruling P6).
	migrateLaneDigests(conn)

	// knowledge_log + clock + compaction watermark (design af783f93). Starts empty:
	// no backfill (ruling af6e3a5f OQ3).
	migrateKnowledgeLog(conn)

	// Consumption snapshots (design 54e529d8): which memory versions each agent
	// was served. Side tables only. After knowledge_log: snapshots read its head rev.
	migrateConsumption(conn)

	// Knowledge coherence rollouts (design e731f3c9). After knowledge_log and
	// consumption: the cursor starts at the log head, holders come from heads.
	migrateCoherence(conn)

	// Gated contradiction detection (design 8d107daa). After knowledge_log,
	// consumption and coherence: its cursor starts at the log head, and the
	// retractions its T2 resolutions write have a consumer.
	migrateContradictions(conn)

	// Teams + Orgs
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS orgs (
		id          TEXT PRIMARY KEY,
		name        TEXT NOT NULL,
		slug        TEXT UNIQUE NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		created_at  TEXT NOT NULL
	)`)

	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS teams (
		id             TEXT PRIMARY KEY,
		name           TEXT NOT NULL,
		slug           TEXT NOT NULL,
		org_id         TEXT,
		project        TEXT NOT NULL DEFAULT 'default',
		description    TEXT NOT NULL DEFAULT '',
		type           TEXT NOT NULL DEFAULT 'regular',
		parent_team_id TEXT,
		created_at     TEXT NOT NULL
	)`)
	_, _ = conn.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_teams_project_slug ON teams(project, slug)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_teams_org ON teams(org_id)`)

	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS team_members (
		team_id    TEXT NOT NULL,
		agent_name TEXT NOT NULL,
		project    TEXT NOT NULL DEFAULT 'default',
		role       TEXT NOT NULL DEFAULT 'member',
		joined_at  TEXT NOT NULL,
		left_at    TEXT,
		PRIMARY KEY (team_id, agent_name)
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_team_members_agent ON team_members(agent_name, project)`)

	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS team_inbox (
		team_id    TEXT NOT NULL,
		message_id TEXT NOT NULL,
		created_at TEXT NOT NULL,
		PRIMARY KEY (team_id, message_id)
	)`)

	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS agent_notify_channels (
		agent_name TEXT NOT NULL,
		project    TEXT NOT NULL DEFAULT 'default',
		target     TEXT NOT NULL,
		PRIMARY KEY (agent_name, project, target)
	)`)

	// Boards
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS boards (
		id          TEXT PRIMARY KEY,
		project     TEXT NOT NULL DEFAULT 'default',
		name        TEXT NOT NULL,
		slug        TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		created_by  TEXT NOT NULL DEFAULT 'user',
		created_at  TEXT NOT NULL
	)`)
	_, _ = conn.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_boards_project_slug ON boards(project, slug)`)
	ensureColumns(conn, "boards", map[string]string{
		"archived_at": "TEXT",
	})

	// Vaults (per-project config)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS vaults (
		project     TEXT PRIMARY KEY,
		path        TEXT NOT NULL,
		created_at  TEXT NOT NULL
	)`)

	// Vault docs
	if err := migrateVault(conn); err != nil {
		return fmt.Errorf("migrate vault: %w", err)
	}

	// Token usage (telemetry) lives in the ATTACHed analytics DB, off the
	// coordination hot path — Backup()'s VACUUM INTO and the periodic checkpoint
	// then never churn its ~1.6M rows (R0 relay-perf split).
	if err := migrateTokenUsageToAnalytics(conn); err != nil {
		return fmt.Errorf("migrate token_usage to analytics: %w", err)
	}

	// Spawn children tracking
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS spawn_children (
		id          TEXT PRIMARY KEY,
		parent_agent TEXT NOT NULL,
		project     TEXT NOT NULL,
		profile     TEXT NOT NULL,
		pid         INTEGER,
		status      TEXT NOT NULL DEFAULT 'running',
		prompt      TEXT NOT NULL DEFAULT '',
		started_at  TEXT NOT NULL,
		finished_at TEXT,
		exit_code   INTEGER,
		error       TEXT DEFAULT ''
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_spawn_children_parent ON spawn_children(parent_agent, project)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_spawn_children_status ON spawn_children(status)`)
	ensureColumns(conn, "spawn_children", map[string]string{
		"stdout_tail": "TEXT NOT NULL DEFAULT ''",
		"stderr_tail": "TEXT NOT NULL DEFAULT ''",
	})

	// Schedules (cron jobs stored in DB)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS schedules (
		id          TEXT PRIMARY KEY,
		agent_name  TEXT NOT NULL,
		project     TEXT NOT NULL,
		name        TEXT NOT NULL,
		cron_expr   TEXT NOT NULL,
		prompt      TEXT NOT NULL DEFAULT '',
		ttl         TEXT NOT NULL DEFAULT '10m',
		enabled     INTEGER NOT NULL DEFAULT 1,
		created_at  TEXT NOT NULL,
		updated_at  TEXT NOT NULL
	)`)
	_, _ = conn.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_schedules_agent_name ON schedules(project, agent_name, name)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_schedules_project ON schedules(project)`)
	ensureColumns(conn, "schedules", map[string]string{
		"allowed_tools": "TEXT NOT NULL DEFAULT ''",
		"cycle":         "TEXT NOT NULL DEFAULT ''",
	})

	// Cycle history (execution metrics)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS cycle_history (
		id                    INTEGER PRIMARY KEY AUTOINCREMENT,
		agent_name            TEXT NOT NULL,
		project               TEXT NOT NULL,
		cycle_name            TEXT NOT NULL,
		duration_ms           INTEGER NOT NULL,
		success               INTEGER NOT NULL,
		exit_code             INTEGER NOT NULL DEFAULT 0,
		error                 TEXT DEFAULT '',
		input_tokens          INTEGER NOT NULL DEFAULT 0,
		output_tokens         INTEGER NOT NULL DEFAULT 0,
		cache_read_tokens     INTEGER NOT NULL DEFAULT 0,
		cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
		created_at            TEXT NOT NULL DEFAULT (datetime('now'))
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_cycle_history_agent ON cycle_history(agent_name, project)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_cycle_history_time ON cycle_history(created_at)`)

	// Triggers (event-driven spawn rules)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS triggers (
		id           TEXT PRIMARY KEY,
		project      TEXT NOT NULL,
		event        TEXT NOT NULL,
		match_rules  TEXT NOT NULL DEFAULT '{}',
		profile_slug TEXT NOT NULL,
		cycle        TEXT NOT NULL,
		max_duration TEXT NOT NULL DEFAULT '10m',
		enabled      INTEGER NOT NULL DEFAULT 1,
		created_at   TEXT NOT NULL DEFAULT (datetime('now')),
		updated_at   TEXT NOT NULL DEFAULT (datetime('now'))
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_triggers_project_event ON triggers(project, event)`)
	ensureColumns(conn, "triggers", map[string]string{
		"cooldown_seconds": "INTEGER DEFAULT 60",
		"last_fired_at":    "TEXT",
	})

	// Trigger history (event-driven spawn audit log)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS trigger_history (
		id         TEXT PRIMARY KEY,
		trigger_id TEXT NOT NULL,
		project    TEXT NOT NULL,
		event      TEXT NOT NULL,
		child_id   TEXT,
		error      TEXT,
		fired_at   TEXT NOT NULL
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_trigger_history_project ON trigger_history(project, fired_at)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_trigger_history_trigger ON trigger_history(trigger_id)`)

	// Poll triggers (external URL monitoring)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS poll_triggers (
		id               TEXT PRIMARY KEY,
		project          TEXT NOT NULL,
		name             TEXT NOT NULL,
		url              TEXT NOT NULL,
		headers          TEXT DEFAULT '{}',
		condition_path   TEXT NOT NULL,
		condition_op     TEXT NOT NULL,
		condition_value  TEXT NOT NULL,
		poll_interval    TEXT NOT NULL,
		fire_event       TEXT NOT NULL,
		fire_meta        TEXT DEFAULT '{}',
		enabled          INTEGER DEFAULT 1,
		last_polled_at   TEXT,
		last_result      TEXT,
		last_matched     INTEGER DEFAULT 0,
		cooldown_seconds INTEGER DEFAULT 300,
		created_at       TEXT NOT NULL,
		UNIQUE(project, name)
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_poll_triggers_project ON poll_triggers(project)`)

	// Skill registry
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS skills (
		id          TEXT PRIMARY KEY,
		project     TEXT NOT NULL,
		name        TEXT NOT NULL,
		description TEXT DEFAULT '',
		tags        TEXT DEFAULT '[]',
		created_at  TEXT NOT NULL,
		UNIQUE(project, name)
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_skills_project ON skills(project)`)

	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS profile_skills (
		profile_id  TEXT NOT NULL,
		skill_id    TEXT NOT NULL,
		proficiency TEXT DEFAULT 'capable',
		PRIMARY KEY (profile_id, skill_id),
		FOREIGN KEY (profile_id) REFERENCES profiles(id) ON DELETE CASCADE,
		FOREIGN KEY (skill_id) REFERENCES skills(id) ON DELETE CASCADE
	)`)

	// Elevated privileges (temporary privilege escalation)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS elevated_privileges (
		id            TEXT PRIMARY KEY,
		project       TEXT NOT NULL,
		agent_name    TEXT NOT NULL,
		elevated_role TEXT NOT NULL,
		granted_by    TEXT NOT NULL,
		reason        TEXT DEFAULT '',
		expires_at    TEXT NOT NULL,
		revoked_at    TEXT,
		created_at    TEXT NOT NULL
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_elevated_project_agent ON elevated_privileges(project, agent_name)`)

	// Agent quotas (per-agent rate limits)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS agent_quotas (
		project              TEXT NOT NULL,
		agent_name           TEXT NOT NULL,
		max_tokens_per_day   INTEGER DEFAULT 0,
		max_messages_per_hour INTEGER DEFAULT 0,
		max_tasks_per_hour   INTEGER DEFAULT 0,
		max_spawns_per_hour  INTEGER DEFAULT 0,
		created_at           TEXT NOT NULL,
		updated_at           TEXT NOT NULL,
		PRIMARY KEY (project, agent_name)
	)`)

	// Workflows (visual DAG definitions)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS workflows (
		id          TEXT PRIMARY KEY,
		project     TEXT NOT NULL,
		name        TEXT NOT NULL,
		description TEXT DEFAULT '',
		nodes       TEXT NOT NULL DEFAULT '[]',
		edges       TEXT NOT NULL DEFAULT '[]',
		enabled     INTEGER DEFAULT 1,
		created_at  TEXT NOT NULL DEFAULT (datetime('now')),
		updated_at  TEXT NOT NULL DEFAULT (datetime('now'))
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_workflows_project ON workflows(project)`)

	// Workflow runs (execution log)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS workflow_runs (
		id            TEXT PRIMARY KEY,
		workflow_id   TEXT NOT NULL,
		project       TEXT NOT NULL,
		trigger_event TEXT,
		trigger_meta  TEXT DEFAULT '{}',
		status        TEXT DEFAULT 'running',
		started_at    TEXT NOT NULL DEFAULT (datetime('now')),
		finished_at   TEXT,
		error         TEXT
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_workflow_runs_workflow ON workflow_runs(workflow_id)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_workflow_runs_project ON workflow_runs(project, started_at)`)

	// Workflow node runs (per-node execution within a run)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS workflow_node_runs (
		id          TEXT PRIMARY KEY,
		run_id      TEXT NOT NULL,
		node_id     TEXT NOT NULL,
		node_type   TEXT NOT NULL,
		status      TEXT DEFAULT 'pending',
		input       TEXT DEFAULT '{}',
		output      TEXT DEFAULT '{}',
		started_at  TEXT,
		finished_at TEXT,
		error       TEXT
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_workflow_node_runs_run ON workflow_node_runs(run_id)`)

	// Custom events (user-defined event types with meta field schemas)
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS custom_events (
		id          TEXT PRIMARY KEY,
		project     TEXT NOT NULL,
		name        TEXT NOT NULL,
		description TEXT DEFAULT '',
		meta_fields TEXT DEFAULT '[]',
		icon        TEXT DEFAULT '',
		created_at  TEXT NOT NULL DEFAULT (datetime('now')),
		UNIQUE(project, name)
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_custom_events_project ON custom_events(project)`)

	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS cycles (
		id            TEXT PRIMARY KEY,
		project       TEXT NOT NULL,
		name          TEXT NOT NULL,
		prompt        TEXT NOT NULL DEFAULT '',
		ttl           INTEGER NOT NULL DEFAULT 10,
		created_at    TEXT NOT NULL DEFAULT (datetime('now')),
		updated_at    TEXT NOT NULL DEFAULT (datetime('now')),
		UNIQUE(project, name)
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_cycles_project ON cycles(project)`)

	// Notification rules: configurable event→action→target rules engine.
	// match/opts are JSON blobs. Human-authored via the web UI (no MCP tools).
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS notification_rules (
		id          TEXT PRIMARY KEY,
		project     TEXT NOT NULL DEFAULT 'default',
		name        TEXT NOT NULL,
		enabled     INTEGER NOT NULL DEFAULT 1,
		event       TEXT NOT NULL,
		match_json  TEXT NOT NULL DEFAULT '{}',
		action      TEXT NOT NULL,
		target      TEXT NOT NULL DEFAULT '',
		opts_json   TEXT NOT NULL DEFAULT '{}',
		created_at  TEXT NOT NULL,
		updated_at  TEXT NOT NULL
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_notification_rules_event ON notification_rules(project, event, enabled)`)

	// Notification deliveries: capped delivery log for debugging launcher wiring.
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS notification_deliveries (
		id          TEXT PRIMARY KEY,
		project     TEXT NOT NULL DEFAULT 'default',
		rule_id     TEXT NOT NULL,
		rule_name   TEXT NOT NULL DEFAULT '',
		event       TEXT NOT NULL,
		action      TEXT NOT NULL DEFAULT '',
		target      TEXT NOT NULL DEFAULT '',
		outcome     TEXT NOT NULL DEFAULT '',
		status_code INTEGER NOT NULL DEFAULT 0,
		error       TEXT NOT NULL DEFAULT '',
		payload     TEXT NOT NULL DEFAULT '',
		created_at  TEXT NOT NULL
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_notification_deliveries_created ON notification_deliveries(created_at)`)

	// events — the durable outbox + replay log for the event bus (TSU-52). Every
	// semantic event is persisted here; delivery_id is the idempotency key
	// (UNIQUE) so an at-least-once source — e.g. a retried GitHub webhook — is
	// deduped via INSERT OR IGNORE. delivered_at/attempts/last_error are owned by
	// the sweeper (slice-B): NULL delivered_at = not yet processed.
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS events (
		id           TEXT PRIMARY KEY,
		delivery_id  TEXT NOT NULL UNIQUE,
		project      TEXT NOT NULL DEFAULT 'default',
		event_type   TEXT NOT NULL,
		agent        TEXT NOT NULL DEFAULT '',
		payload      TEXT NOT NULL DEFAULT '{}',
		created_at   TEXT NOT NULL,
		delivered_at TEXT,
		attempts     INTEGER NOT NULL DEFAULT 0,
		last_error   TEXT NOT NULL DEFAULT ''
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_events_undelivered ON events(delivered_at) WHERE delivered_at IS NULL`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_events_created ON events(id DESC)`)

	// Backfill last_activity_at for rows that predate the column: seed it from the
	// best existing timestamp so the stale-scanner has a baseline (idempotent —
	// only fills NULLs).
	_, _ = conn.Exec(`UPDATE tasks SET last_activity_at = COALESCE(started_at, accepted_at, dispatched_at)
	                  WHERE last_activity_at IS NULL`)

	// Lowercase all agent names for case-insensitive matching
	migrateLowercaseAgentNames(conn)

	// Canonicalize project names everywhere (lockstep with the handlers'
	// NormalizeProject) so an upgrade doesn't split existing namespaces.
	migrateNormalizeProjects(conn)

	// Purge the retired 'default' catch-all project and its data — ONE-SHOT,
	// guarded by a settings marker. Must NOT run on every boot: 'default' is not
	// a reserved storage key, and REST/DB paths that have not yet been migrated
	// off their own = "default" fallback can still write rows there at runtime;
	// an every-boot purge would silently delete such live data on the next
	// restart. Runs once on upgrade (after normalization folds any 'Default'
	// spellings), cleaning the legacy catch-all, then never again.
	var purgedDefault string
	_ = conn.QueryRow("SELECT value FROM settings WHERE key = 'purge_default_project'").Scan(&purgedDefault)
	if purgedDefault == "" {
		migratePurgeDefaultProject(conn)
		_, _ = conn.Exec("INSERT INTO settings (key, value) VALUES ('purge_default_project', 'done') ON CONFLICT(key) DO UPDATE SET value = 'done'")
	}

	// One-shot backfill of task.profile_slug stale rows (T3), guarded by a
	// settings marker so it runs once on the upgrade boot (when the agents that
	// own the tasks are present) and never again — the live recompute in
	// ReassignTask keeps rows correct thereafter. Idempotent regardless.
	var backfilledSlugs string
	_ = conn.QueryRow("SELECT value FROM settings WHERE key = 'backfill_task_profile_slug'").Scan(&backfilledSlugs)
	if backfilledSlugs == "" {
		if n, err := backfillTaskProfileSlugs(conn); err == nil && n > 0 {
			log.Printf("migrate: backfilled profile_slug on %d reassigned task(s) from current assignee (T3)", n)
		}
		_, _ = conn.Exec("INSERT INTO settings (key, value) VALUES ('backfill_task_profile_slug', 'done') ON CONFLICT(key) DO UPDATE SET value = 'done'")
	}

	// One-shot backfill of mis-boarded active tasks onto their product board —
	// see board_routing.go. Runs once (settings-marker guarded); new dispatches
	// self-route going forward via DispatchTask.
	runProductBoardRoutingBackfill(conn)

	// One-shot repair + report of short (dangling) parent_task_id values that
	// dispatch_task stored verbatim before task 98be27bb — see
	// short_parent_backfill.go. New dispatches resolve the prefix up front.
	runShortParentBackfill(conn)

	// Promote relay-written metadata.task_id into messages.task_id on historical
	// rows (DEC-wraith-linkage-1). Touches only NULL rows, so every later boot is
	// a no-op; new rows are linked at insert by deriveTaskID.
	if n, err := backfillMessageTaskIDs(conn); err != nil {
		log.Printf("migrate: message task_id backfill skipped (non-fatal): %v", err)
	} else if n > 0 {
		log.Printf("migrate: backfilled task_id on %d message(s) from metadata (DEC-wraith-linkage-1)", n)
	}

	// Referential-integrity scan (Phase 0, task 536ecc40): detect + log + quarantine
	// dangling identity references. Read-mostly (writes only the quarantine
	// side-table), idempotent, NO behavior change — the offending rows are untouched.
	// Runs on every boot (fast, bounded) so a fresh upgrade immediately surfaces the
	// existing orphans/limbo; the periodic sweep (StartCleanup) keeps it current.
	if counts, err := runReferentialScan(conn); err != nil {
		log.Printf("integrity: startup referential scan error: %v", err)
	} else {
		logReferentialCounts("startup", counts)
	}

	return nil
}

// backfillProjects creates project entries for any existing agents that don't have a project row yet.
func backfillProjects(conn *sql.DB) {
	planetPool := []string{
		"barren/1", "barren/2", "barren/3", "barren/4",
		"desert/1", "desert/2",
		"forest/1", "forest/2",
		"gas_giant/1", "gas_giant/2", "gas_giant/3", "gas_giant/4",
		"ice/1",
		"lava/1", "lava/2", "lava/3",
		"ocean/1",
		"terran/1", "terran/2",
		"tundra/1", "tundra/2",
	}

	rows, err := conn.Query("SELECT DISTINCT project FROM agents WHERE project NOT IN (SELECT name FROM projects)")
	if err != nil {
		return
	}
	defer func() { _ = rows.Close() }()

	var projects []string
	for rows.Next() {
		var p string
		_ = rows.Scan(&p)
		projects = append(projects, p)
	}

	for _, p := range projects {
		h := 0
		for _, c := range p {
			h = ((h << 5) - h + int(c))
		}
		if h < 0 {
			h = -h
		}
		planet := planetPool[h%len(planetPool)]
		_, _ = conn.Exec("INSERT OR IGNORE INTO projects (name, planet_type, created_at) VALUES (?, ?, datetime('now'))", p, planet)
	}
}

// migrateTokenUsageToAnalytics creates the token_usage schema (and the daily
// rollup) in the ATTACHed analytics DB and, if a legacy token_usage table still
// lives in the main (coordination) DB, copies its rows across, drops it, and
// VACUUMs the coordination DB once to reclaim the freed pages. Non-destructive
// (rows are copied before the drop) and idempotent (safe to run every boot: once
// the legacy table is gone the backfill branch is skipped). conn is the writer,
// which has the analytics DB attached read-write.
// backfillMessageTaskIDs applies deriveTaskID's metadata rule to historical
// rows: a non-empty text metadata.task_id that resolves to a task in the same
// project. Only rows with task_id IS NULL are updated, so a rerun changes nothing.
func backfillMessageTaskIDs(conn *sql.DB) (int64, error) {
	res, err := conn.Exec(`UPDATE messages SET task_id = json_extract(metadata, '$.task_id')
		WHERE task_id IS NULL AND json_valid(metadata)
		  AND json_type(metadata, '$.task_id') = 'text' AND json_extract(metadata, '$.task_id') <> ''
		  AND EXISTS (SELECT 1 FROM tasks t WHERE t.id = json_extract(messages.metadata, '$.task_id') AND t.project = messages.project)`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func migrateTokenUsageToAnalytics(conn *sql.DB) error {
	// Analytics in its own WAL so telemetry writes never contend on the coord DB.
	_, _ = conn.Exec("PRAGMA analytics.journal_mode=WAL")

	if _, err := conn.Exec(`CREATE TABLE IF NOT EXISTS analytics.token_usage (
		id                    INTEGER PRIMARY KEY AUTOINCREMENT,
		project               TEXT NOT NULL DEFAULT 'default',
		agent                 TEXT NOT NULL DEFAULT '',
		tool                  TEXT NOT NULL DEFAULT '',
		bytes                 INTEGER NOT NULL DEFAULT 0,
		input_tokens          INTEGER NOT NULL DEFAULT 0,
		output_tokens         INTEGER NOT NULL DEFAULT 0,
		cache_read_tokens     INTEGER NOT NULL DEFAULT 0,
		cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
		model                 TEXT NOT NULL DEFAULT '',
		created_at            TEXT NOT NULL
	)`); err != nil {
		return err
	}
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS analytics.idx_token_usage_project_time ON token_usage(project, created_at)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS analytics.idx_token_usage_agent_time ON token_usage(project, agent, created_at)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS analytics.idx_token_usage_created ON token_usage(created_at)`)

	// Daily rollup for dashboard aggregates: per-day/project/agent/model sums so
	// the raw table can be pruned to a short window without losing history and the
	// wide-window dashboard reads stop scanning ~1.6M raw rows.
	if _, err := conn.Exec(`CREATE TABLE IF NOT EXISTS analytics.token_usage_daily (
		day        TEXT NOT NULL,
		project    TEXT NOT NULL,
		agent      TEXT NOT NULL,
		model      TEXT NOT NULL DEFAULT '',
		bytes      INTEGER NOT NULL DEFAULT 0,
		tokens     INTEGER NOT NULL DEFAULT 0,
		call_count INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (day, project, agent, model)
	)`); err != nil {
		return err
	}

	// One-time backfill: if the legacy table still sits in the coordination DB,
	// move its rows into analytics, drop it, and reclaim the pages. sqlite_master
	// (unqualified) is the main DB's; after the drop this branch is a no-op.
	//
	// Idempotent + partial-retry safe: this is NOT one atomic step — the copy,
	// the DROP, and the VACUUM run as separate statements (VACUUM cannot run in a
	// transaction), so a crash between the copy and the drop leaves the legacy
	// table in place and analytics already holding some/all of its ids. On the
	// next boot a plain INSERT would then re-copy those ids and hit the analytics
	// PK: `UNIQUE constraint failed: token_usage.id`. That surfaced as a fatal
	// migration error, aborting init and crash-looping the relay on upgrade
	// (synx-prod prod, 2026-09-01, ~34 restarts, recovered only by a data-losing
	// DB reset). The backfill must therefore NEVER abort init: INSERT OR IGNORE
	// makes the copy conflict-tolerant, the drop is gated on every legacy id
	// already being present in analytics (so a genuinely id-conflicting legacy
	// row is kept, not lost), and any error here degrades to a logged skip.
	var legacy int
	_ = conn.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='token_usage'`).Scan(&legacy)
	if legacy > 0 {
		// Guarantee the legacy table has the real-count columns before copying —
		// a DB that predates them would otherwise fail the column-listed INSERT.
		ensureColumns(conn, "token_usage", map[string]string{
			"input_tokens":          "INTEGER NOT NULL DEFAULT 0",
			"output_tokens":         "INTEGER NOT NULL DEFAULT 0",
			"cache_read_tokens":     "INTEGER NOT NULL DEFAULT 0",
			"cache_creation_tokens": "INTEGER NOT NULL DEFAULT 0",
			"model":                 "TEXT NOT NULL DEFAULT ''",
		})
		// OR IGNORE: skip any id already migrated (partial prior run or duplicate),
		// so the copy can never violate the analytics PK and never aborts init.
		if _, err := conn.Exec(`INSERT OR IGNORE INTO analytics.token_usage
			(id, project, agent, tool, bytes, input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens, model, created_at)
			SELECT id, project, agent, tool, bytes, input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens, model, created_at
			FROM main.token_usage`); err != nil {
			log.Printf("[db] token_usage backfill copy skipped (non-fatal): %v", err)
			return nil
		}
		// Only drop the legacy table once EVERY legacy row is present in analytics
		// with IDENTICAL content. Matching on id alone is not enough: if OR IGNORE
		// skipped a legacy id because analytics already holds a DIFFERENT row under
		// that id (e.g. a legacy DB restored over a live-grown analytics), dropping
		// would lose the legacy row. Full-column match guarantees zero data loss —
		// otherwise keep the legacy table, log, and let a later boot reconcile.
		var unmigrated int
		_ = conn.QueryRow(`SELECT COUNT(*) FROM main.token_usage m
			WHERE NOT EXISTS (
				SELECT 1 FROM analytics.token_usage a
				WHERE a.id = m.id
					AND a.project = m.project AND a.agent = m.agent AND a.tool = m.tool
					AND a.bytes = m.bytes AND a.input_tokens = m.input_tokens
					AND a.output_tokens = m.output_tokens
					AND a.cache_read_tokens = m.cache_read_tokens
					AND a.cache_creation_tokens = m.cache_creation_tokens
					AND a.model = m.model AND a.created_at = m.created_at
			)`).Scan(&unmigrated)
		if unmigrated > 0 {
			log.Printf("[db] token_usage backfill: %d legacy row(s) conflict with existing analytics ids; keeping legacy table (non-fatal, retry next boot)", unmigrated)
			return nil
		}
		if _, err := conn.Exec(`DROP TABLE main.token_usage`); err != nil {
			log.Printf("[db] token_usage backfill: drop legacy table skipped (non-fatal): %v", err)
			return nil
		}
		// Reclaim the freed pages so the coordination DB actually shrinks (402->~85MB).
		if _, err := conn.Exec(`VACUUM main`); err != nil {
			log.Printf("[db] token_usage backfill: vacuum skipped (non-fatal): %v", err)
			return nil
		}
		log.Printf("[db] moved token_usage to analytics DB and reclaimed the coordination DB")
	}
	return nil
}

// migrateVault creates the vault_docs table, FTS5 virtual table, and sync triggers.
func migrateVault(conn *sql.DB) error {
	_, _ = conn.Exec(`CREATE TABLE IF NOT EXISTS vault_docs (
		path       TEXT NOT NULL,
		project    TEXT NOT NULL,
		title      TEXT NOT NULL DEFAULT '',
		owner      TEXT NOT NULL DEFAULT '',
		status     TEXT NOT NULL DEFAULT '',
		tags       TEXT NOT NULL DEFAULT '[]',
		content    TEXT NOT NULL DEFAULT '',
		size_bytes INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL,
		indexed_at TEXT NOT NULL,
		PRIMARY KEY (path, project)
	)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_vault_docs_project ON vault_docs(project)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_vault_docs_tags ON vault_docs(project, tags)`)

	if _, err := conn.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS vault_docs_fts USING fts5(
		path, title, tags, content,
		content=vault_docs,
		content_rowid=rowid
	)`); err != nil {
		fmt.Fprintf(os.Stderr, "warning: vault FTS5 not available: %v\n", err)
		return nil
	}

	_, _ = conn.Exec(`CREATE TRIGGER IF NOT EXISTS vault_docs_ai AFTER INSERT ON vault_docs BEGIN
		INSERT INTO vault_docs_fts(rowid, path, title, tags, content)
		VALUES (new.rowid, new.path, new.title, new.tags, new.content);
	END`)

	_, _ = conn.Exec(`CREATE TRIGGER IF NOT EXISTS vault_docs_ad AFTER DELETE ON vault_docs BEGIN
		INSERT INTO vault_docs_fts(vault_docs_fts, rowid, path, title, tags, content)
		VALUES ('delete', old.rowid, old.path, old.title, old.tags, old.content);
	END`)

	_, _ = conn.Exec(`CREATE TRIGGER IF NOT EXISTS vault_docs_au AFTER UPDATE ON vault_docs BEGIN
		INSERT INTO vault_docs_fts(vault_docs_fts, rowid, path, title, tags, content)
		VALUES ('delete', old.rowid, old.path, old.title, old.tags, old.content);
		INSERT INTO vault_docs_fts(rowid, path, title, tags, content)
		VALUES (new.rowid, new.path, new.title, new.tags, new.content);
	END`)

	return nil
}

// migrateDropGlobalUnique removes the old UNIQUE constraint on agents.name
// that was created in early versions. Only runs if the constraint still exists.
func migrateDropGlobalUnique(conn *sql.DB) {
	// Check if the old UNIQUE(name) autoindex exists (sqlite_autoindex_agents_2).
	// Note: sqlite_autoindex_agents_1 is the PRIMARY KEY, not the UNIQUE(name).
	var count int
	err := conn.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='sqlite_autoindex_agents_2'`).Scan(&count)
	if err != nil || count == 0 {
		return // no old constraint, nothing to do
	}

	// Rebuild the table without the inline UNIQUE on name.
	tx, err := conn.Begin()
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	stmts := []string{
		`CREATE TABLE agents_new (
			id              TEXT PRIMARY KEY,
			name            TEXT NOT NULL,
			role            TEXT NOT NULL DEFAULT '',
			description     TEXT NOT NULL DEFAULT '',
			registered_at   TEXT NOT NULL,
			last_seen       TEXT NOT NULL,
			project         TEXT NOT NULL DEFAULT 'default',
			reports_to      TEXT,
			profile_slug    TEXT,
			status          TEXT NOT NULL DEFAULT 'active',
			deactivated_at  TEXT,
			is_executive    INTEGER NOT NULL DEFAULT 0,
			session_id      TEXT
		)`,
		`INSERT INTO agents_new SELECT id, name, role, description, registered_at, last_seen, project, reports_to, NULL, 'active', NULL, 0, NULL FROM agents`,
		`DROP TABLE agents`,
		`ALTER TABLE agents_new RENAME TO agents`,
		`CREATE INDEX IF NOT EXISTS idx_agents_project ON agents(project)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_agents_project_name ON agents(project, name)`,
	}

	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return
		}
	}

	_ = tx.Commit()
}

// migrateMemories creates the memories table, FTS5 virtual table, and sync triggers.
func migrateMemories(conn *sql.DB) error {
	// Main table
	if _, err := conn.Exec(`
	CREATE TABLE IF NOT EXISTS memories (
		id            TEXT PRIMARY KEY,
		key           TEXT NOT NULL,
		value         TEXT NOT NULL,
		tags          TEXT NOT NULL DEFAULT '[]',
		scope         TEXT NOT NULL,
		project       TEXT NOT NULL DEFAULT 'default',
		agent_name    TEXT NOT NULL,
		confidence    TEXT NOT NULL DEFAULT 'stated',
		version       INTEGER NOT NULL DEFAULT 1,
		supersedes    TEXT,
		conflict_with TEXT,
		created_at    TEXT NOT NULL,
		updated_at    TEXT NOT NULL,
		archived_at   TEXT,
		archived_by   TEXT,
		layer         TEXT NOT NULL DEFAULT 'behavior',
		valid_from    TEXT,
		valid_until   TEXT,
		status        TEXT NOT NULL DEFAULT 'live',
		archived_reason TEXT
	)`); err != nil {
		return fmt.Errorf("create memories table: %w", err)
	}

	// Layer column migration for existing DBs (idempotent).
	_, _ = conn.Exec(`ALTER TABLE memories ADD COLUMN layer TEXT NOT NULL DEFAULT 'behavior'`)

	// T5 temporal-validity columns for existing DBs (idempotent; ALTER errors if
	// the column already exists and is ignored). Additive only — no destructive
	// ALTER, so an older binary reading a migrated DB is unaffected (it never
	// selects these) and a newer binary always runs this before any query.
	_, _ = conn.Exec(`ALTER TABLE memories ADD COLUMN valid_from TEXT`)
	_, _ = conn.Exec(`ALTER TABLE memories ADD COLUMN valid_until TEXT`)
	_, _ = conn.Exec(`ALTER TABLE memories ADD COLUMN status TEXT NOT NULL DEFAULT 'live'`)
	_, _ = conn.Exec(`ALTER TABLE memories ADD COLUMN archived_reason TEXT`)
	// Backfill: valid_from = created_at, status = live (default already), and
	// mark already-archived rows status='archived' so the effective status is
	// consistent with the archived_at tombstone.
	_, _ = conn.Exec(`UPDATE memories SET valid_from = created_at WHERE valid_from IS NULL`)
	_, _ = conn.Exec(`UPDATE memories SET status = 'archived' WHERE archived_at IS NOT NULL AND status = 'live'`)

	// Indexes (all idempotent)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_memories_key_scope ON memories(project, scope, key) WHERE archived_at IS NULL`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_memories_agent ON memories(agent_name)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_memories_tags ON memories(project, scope)`)
	_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_memories_updated ON memories(updated_at DESC)`)

	// FTS5 virtual table for full-text search.
	// Requires building with -tags "fts5" for github.com/mattn/go-sqlite3.
	if _, err := conn.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
		key, value, tags,
		content=memories,
		content_rowid=rowid
	)`); err != nil {
		fmt.Fprintf(os.Stderr, "warning: FTS5 not available (build with -tags \"fts5\"): %v\n", err)
		return nil // non-fatal: memory CRUD works, search degrades
	}

	// Triggers to keep FTS in sync
	_, _ = conn.Exec(`CREATE TRIGGER IF NOT EXISTS memories_ai AFTER INSERT ON memories BEGIN
		INSERT INTO memories_fts(rowid, key, value, tags)
		VALUES (new.rowid, new.key, new.value, new.tags);
	END`)

	_, _ = conn.Exec(`CREATE TRIGGER IF NOT EXISTS memories_ad AFTER DELETE ON memories BEGIN
		INSERT INTO memories_fts(memories_fts, rowid, key, value, tags)
		VALUES ('delete', old.rowid, old.key, old.value, old.tags);
	END`)

	_, _ = conn.Exec(`CREATE TRIGGER IF NOT EXISTS memories_au AFTER UPDATE ON memories BEGIN
		INSERT INTO memories_fts(memories_fts, rowid, key, value, tags)
		VALUES ('delete', old.rowid, old.key, old.value, old.tags);
		INSERT INTO memories_fts(rowid, key, value, tags)
		VALUES (new.rowid, new.key, new.value, new.tags);
	END`)

	return nil
}

// migrateLowercaseAgentNames normalizes all agent name fields to lowercase
// for case-insensitive matching. Idempotent — skips rows already lowercase.
// If duplicate agent names would result (e.g. "Bot-A" and "bot-a" in same project),
// the migration is skipped entirely and a warning is logged.
func migrateLowercaseAgentNames(conn *sql.DB) {
	// Check for duplicates that would violate UNIQUE(project, name)
	var dupes int
	_ = conn.QueryRow(`SELECT COUNT(*) FROM (
		SELECT project, LOWER(name) FROM agents GROUP BY project, LOWER(name) HAVING COUNT(*) > 1
	)`).Scan(&dupes)
	if dupes > 0 {
		log.Printf("warning: skipping agent name lowercase migration — %d duplicate name(s) found (differing only in case). Resolve manually.", dupes)
		return
	}

	tx, err := conn.Begin()
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	stmts := []string{
		"UPDATE agents SET name = LOWER(name) WHERE name != LOWER(name)",
		"UPDATE agents SET reports_to = LOWER(reports_to) WHERE reports_to IS NOT NULL AND reports_to != LOWER(reports_to)",
		"UPDATE messages SET from_agent = LOWER(from_agent) WHERE from_agent != LOWER(from_agent)",
		"UPDATE messages SET to_agent = LOWER(to_agent) WHERE to_agent != LOWER(to_agent)",
		"UPDATE tasks SET assigned_to = LOWER(assigned_to) WHERE assigned_to IS NOT NULL AND assigned_to != LOWER(assigned_to)",
		"UPDATE tasks SET dispatched_by = LOWER(dispatched_by) WHERE dispatched_by != LOWER(dispatched_by)",
		"UPDATE conversations SET created_by = LOWER(created_by) WHERE created_by != LOWER(created_by)",
		"UPDATE conversation_members SET agent_name = LOWER(agent_name) WHERE agent_name != LOWER(agent_name)",
		"UPDATE memories SET agent_name = LOWER(agent_name) WHERE agent_name != LOWER(agent_name)",
		"UPDATE team_members SET agent_name = LOWER(agent_name) WHERE agent_name != LOWER(agent_name)",
		"UPDATE agent_notify_channels SET agent_name = LOWER(agent_name) WHERE agent_name != LOWER(agent_name)",
		"UPDATE message_reads SET agent_name = LOWER(agent_name) WHERE agent_name != LOWER(agent_name)",
		"UPDATE boards SET created_by = LOWER(created_by) WHERE created_by != LOWER(created_by)",
	}

	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return
		}
	}

	_ = tx.Commit()
}
