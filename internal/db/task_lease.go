package db

import (
	"agent-relay/internal/models"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
)

// Typed task-error codes. Callers (handlers) surface Code to the client so a
// lost race is a distinguishable, non-retryable signal ("park", not "hot-loop")
// instead of a bare string. Everything mutating the task state machine returns a
// *TaskError on a guard failure.
const (
	// CodeTaskStateConflict — a compare-and-swap transition found the row already
	// changed (a concurrent transition won). Never a silent overwrite.
	CodeTaskStateConflict = "TASK_STATE_CONFLICT"
	// CodeTaskLeaseHeld — re-claim refused because the task's lease is still held
	// by a live holder (lease not expired AND holder registered/active).
	CodeTaskLeaseHeld = "TASK_LEASE_HELD"
	// CodeTaskNotFound — the task id does not resolve in the project.
	CodeTaskNotFound = "TASK_NOT_FOUND"
	// CodeTaskLeaseFenced — a terminal write (complete/block/review) from a
	// caller that is not the current lease holder at the current lease
	// generation, and not an override actor. Nothing is written.
	CodeTaskLeaseFenced = "TASK_LEASE_FENCED"
)

// TaskError is a typed error carrying a stable Code so handlers can map it to a
// structured client response (park vs retry) rather than pattern-matching a
// message string.
type TaskError struct {
	Code string
	Msg  string
}

func (e *TaskError) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Msg) }

func newTaskError(code, format string, a ...any) *TaskError {
	return &TaskError{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// DefaultLeaseTTL is how long a claim/heartbeat keeps the task owned before the
// lease lapses. Deliberately generous (per CTO amendment: >= 2h) so a heads-down
// agent on a long build is not treated as dead and does not lose its task — the
// lease is a dead-holder backstop, not a tight liveness probe. Liveness is
// re-derived from the holder's registration/activity, not a separate heartbeat.
const DefaultLeaseTTL = 2 * time.Hour

// leaseHeld reports whether a task currently has a LIVE lease held by an agent
// OTHER than challenger — i.e. a re-claim must be refused. A lease is NOT live
// (re-claim allowed) when: there is no holder, the holder is the challenger
// itself, the lease has expired (expires_at < now), or the holder agent is
// deregistered/inactive (no live registration). now is the comparison instant
// (UTC, memoryTimeFmt).
func (d *DB) leaseHeld(project, holder, expiresAt, challenger, now string) (bool, string) {
	if holder == "" || holder == challenger {
		return false, ""
	}
	// Expired lease → re-claimable regardless of holder liveness.
	if expiresAt != "" && expiresAt < now {
		return false, "expired"
	}
	// Not expired: only re-claimable if the holder is confirmed dead.
	if !d.agentLive(project, holder) {
		return false, "deregistered"
	}
	return true, ""
}

// agentLive reports whether an agent is a live owner candidate: a registered row
// in an active/sleeping state. A missing row or a deleted/inactive status means
// dead (its task may be re-claimed). This is the "implicit heartbeat": the stale
// sweep (MarkStaleAgentsInactive) already flips a silent agent to inactive, so
// liveness rides existing activity signals rather than a dedicated heartbeat.
func (d *DB) agentLive(project, name string) bool {
	var status string
	err := d.ro().QueryRow(
		"SELECT status FROM agents WHERE name = ? AND project = ?", name, project,
	).Scan(&status)
	if err != nil {
		return false // no such agent → dead holder
	}
	return status == "active" || status == "sleeping"
}

// fencedStatus reports whether a transition into status publishes the worker's
// outcome and is therefore fenced to the lease holder (S3 0b980988).
func fencedStatus(status string) bool {
	return status == "done" || status == "blocked" || status == "in-review" || status == "deploying"
}

// isOverrideActor reports whether caller may act on a task it does not hold:
// the human operator ("human", legacy "user"), the task's dispatcher, or a
// name in RELAY_OVERRIDE_ACTORS (comma list, default "niwa" — the gate daemon
// that closes, blocks and resumes gate tasks). is_service is deliberately NOT
// enough: ordinary agents carry it too.
func isOverrideActor(task *models.Task, caller string) bool {
	return strings.EqualFold(caller, task.DispatchedBy) || IsOverrideActorName(caller)
}

// IsOverrideActorName is the task-independent half of isOverrideActor: the
// human operator or a RELAY_OVERRIDE_ACTORS name (default "niwa"). It also
// decides who may rotate another agent's relay token (S3b 05525713).
func IsOverrideActorName(caller string) bool {
	if caller == "human" || caller == "user" {
		return true
	}
	list, set := os.LookupEnv("RELAY_OVERRIDE_ACTORS")
	if !set {
		list = "niwa"
	}
	for _, name := range strings.Split(list, ",") {
		if n := strings.TrimSpace(name); n != "" && strings.EqualFold(n, caller) {
			return true
		}
	}
	return false
}

// IsDelegatingService reports whether name is an operator-listed service
// (RELAY_OVERRIDE_ACTORS, default "niwa") whose OWN token may act on behalf of
// any agent (identity.delegated, design identity-routing §1). Unlike
// IsOverrideActorName it never matches the console literals human/user: those
// are exempted on loopback only, never through a token.
func IsDelegatingService(name string) bool {
	if name == "human" || name == "user" {
		return false
	}
	return IsOverrideActorName(name)
}

// checkLeaseFence is the terminal-write gate: the holder passes (at the
// supplied generation when given; RELAY_STRICT_FENCING=1 makes it required),
// an override actor passes (the caller audits it), anyone else — including
// any caller on an unheld task — is refused TASK_LEASE_FENCED.
func checkLeaseFence(task *models.Task, caller string, isHolder, override bool, gen *int64) error {
	if isHolder {
		if gen == nil && os.Getenv("RELAY_STRICT_FENCING") == "1" {
			return newTaskError(CodeTaskLeaseFenced,
				"task %s: lease_generation is required (RELAY_STRICT_FENCING=1); current generation is %d", task.ID, task.LeaseGeneration)
		}
		if gen != nil && *gen != task.LeaseGeneration {
			return newTaskError(CodeTaskLeaseFenced,
				"task %s: lease generation %d is stale (current %d); the lease was re-granted", task.ID, *gen, task.LeaseGeneration)
		}
		return nil
	}
	if override {
		return nil
	}
	if holder := strVal(task.LeaseHolder); holder != "" {
		return newTaskError(CodeTaskLeaseFenced,
			"task %s lease is held by %q (generation %d); %q is not the holder", task.ID, holder, task.LeaseGeneration, caller)
	}
	next := "claim_task"
	if task.Status == "blocked" {
		next = "resume_task" // a block releases the lease; resuming re-takes it
	}
	return newTaskError(CodeTaskLeaseFenced,
		"task %s has no lease holder (status %q); %s it before publishing", task.ID, task.Status, next)
}

// auditLeaseOverride records an override actor publishing over the holder, in
// the task's audit history. Best effort, like auditLeaseTransfer.
func (d *DB) auditLeaseOverride(task *models.Task, actor, newStatus, priorHolder string) {
	_ = d.RecordAudit(models.AuditEntry{
		Project:      task.Project,
		Actor:        actor,
		Action:       "lease_override",
		ResourceType: "task",
		ResourceID:   task.ID,
		Summary:      fmt.Sprintf("%s by %s over holder %s (generation %d)", newStatus, actor, orNone(priorHolder), task.LeaseGeneration),
		Reason:       "override",
	})
}

// ReclaimTask transfers a DEAD holder's task to newAgent. It is the primitive
// niwa's supervisor-driven re-claim (resume-protocol part 3) stands on: it
// refuses (TASK_LEASE_HELD) when the current holder is still live, and otherwise
// atomically hands ownership over — status → accepted under the new holder with
// a fresh lease. The returned task carries LeaseTransfer{from,to,reason} so the
// handler can emit task.lease_transferred (SSE); the audit trail is written here.
//
// Atomicity: the decision is CAS-guarded on (id, project, lease_holder, status)
// so a second reclaim racing the first sees 0 rows and gets TASK_STATE_CONFLICT
// rather than double-transferring.
func (d *DB) ReclaimTask(taskID, newAgent, project string) (*models.Task, error) {
	now := time.Now().UTC().Format(memoryTimeFmt)

	task, err := d.GetTask(taskID, project)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, newTaskError(CodeTaskNotFound, "task not found: %s", taskID)
	}
	// Linear-mirrored tasks are read-only here (Linear is SSOT).
	if task.Source == "linear" {
		return nil, errLinearReadOnly
	}

	// Reclaim only applies to a task actively HELD by a (possibly dead) worker —
	// the held-work states. A pending task has no holder: use claim_task. A
	// terminal (done/cancelled) or released (blocked) task must never be
	// resurrected to 'accepted' by a reclaim; refusing here is what stops that.
	switch task.Status {
	case "accepted", "in-progress", "in-review":
		// reclaimable
	default:
		return nil, newTaskError(CodeTaskStateConflict,
			"task %s is not in a reclaimable state (status %q); reclaim takes over a held task, use claim_task for a pending one", taskID, task.Status)
	}

	priorHolder := strVal(task.LeaseHolder)
	priorExpires := strVal(task.LeaseExpiresAt)
	held, reason := d.leaseHeld(project, priorHolder, priorExpires, newAgent, now)
	if held {
		return nil, newTaskError(CodeTaskLeaseHeld,
			"task %s lease is held by live agent %q (expires %s)", taskID, priorHolder, priorExpires)
	}
	if reason == "" {
		// No holder / same holder / not dead-by-expiry-or-deregistration but also
		// not live-held: treat a plain unheld reclaim as a voluntary (re)acquire.
		reason = "voluntary"
	}

	expires := time.Now().UTC().Add(DefaultLeaseTTL).Format(memoryTimeFmt)
	res, err := d.writerExec(
		`UPDATE tasks SET status = 'accepted', assigned_to = ?, claimed_by = ?, accepted_at = ?,
		   claimed_at = ?, lease_holder = ?, lease_expires_at = ?, lease_heartbeat_at = ?, last_activity_at = ?,
		   lease_generation = lease_generation + 1
		 WHERE id = ? AND project = ? AND COALESCE(lease_holder,'') = ? AND status = ? AND lease_generation = ?`,
		newAgent, newAgent, now, now, newAgent, expires, now, now,
		taskID, project, priorHolder, task.Status, task.LeaseGeneration,
	)
	if err != nil {
		return nil, fmt.Errorf("reclaim task: %w", err)
	}
	if n, raErr := res.RowsAffected(); raErr == nil && n == 0 {
		return nil, newTaskError(CodeTaskStateConflict,
			"task %s changed before reclaim by %q could apply", taskID, newAgent)
	}

	transfer := &models.LeaseTransfer{From: priorHolder, To: newAgent, Reason: reason}
	d.auditLeaseTransfer(project, taskID, newAgent, transfer)

	// Re-read so the caller sees the fully-stamped row, then attach the transient
	// transfer marker (not persisted, not scanned).
	fresh, err := d.GetTask(taskID, project)
	if err != nil || fresh == nil {
		return nil, fmt.Errorf("reclaim task: reload: %w", err)
	}
	fresh.LeaseTransfer = transfer
	return fresh, nil
}

// ErrTaskReleaseForbidden: release_task by an agent that is neither the task's
// holder nor its dispatcher. Nothing is written.
var ErrTaskReleaseForbidden = errors.New("only the task's holder or its dispatcher can release it")

// ReleaseTask hands a claimed-but-not-started task back: accepted → pending,
// claim + lease cleared, pending_since = now so the ACK clock restarts (task
// c933b2f1 semantics). Only the holder (claimed_by) or the dispatcher may
// release; any other status is TASK_STATE_CONFLICT (an in-progress task is
// work under way, not a handback).
//
// Atomicity: one UPDATE, CAS-guarded on (id, project, status='accepted',
// claimed_by) as read, so a start_task or a second release racing this one
// sees 0 rows and gets TASK_STATE_CONFLICT; exactly one of them wins. The
// returned task carries LeaseTransfer{from: holder, to: "", reason: released}.
func (d *DB) ReleaseTask(taskID, agent, project string) (*models.Task, error) {
	task, err := d.GetTask(taskID, project)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, newTaskError(CodeTaskNotFound, "task not found: %s", taskID)
	}
	if task.Source == "linear" {
		return nil, errLinearReadOnly
	}
	if task.Status != "accepted" {
		return nil, newTaskError(CodeTaskStateConflict,
			"task %s is %q; only an accepted (claimed, not started) task can be released", taskID, task.Status)
	}
	holder := strVal(task.ClaimedBy)
	if !strings.EqualFold(agent, holder) && !strings.EqualFold(agent, task.DispatchedBy) {
		return nil, fmt.Errorf("release task %s: %w", taskID, ErrTaskReleaseForbidden)
	}

	now := time.Now().UTC().Format(memoryTimeFmt)
	res, err := d.writerExec(
		`UPDATE tasks SET status = 'pending', assigned_to = NULL, accepted_at = NULL, claimed_by = NULL, claimed_at = NULL,
		   lease_holder = NULL, lease_expires_at = NULL, lease_heartbeat_at = NULL, pending_since = ?, last_activity_at = ?
		 WHERE id = ? AND project = ? AND status = 'accepted' AND COALESCE(claimed_by,'') = ?`,
		now, now, taskID, project, holder,
	)
	if err != nil {
		return nil, fmt.Errorf("release task: %w", err)
	}
	if n, raErr := res.RowsAffected(); raErr != nil || n == 0 {
		return nil, newTaskError(CodeTaskStateConflict,
			"task %s changed before release by %q could apply", taskID, agent)
	}

	transfer := &models.LeaseTransfer{From: holder, To: "", Reason: "released"}
	d.auditLeaseTransfer(project, taskID, agent, transfer)

	fresh, err := d.GetTask(taskID, project)
	if err != nil || fresh == nil {
		return nil, fmt.Errorf("release task: reload: %w", err)
	}
	fresh.LeaseTransfer = transfer
	return fresh, nil
}

// startedMirrorFreeFor reports whether agent may claim task although it is
// already in-progress: a Linear mirror with nobody on it (the issue was dragged
// to In Progress in Linear), routed to agent. Linear's own assignee is a person
// and does not count as a holder.
func startedMirrorFreeFor(task *models.Task, agent string) bool {
	return task != nil && task.Source == "linear" && task.Status == "in-progress" &&
		strVal(task.LeaseHolder) == "" && strVal(task.AssignedTo) == "" &&
		task.ProfileSlug != "" && strings.EqualFold(agent, task.ProfileSlug)
}

// claimStartedMirror grants agent the lease of a mirror startedMirrorFreeFor
// accepted. The task stays in-progress: going back to accepted would contradict
// Linear. The write lands only if nobody took the task since it was read.
func (d *DB) claimStartedMirror(task *models.Task, agent string) (*models.Task, error) {
	at := time.Now().UTC()
	now, expires := at.Format(memoryTimeFmt), at.Add(DefaultLeaseTTL).Format(memoryTimeFmt)
	res, err := d.writerExec(
		`UPDATE tasks SET assigned_to = ?, claimed_by = ?, accepted_at = ?, claimed_at = ?,
		   started_at = COALESCE(started_at, ?), lease_holder = ?, lease_expires_at = ?,
		   lease_heartbeat_at = ?, last_activity_at = ?, lease_generation = lease_generation + 1
		 WHERE id = ? AND project = ? AND status = 'in-progress' AND lease_generation = ?
		   AND COALESCE(lease_holder,'') = '' AND COALESCE(assigned_to,'') = ''`,
		agent, agent, now, now, now, agent, expires, now, now,
		task.ID, task.Project, task.LeaseGeneration,
	)
	if err != nil {
		return nil, fmt.Errorf("claim started mirror: %w", err)
	}
	if n, raErr := res.RowsAffected(); raErr == nil && n == 0 {
		return nil, newTaskError(CodeTaskStateConflict,
			"task %s changed before claim by %q could apply", task.ID, agent)
	}
	fresh, err := d.GetTask(task.ID, task.Project)
	if err != nil {
		return nil, fmt.Errorf("claim started mirror: reload: %w", err)
	}
	if fresh == nil {
		return nil, newTaskError(CodeTaskNotFound, "task not found: %s", task.ID)
	}
	return fresh, nil
}

// auditLeaseTransfer records a lease change to the durable audit trail. Best
// effort: a failed audit write must never block the transfer it describes.
func (d *DB) auditLeaseTransfer(project, taskID, actor string, t *models.LeaseTransfer) {
	to := t.To
	if to == "" {
		to = "(released)"
	}
	_ = d.RecordAudit(models.AuditEntry{
		Project:      project,
		Actor:        actor,
		Action:       "lease_transferred",
		ResourceType: "task",
		ResourceID:   taskID,
		Summary:      fmt.Sprintf("lease %s → %s (%s)", orNone(t.From), to, t.Reason),
		Reason:       t.Reason,
	})
}

// SweptLease records one task auto-recovered by SweepExpiredLeases, so the relay
// loop can emit an event / escalation for it.
type SweptLease struct {
	TaskID   string
	Project  string
	Title    string
	From     string // the dead holder the task was recovered from
	Priority string
	Profile  string
}

// SweepExpiredLeases auto-recovers tasks whose lease has EXPIRED and whose holder
// is DEAD (deregistered/inactive), requeuing them to 'pending' so the profile's
// live agents can re-claim. It is the internal, unattended counterpart to
// ReclaimTask (a supervisor naming a specific new holder): here no new agent is
// named, the task simply returns to the claimable pool and an event escalates it.
//
// Conservative by design:
//   - A LIVE holder on an expired lease is LEFT ALONE. The generous TTL is a
//     dead-holder backstop, not a liveness probe (DefaultLeaseTTL doc), so a
//     heads-down agent on a long build never loses its task to the sweeper.
//   - NO-RESURRECT: only the held states (accepted/in-progress/in-review) are
//     swept; a terminal (done/cancelled) or released (blocked) task is never
//     touched — the WHERE clause excludes them and the CAS re-checks status.
//   - Each requeue is CAS-guarded on (id, project, lease_holder, status) so a
//     concurrent claim/heartbeat/transition wins the race instead of being
//     clobbered (RowsAffected==0 → skip).
//
// Global across projects (project-agnostic maintenance). Returns the recovered
// set. Candidates are read fully before any write so the RO cursor isn't held
// open across the writer's UPDATEs.
func (d *DB) SweepExpiredLeases() ([]SweptLease, error) {
	now := time.Now().UTC().Format(memoryTimeFmt)
	rows, err := d.ro().Query(
		"SELECT id, project, title, COALESCE(lease_holder,''), status, priority, profile_slug, trace_id FROM tasks "+
			"WHERE status IN ('accepted','in-progress','in-review') "+
			"AND COALESCE(lease_holder,'') != '' "+
			"AND COALESCE(lease_expires_at,'') != '' AND lease_expires_at < ? "+
			"AND archived_at IS NULL",
		now,
	)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		id, project, title, holder, status, priority, profile string
		traceID                                               *string
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.project, &c.title, &c.holder, &c.status, &c.priority, &c.profile, &c.traceID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	var swept []SweptLease
	for _, c := range candidates {
		if d.agentLive(c.project, c.holder) {
			continue // live holder — the lease is generous on purpose; leave it
		}
		if !d.requeueExpiredLease(c.id, c.project, c.holder, c.status, now, c.traceID) {
			continue // lost a race, or a failed write the next sweep retries
		}
		d.auditLeaseTransfer(c.project, c.id, "relay-sweeper",
			&models.LeaseTransfer{From: c.holder, To: "", Reason: "expired-swept"})
		swept = append(swept, SweptLease{
			TaskID: c.id, Project: c.project, Title: c.title,
			From: c.holder, Priority: c.priority, Profile: c.profile,
		})
	}
	return swept, nil
}

// requeueExpiredLease runs one sweep requeue and its P5 exception (design
// 220f4f3d: opened and resolved at once, resolved_by=self, requeued) in one
// writer tx. The CAS on (id, project, lease_holder, status) decides: a lost
// race (RowsAffected==0) writes nothing. False = not requeued.
func (d *DB) requeueExpiredLease(id, project, holder, status, now string, traceID *string) bool {
	tx, err := d.beginWriterTx()
	if err != nil {
		return false
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(
		`UPDATE tasks SET status='pending', assigned_to=NULL, lease_holder=NULL,
		   lease_expires_at=NULL, lease_heartbeat_at=NULL, last_activity_at=?, pending_since=?
		 WHERE id=? AND project=? AND COALESCE(lease_holder,'')=? AND status=?`,
		now, now, id, project, holder, status,
	)
	if err != nil {
		return false
	}
	if n, raErr := res.RowsAffected(); raErr != nil || n == 0 {
		return false
	}
	e := leaseExceptionOpen(project, id, holder, "expired-swept", now, traceID)
	if err := bestEffortExceptionTx(tx, e.SourceKind, e.SourceRef, func() error {
		_, err := openExceptionTx(tx, e)
		return err
	}); err != nil {
		return false
	}
	return tx.Commit() == nil
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// strVal dereferences a *string to its value or "".
func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// repairDelegateHeldTasks re-points non-terminal tasks whose assigned_to / lease_holder
// drifted to a delegating service (RELAY_OVERRIDE_ACTORS, default niwa) before
// N3 (03958111) back to their claimer. A row whose claimer is empty or itself a
// delegating service is left untouched and logged by id. Idempotent: once
// repaired, a row no longer matches. Returns the number of tasks repaired and
// logs it once when non-zero.
func repairDelegateHeldTasks(conn *sql.DB) int {
	rows, err := conn.Query(`SELECT id, COALESCE(assigned_to, ''), COALESCE(lease_holder, ''), COALESCE(claimed_by, '') FROM tasks
		WHERE status NOT IN ('done', 'cancelled')
		  AND (COALESCE(assigned_to, '') != '' OR COALESCE(lease_holder, '') != '')`)
	if err != nil {
		return 0
	}
	type row struct{ id, assigned, lease, claimed string }
	var drifted []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.id, &r.assigned, &r.lease, &r.claimed) == nil &&
			(IsDelegatingService(r.assigned) || IsDelegatingService(r.lease)) {
			drifted = append(drifted, r)
		}
	}
	_ = rows.Close()
	repaired := 0
	var ambiguous []string
	for _, r := range drifted {
		if r.claimed == "" || IsDelegatingService(r.claimed) {
			ambiguous = append(ambiguous, r.id)
			continue
		}
		// Only a field that IS the service is re-pointed; "" never matches.
		if !IsDelegatingService(r.assigned) {
			r.assigned = ""
		}
		if !IsDelegatingService(r.lease) {
			r.lease = ""
		}
		res, err := conn.Exec(`UPDATE tasks SET
			assigned_to = CASE WHEN assigned_to = ? THEN ? ELSE assigned_to END,
			lease_holder = CASE WHEN lease_holder = ? THEN ? ELSE lease_holder END
			WHERE id = ?`, r.assigned, r.claimed, r.lease, r.claimed, r.id)
		if err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				repaired++
			}
		}
	}
	if repaired > 0 {
		log.Printf("migrate: N3 repair re-pointed %d task(s) held by a delegating service to their claimer", repaired)
	}
	if len(ambiguous) > 0 {
		log.Printf("migrate: N3 repair left %d task(s) held by a delegating service with no other claimer: %s", len(ambiguous), strings.Join(ambiguous, ","))
	}
	return repaired
}
