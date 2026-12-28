package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"agent-relay/internal/models"

	"github.com/google/uuid"
)

// LinearMirrorSeed carries the full Linear zone for a mirror upsert keyed by
// linear_issue_id. It extends LinearTaskSeed with the issue id and the resolved
// parent task id (relay UUID of the parent issue's mirror row, if known). The
// connector resolves the relay row by linear_issue_id before writing so the
// stable relay task id is preserved across updates.
type LinearMirrorSeed struct {
	Project         string
	LinearIssueID   string // Linear issue UUID — the mirror key
	LinearKey       *string
	ProfileSlug     string // routing lane (the resolved lead), from the issue's dispatch target; "" leaves it unset
	Title           string
	Description     string
	Priority        string
	Status          string // coarse relay status mapped from the Linear state type
	ExternalURL     *string
	Points          *int
	Labels          string // json array; defaults to "[]"
	LinearState     *string
	Assignee        *string
	LinearProjectID *string // Linear project UUID — persisted; drives project→agent routing
	CycleID         *string
	CycleName       *string
	CycleStart      *string
	CycleEnd        *string
	ParentTaskID    *string // relay task id of the parent issue's mirror row

	// Secondary marks this seed as a NON-primary fan-out mirror (linear_project_map
	// routed the issue to several relay projects; this one isn't index 0 of the
	// list). false (the zero value) means primary — every existing single-target
	// caller leaves this unset and keeps driving Linear write-back exactly as
	// before. Only the primary mirror's task row pushes state/comment changes
	// back to Linear (see internal/relay pushStatusAsync / HandleComment /
	// apiTaskComment, gated on !task.LinearSecondary).
	Secondary bool

	// Typed ticket (V-lifecycle) parsed from the issue description, so a
	// Linear-born task carries the same goal/acceptance/dod a relay dispatch
	// does and the review gate can verdict it per requirement.
	Goal               string
	AcceptanceCriteria string // json array; defaults to "[]"
	Dod                string

	// ReadAt is when the read of the issue began (a poll) or the webhook was
	// sent. Zero: now.
	ReadAt time.Time
}

// GetTaskByLinearIssueID returns the mirror row for a Linear issue id, or
// (nil, nil) when none exists yet.
func (d *DB) GetTaskByLinearIssueID(project, linearIssueID string) (*models.Task, error) {
	if linearIssueID == "" {
		return nil, nil
	}
	row := d.ro().QueryRow(
		"SELECT "+taskColumns+" FROM tasks WHERE linear_issue_id = ? AND project = ?",
		linearIssueID, project,
	)
	t, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get task by linear issue id: %w", err)
	}
	return &t, nil
}

// LinearSync is what SyncLinearMirror did with one read of an issue.
type LinearSync struct {
	TaskID  string
	Created bool
	// Moved: Linear shows a move not taken into account yet (first sight
	// included), or gave the row another status (a lifted refusal).
	Moved bool
	// Stale: the read began before the last relay change of the task, or before
	// our last write to Linear, so its state was not taken into account.
	Stale bool
	// Unpushed: Linear still shows the state from before a write of ours that
	// was never confirmed; Status is to be written there again.
	Unpushed bool
	Status   string // relay status after the sync
}

// UpsertLinearMirror is SyncLinearMirror for callers that only need the row.
func (d *DB) UpsertLinearMirror(s LinearMirrorSeed) (taskID string, created bool, err error) {
	sync, err := d.SyncLinearMirror(s)
	return sync.TaskID, sync.Created, err
}

// SyncLinearMirror writes the Linear zone of a mirror row keyed by
// linear_issue_id. It NEVER touches the relay overlay (claimed_by, in_review_at,
// done_at, blocked_periods) — Linear is SSOT for content only. The relay task id
// is created on first sight and preserved afterwards.
//
// Source is forced to 'linear'. On first insert a UUID is minted; on update the
// existing row's id is reused so overlay/temporal state survives.
//
// profile_slug (the routing lane) is carried from the seed so a Linear-born task
// lands in the right lead's queue — it used to insert blank, leaving every mirror
// unroutable. The UPDATE only overwrites with a non-empty slug, so a later relay
// reassignment (transitionTask recomputing profile_slug from the new assignee) is
// never clobbered by a content re-sync.
//
// The status follows Linear only when the issue moved there: linear_state is the
// last state taken into account, and a read that says the same again changes
// nothing (d3e03000). A stale read leaves linear_state alone, so the next read
// decides.
func (d *DB) SyncLinearMirror(s LinearMirrorSeed) (LinearSync, error) {
	if s.LinearIssueID == "" {
		return LinearSync{}, fmt.Errorf("upsert linear mirror: empty linear_issue_id")
	}
	if s.Project == "" {
		s.Project = "default"
	}
	if s.Priority == "" {
		s.Priority = "P2"
	}
	if s.Status == "" {
		s.Status = "pending"
	}
	if s.Labels == "" {
		s.Labels = "[]"
	}
	if strings.TrimSpace(s.AcceptanceCriteria) == "" {
		s.AcceptanceCriteria = "[]"
	}

	existing, err := d.GetTaskByLinearIssueID(s.Project, s.LinearIssueID)
	if err != nil {
		return LinearSync{}, err
	}

	now := time.Now().UTC().Format(memoryTimeFmt)
	readAt := now
	if !s.ReadAt.IsZero() {
		readAt = s.ReadAt.UTC().Format(memoryTimeFmt)
	}

	if existing != nil {
		return d.updateLinearMirror(existing.ID, s, readAt)
	}

	id := uuid.New().String()
	_, err = d.writerExec(
		`INSERT INTO tasks
		   (id, profile_slug, dispatched_by, title, description, priority, status, project, dispatched_at,
		    source, linear_issue_id, linear_key, external_url, points, labels, linear_state, assignee,
		    cycle_id, cycle_name, cycle_start, cycle_end, parent_task_id, linear_project_id, linear_secondary, last_activity_at, blocked_periods,
		    goal, acceptance_criteria, dod)
		 VALUES (?, ?, 'linear', ?, ?, ?, ?, ?, ?, 'linear', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '[]', ?, ?, ?)`,
		id, s.ProfileSlug, s.Title, s.Description, s.Priority, s.Status, s.Project, now,
		s.LinearIssueID, s.LinearKey, s.ExternalURL, s.Points, s.Labels, s.LinearState, s.Assignee,
		s.CycleID, s.CycleName, s.CycleStart, s.CycleEnd, s.ParentTaskID, s.LinearProjectID, s.Secondary, readAt,
		s.Goal, s.AcceptanceCriteria, s.Dod,
	)
	if err != nil {
		return LinearSync{}, fmt.Errorf("insert linear mirror: %w", err)
	}
	return LinearSync{TaskID: id, Created: true, Moved: true, Status: s.Status}, nil
}

// updateLinearMirror is SyncLinearMirror on an existing row. The row is read and
// written in one writer transaction: a claim or a submission lands before it or
// after it, never in between.
func (d *DB) updateLinearMirror(taskID string, s LinearMirrorSeed, readAt string) (LinearSync, error) {
	tx, err := d.beginWriterTx()
	if err != nil {
		return LinearSync{}, fmt.Errorf("update linear mirror: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var status, holder, activeAt, pushedAt string
	var state sql.NullString
	var unpushed bool
	if err := tx.QueryRow(
		`SELECT status, COALESCE(lease_holder,''), COALESCE(last_activity_at,''),
		   COALESCE(linear_pushed_at,''), linear_state, linear_unpushed
		 FROM tasks WHERE id=? AND project=?`, taskID, s.Project,
	).Scan(&status, &holder, &activeAt, &pushedAt, &state, &unpushed); err != nil {
		return LinearSync{}, fmt.Errorf("read linear mirror: %w", err)
	}

	stale := readAt < activeAt || readAt < pushedAt
	sameState := s.LinearState != nil && state.Valid && *s.LinearState == state.String
	// Closed in Linear, and a refusal lifted, count whenever they were read.
	follow := s.Status == "done" || s.Status == "cancelled" || status == "refused"
	if !stale {
		follow = follow || !sameState || s.Status == "refused" || (status == "accepted" && holder == "")
	}

	sync := LinearSync{TaskID: taskID, Stale: stale, Status: status}
	if follow {
		state = sql.NullString{String: strVal(s.LinearState), Valid: s.LinearState != nil}
		unpushed = false // the move made in Linear wins over our unwritten status
		// A claim writes nothing to Linear, so an issue still unstarted there
		// does not take a claimed task back to pending.
		if s.Status != "pending" || status != "accepted" || holder == "" {
			sync.Status = s.Status
		}
		sync.Moved = !sameState || sync.Status != status
	}
	sync.Unpushed = unpushed && !stale
	// A Linear-driven status CHANGE is activity: without it a freshly dispatched
	// task (Todo→In Progress) read as instantly stale.
	if sync.Status != status {
		activeAt = max(activeAt, readAt)
	}

	// The Linear zone only — overlay columns are left untouched.
	if _, err := tx.Exec(
		`UPDATE tasks SET
		   title=?, description=?, priority=?, source='linear', status=?,
		   linear_key=?, external_url=?, points=?, labels=?, linear_state=?, linear_unpushed=?,
		   assignee=?, cycle_id=?, cycle_name=?, cycle_start=?, cycle_end=?,
		   linear_project_id=COALESCE(?, linear_project_id),
		   linear_secondary=?,
		   parent_task_id=COALESCE(?, parent_task_id),
		   profile_slug=COALESCE(NULLIF(?, ''), profile_slug),
		   goal=?, acceptance_criteria=?, dod=?, last_activity_at=NULLIF(?, '')
		 WHERE id=? AND project=?`,
		s.Title, s.Description, s.Priority, sync.Status,
		s.LinearKey, s.ExternalURL, s.Points, s.Labels, state, unpushed,
		s.Assignee, s.CycleID, s.CycleName, s.CycleStart, s.CycleEnd,
		s.LinearProjectID,
		s.Secondary,
		s.ParentTaskID,
		s.ProfileSlug,
		s.Goal, s.AcceptanceCriteria, s.Dod, activeAt,
		taskID, s.Project,
	); err != nil {
		return LinearSync{}, fmt.Errorf("update linear mirror: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return LinearSync{}, fmt.Errorf("update linear mirror: %w", err)
	}
	return sync, nil
}

// LinkLinearParent records the parent task of a mirror, and nothing else.
func (d *DB) LinkLinearParent(project, linearIssueID, parentTaskID string) error {
	if _, err := d.writerExec(
		"UPDATE tasks SET parent_task_id = ? WHERE linear_issue_id = ? AND project = ?",
		parentTaskID, linearIssueID, project,
	); err != nil {
		return fmt.Errorf("link linear parent: %w", err)
	}
	return nil
}

// LinearPushStarted records that a write of the issue's state is on its way.
// Until LinearPushConfirmed, a read that still shows the old state asks for it
// again (LinearSync.Unpushed), after a relay restart too.
func (d *DB) LinearPushStarted(linearIssueID string) error {
	if _, err := d.writerExec(
		"UPDATE tasks SET linear_unpushed = 1 WHERE linear_issue_id = ? AND source = 'linear' AND linear_secondary = 0",
		linearIssueID,
	); err != nil {
		return fmt.Errorf("linear push started: %w", err)
	}
	return nil
}

// LinearPushConfirmed records that Linear took status, and shows state from now
// on ("" when the team has no state for it and the issue did not move). A task
// that has moved on since still has its own status to write.
func (d *DB) LinearPushConfirmed(linearIssueID, status, state string) error {
	now := time.Now().UTC().Format(memoryTimeFmt)
	if _, err := d.writerExec(
		`UPDATE tasks SET linear_pushed_at = ?, linear_unpushed = (status <> ?),
		   linear_state = COALESCE(NULLIF(?, ''), linear_state)
		 WHERE linear_issue_id = ? AND source = 'linear' AND linear_secondary = 0`,
		now, status, state, linearIssueID,
	); err != nil {
		return fmt.Errorf("linear push confirmed: %w", err)
	}
	return nil
}

// ListBackfillTasks returns native relay tasks eligible for relay→Linear
// backfill: active (not done/cancelled), not archived, not already a Linear
// mirror, and not yet linked to a Linear issue.
func (d *DB) ListBackfillTasks(project string) ([]models.Task, error) {
	rows, err := d.ro().Query(
		"SELECT "+taskColumns+" FROM tasks WHERE project = ? AND archived_at IS NULL "+
			"AND status NOT IN ('done','cancelled') AND COALESCE(source,'native') != 'linear' "+
			"AND (linear_issue_id IS NULL OR linear_issue_id = '') ORDER BY dispatched_at ASC",
		project,
	)
	if err != nil {
		return nil, fmt.Errorf("list backfill tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var tasks []models.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("scan backfill task: %w", err)
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// LinkTaskLinear links an existing native task to a Linear issue (sets the
// mirror key) without otherwise touching it — the next reconcile upsert then
// reconciles content. linear_key is only overwritten when non-empty.
func (d *DB) LinkTaskLinear(taskID, linearIssueID, linearKey string) error {
	if taskID == "" || linearIssueID == "" {
		return fmt.Errorf("link task linear: empty id")
	}
	_, err := d.writerExec(
		"UPDATE tasks SET linear_issue_id = ?, linear_key = COALESCE(NULLIF(?, ''), linear_key) WHERE id = ?",
		linearIssueID, linearKey, taskID,
	)
	if err != nil {
		return fmt.Errorf("link task linear: %w", err)
	}
	return nil
}

// MarkLinearDone stamps the overlay's done_at / completed_at when a Done webhook
// echoes back (the one inbound exception that touches the overlay — Linear owns
// Done via the GitHub PR-merge auto-close). Idempotent: only stamps if unset.
func (d *DB) MarkLinearDone(taskID string) error {
	now := time.Now().UTC().Format(memoryTimeFmt)
	_, err := d.writerExec(
		`UPDATE tasks SET
		   done_at = COALESCE(done_at, ?),
		   completed_at = COALESCE(completed_at, ?)
		 WHERE id = ?`,
		now, now, taskID,
	)
	if err != nil {
		return fmt.Errorf("mark linear done: %w", err)
	}
	return nil
}

// LinearMirrorRef is a minimal handle on a Linear-sourced mirror task.
type LinearMirrorRef struct {
	TaskID        string
	LinearIssueID string
}

// ActiveLinearMirrors lists the project's Linear-sourced mirror tasks that are
// still active (not done/cancelled) and carry an issue id — the candidate set
// for the reconcile Done-dropout sync (TSU-159).
func (d *DB) ActiveLinearMirrors(project string) ([]LinearMirrorRef, error) {
	rows, err := d.ro().Query(
		`SELECT id, linear_issue_id FROM tasks
		 WHERE project = ? AND source = 'linear'
		   AND linear_issue_id IS NOT NULL AND linear_issue_id != ''
		   AND status NOT IN ('done', 'cancelled')`,
		project,
	)
	if err != nil {
		return nil, fmt.Errorf("active linear mirrors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []LinearMirrorRef
	for rows.Next() {
		var r LinearMirrorRef
		if err := rows.Scan(&r.TaskID, &r.LinearIssueID); err != nil {
			return nil, fmt.Errorf("scan linear mirror: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CloseLinearMirror terminally closes a mirror task to match a Linear issue that
// finished while out of the open poll (TSU-159). status must be "done" or
// "cancelled". Guarded so it never re-opens or flips an already-terminal task,
// and stamps the terminal timestamps the stale-scanner / boards read.
func (d *DB) CloseLinearMirror(taskID, status string) error {
	if status != "done" && status != "cancelled" {
		return fmt.Errorf("close linear mirror: invalid status %q", status)
	}
	now := time.Now().UTC().Format(memoryTimeFmt)
	_, err := d.writerExec(
		`UPDATE tasks SET
		   status = ?,
		   done_at = COALESCE(done_at, ?),
		   completed_at = COALESCE(completed_at, ?),
		   last_activity_at = ?
		 WHERE id = ? AND status NOT IN ('done', 'cancelled')`,
		status, now, now, now, taskID,
	)
	if err != nil {
		return fmt.Errorf("close linear mirror: %w", err)
	}
	return nil
}

// SetRefusalNotified stamps the anti-spam marker on a refused Linear mirror row:
// the one loud "typed ticket required" comment has been posted. COALESCE keeps it
// idempotent — a re-entry never bumps an already-set marker, so the timestamp
// records the FIRST notification. Best-effort at the call site (the comment has
// already landed), so a marker-write hiccup never re-drives the whole ingest.
func (d *DB) SetRefusalNotified(taskID string) error {
	now := time.Now().UTC().Format(memoryTimeFmt)
	_, err := d.writerExec(
		`UPDATE tasks SET refusal_notified_at = COALESCE(refusal_notified_at, ?) WHERE id = ?`,
		now, taskID,
	)
	if err != nil {
		return fmt.Errorf("set refusal notified: %w", err)
	}
	return nil
}

// ClearRefusalNotified resets the anti-spam marker when a refused issue becomes
// conforming again, so a LATER re-non-conformity re-notifies exactly once.
func (d *DB) ClearRefusalNotified(taskID string) error {
	if _, err := d.writerExec(
		`UPDATE tasks SET refusal_notified_at = NULL WHERE id = ?`, taskID,
	); err != nil {
		return fmt.Errorf("clear refusal notified: %w", err)
	}
	return nil
}

// linearSyncLogCap bounds the audit table; older rows are pruned on insert.
const linearSyncLogCap = 500

// LogLinearSync appends a write-back outcome to the capped audit table.
// Best-effort: a logging failure never blocks the connector.
func (d *DB) LogLinearSync(issueID, action, outcome, detail string) {
	now := time.Now().UTC().Format(memoryTimeFmt)
	if _, err := d.writerExec(
		`INSERT INTO linear_sync_log (ts, issue_id, action, outcome, detail) VALUES (?, ?, ?, ?, ?)`,
		now, issueID, action, outcome, detail,
	); err != nil {
		return
	}
	// Prune beyond the cap (keep the newest linearSyncLogCap rows).
	_, _ = d.writerExec(
		`DELETE FROM linear_sync_log WHERE id <= (
		   SELECT id FROM linear_sync_log ORDER BY id DESC LIMIT 1 OFFSET ?
		 )`,
		linearSyncLogCap,
	)
}

// LinearSyncEntry is one row of the write-back audit trail.
type LinearSyncEntry struct {
	TS      string `json:"ts"`
	IssueID string `json:"issue_id"`
	Action  string `json:"action"`
	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`
}

// RecentLinearSync returns the newest write-back log entries (newest first).
func (d *DB) RecentLinearSync(limit int) ([]LinearSyncEntry, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.ro().Query(
		`SELECT ts, issue_id, action, outcome, detail FROM linear_sync_log ORDER BY id DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("recent linear sync: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []LinearSyncEntry
	for rows.Next() {
		var e LinearSyncEntry
		if err := rows.Scan(&e.TS, &e.IssueID, &e.Action, &e.Outcome, &e.Detail); err != nil {
			return nil, fmt.Errorf("scan linear sync: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
