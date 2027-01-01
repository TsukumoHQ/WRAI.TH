package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-relay/internal/connector"
	"agent-relay/internal/db"
	"agent-relay/internal/ingest"
	"agent-relay/internal/models"

	"github.com/mark3labs/mcp-go/mcp"
	"golang.org/x/time/rate"
)

type Handlers struct {
	db        *db.DB
	registry  *SessionRegistry
	ingester  *ingest.Ingester
	events    *EventBus
	tokenCh   chan db.TokenRecord
	notifier  *Notifier
	connMu    sync.RWMutex
	connector connector.TaskConnector

	// stopCh ends the background goroutines started by NewHandlers; flushDone
	// closes once flushTokenUsage has flushed its buffer and returned. Close
	// uses both so a caller (test teardown) can stop the flusher before the DB
	// it writes to is closed. tokenCh itself is never closed: RecordTokens
	// keeps sending into it and a send on a closed channel panics.
	stopCh    chan struct{}
	flushDone chan struct{}
	closeOnce sync.Once

	// recalls buffers the memory ids get_memory/search_memory returned, per
	// agent, flushed as one recall snapshot tx per tick by flushConsumption
	// (design 54e529d8: no write per recall). consumeDone closes when that
	// flusher has drained and exited.
	recalls     recallBuffer
	consumeDone chan struct{}

	// idCache serves the identity gate's repeat checks (task 33dab33d,
	// identity_cache.go). Zero value ready.
	idCache identityCache

	// federation forwards direct messages to/from trusted peer relays. Nil-safe:
	// a disabled Federation (no peers) makes the send path behave as before.
	federation *Federation

	// memReads backs set_memory's based_on auto-fill (memory_readcache.go).
	memReads memoryReadCache

	// budgetAlerted dedupes the per-agent budget-exceeded alert to once an hour
	// (TSU-53 slice-C), so a runaway agent pings once, not every flush.
	budgetMu      sync.Mutex
	budgetAlerted map[string]time.Time

	// registerLimiters throttles register_agent per (project, name) identity so a
	// runaway client loop (e.g. a headless job re-registering on every tick) can't
	// flood the agents table. Keyed lazily, swept on a timer like the HTTP-layer
	// visitor map in middleware.go.
	registerMu       sync.Mutex
	registerLimiters map[string]*registerVisitor

	// ident aggregates identity-mode observations (unverified calls, delegated
	// and exempt acts) in memory; flushIdentity logs/audits them once per
	// window (identity_mode.go). identDone closes when that flusher exits.
	ident     identityLedger
	identDone chan struct{}
}

type registerVisitor struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// allowRegister reports whether a register_agent call for this (project, name)
// identity is within the allowed rate: 1 call per 5s, bursting up to 5 (covers a
// normal respawn plus a couple of quick retries) — well above legitimate use, far
// below a tight loop.
func (h *Handlers) allowRegister(project, name string) bool {
	key := project + "/" + name
	h.registerMu.Lock()
	v, ok := h.registerLimiters[key]
	if !ok {
		v = &registerVisitor{limiter: rate.NewLimiter(rate.Every(5*time.Second), 5)}
		h.registerLimiters[key] = v
	}
	v.lastSeen = time.Now()
	h.registerMu.Unlock()
	return v.limiter.Allow()
}

// sweepRegisterLimiters drops idle entries so the map doesn't grow unbounded
// across the lifetime of a long-running relay.
func (h *Handlers) sweepRegisterLimiters() {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-h.stopCh:
			return
		case <-ticker.C:
		}
		h.registerMu.Lock()
		for key, v := range h.registerLimiters {
			if time.Since(v.lastSeen) > 15*time.Minute {
				delete(h.registerLimiters, key)
			}
		}
		h.registerMu.Unlock()
	}
}

// validProjectName rejects garbage project identifiers (empty, path-shaped,
// hidden-dir-shaped like ".agentd" from a bad `basename $PWD`, or absurdly
// long) before they reach EnsureProject and silently mint a new project row.
// One "@" is allowed mid-name: remote projects are addressed "name@host"
// (e.g. synergix-prod@synx-prod) and rejecting the separator would break
// every remote registration.
func validProjectName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	// "default" is a retired reserved word — the former silent catch-all. Names
	// are normalized (lowercased) before they reach here, so a case-insensitive
	// literal check suffices to stop anyone re-creating the catch-all as a real
	// project through the front door.
	if strings.ToLower(name) == "default" {
		return false
	}
	seenAt := false
	for i, r := range name {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if i == 0 {
			if !isAlnum {
				return false
			}
			continue
		}
		if r == '@' {
			// one separator, never leading/trailing
			if seenAt || i == len(name)-1 {
				return false
			}
			seenAt = true
			continue
		}
		if !isAlnum && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

// SetNotifier connects the notifications subsystem so handlers can emit custom
// events into the rules engine.
func (h *Handlers) SetNotifier(n *Notifier) {
	h.notifier = n
}

// SetConnector wires the task connector so the review handler can fire the one
// owned write-back (→ In Review + comment) when running in Linear mode.
func (h *Handlers) SetConnector(c connector.TaskConnector) {
	h.connMu.Lock()
	h.connector = c
	h.connMu.Unlock()
}

// getConnector returns the current task connector (hot-swappable at runtime).
func (h *Handlers) getConnector() connector.TaskConnector {
	h.connMu.RLock()
	defer h.connMu.RUnlock()
	if h.connector == nil {
		// Unset (e.g. handlers constructed without relay.New wiring): a Noop is
		// the correct native-mode default, and keeps callers branch-free.
		return connector.Noop{}
	}
	return h.connector
}

func NewHandlers(database *db.DB, registry *SessionRegistry, ingester *ingest.Ingester, events *EventBus) *Handlers {
	h := &Handlers{db: database, registry: registry, ingester: ingester, events: events, tokenCh: make(chan db.TokenRecord, 256), stopCh: make(chan struct{}), flushDone: make(chan struct{}), consumeDone: make(chan struct{}), identDone: make(chan struct{}), budgetAlerted: map[string]time.Time{}, registerLimiters: map[string]*registerVisitor{}}
	go h.flushTokenUsage()
	go h.flushConsumption()
	go h.runIdentityFlusher()
	go h.sweepRegisterLimiters()
	return h
}

// Close stops the background goroutines started by NewHandlers and blocks
// until the token-usage flusher has flushed its pending batch and exited, so
// the DB can be closed right after without the flusher racing it. Idempotent.
// Records queued after Close are dropped (RecordTokens' non-blocking send
// fills the buffered channel, then takes its drop path).
func (h *Handlers) Close() {
	h.closeOnce.Do(func() { close(h.stopCh) })
	<-h.flushDone
	<-h.consumeDone
	<-h.identDone
}

// checkBudgets fires a budget-exceeded event for any agent in the just-flushed
// batch that crossed its per-day token quota (TSU-53 slice-C: the relay ACTS on
// the budget — alert, on top of the hard quota block). Deduped to once/hour per
// agent. The event flows through the bus → rules → a ping (default rule targets
// the human/owner). Best-effort: never blocks token recording.
func (h *Handlers) checkBudgets(batch []db.TokenRecord) {
	seen := map[string]bool{}
	for _, r := range batch {
		if r.Agent == "" {
			continue
		}
		key := r.Project + "/" + r.Agent
		if seen[key] {
			continue
		}
		seen[key] = true

		allowed, used, limit := h.db.CheckQuota(r.Project, r.Agent, "tokens")
		if allowed || limit <= 0 {
			continue
		}
		h.budgetMu.Lock()
		recent := time.Since(h.budgetAlerted[key]) < time.Hour
		if !recent {
			h.budgetAlerted[key] = time.Now()
		}
		h.budgetMu.Unlock()
		if recent {
			continue
		}
		log.Printf("notifier: budget-exceeded %s used %d/%d tokens (24h)", key, used, limit)
		h.events.EmitSemantic("event:budget-exceeded", r.Project, r.Agent, map[string]any{
			"agent": r.Agent,
			"used":  used,
			"limit": limit,
			"line":  fmt.Sprintf("Budget exceeded: %s used %d/%d tokens (24h)", r.Agent, used, limit),
		})
	}
}

// flushTokenUsage batches token usage records and inserts them every 5s or 50 records.
func (h *Handlers) flushTokenUsage() {
	defer close(h.flushDone)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	buf := make([]db.TokenRecord, 0, 64)

	flush := func() {
		if len(buf) == 0 {
			return
		}
		batch := make([]db.TokenRecord, len(buf))
		copy(batch, buf)
		buf = buf[:0]
		if err := h.db.InsertTokenUsageBatch(batch); err != nil {
			log.Printf("token usage flush error: %v", err)
			return
		}
		h.checkBudgets(batch)
	}

	for {
		select {
		case r, ok := <-h.tokenCh:
			if !ok {
				flush()
				return
			}
			buf = append(buf, r)
			if len(buf) >= 50 {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-h.stopCh:
			// Drain what is already queued, flush it, exit.
		drain:
			for {
				select {
				case r := <-h.tokenCh:
					buf = append(buf, r)
				default:
					break drain
				}
			}
			flush()
			return
		}
	}
}

// RecordTokens queues a real token-usage record (from the Stop hook reading the
// transcript) onto the same batched flusher as the legacy estimate. Non-blocking:
// drops on a full buffer rather than stalling the ingest request.
func (h *Handlers) RecordTokens(rec db.TokenRecord) {
	if rec.CreatedAt == "" {
		rec.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	select {
	case h.tokenCh <- rec:
	default:
	}
}

// resultJSONTracked marshals data, records token usage, and returns the MCP result.
func (h *Handlers) resultJSONTracked(project, agent, tool string, data any) (*mcp.CallToolResult, error) {
	b, err := json.Marshal(data)
	if err != nil {
		return toolResultError(fmt.Sprintf("json marshal: %v", err)), nil
	}
	select {
	case h.tokenCh <- db.TokenRecord{
		Project:   project,
		Agent:     agent,
		Tool:      tool,
		Bytes:     len(b),
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}:
	default:
	}
	return mcp.NewToolResultText(string(b)), nil
}

// resultTextTracked records token usage for a plain-text result (table format).
func (h *Handlers) resultTextTracked(project, agent, tool, text string) (*mcp.CallToolResult, error) {
	select {
	case h.tokenCh <- db.TokenRecord{
		Project:   project,
		Agent:     agent,
		Tool:      tool,
		Bytes:     len(text),
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}:
	default:
	}
	return mcp.NewToolResultText(text), nil
}

// renderTable renders rows as a compact (unpadded) markdown table. Keys are
// paid once in the header instead of once per element — roughly half the
// tokens of the equivalent JSON for homogeneous lists, and markdown reads
// more reliably for LLMs than raw separators.
func renderTable(header []string, rows [][]string) string {
	var sb strings.Builder
	sb.WriteByte('|')
	for _, col := range header {
		sb.WriteString(col)
		sb.WriteByte('|')
	}
	sb.WriteString("\n|")
	for range header {
		sb.WriteString("---|")
	}
	cleaner := strings.NewReplacer("|", "\\|", "\t", "  ", "\n", " ", "\r", "")
	for _, row := range rows {
		sb.WriteString("\n|")
		for _, cell := range row {
			cell = cleaner.Replace(cell)
			if cell == "" {
				cell = "-"
			}
			sb.WriteString(cell)
			sb.WriteByte('|')
		}
	}
	return sb.String()
}

func strOrDash(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// maxToolLimit caps any caller-supplied "limit" on list/get tools so a single
// call (e.g. limit=100000) can't dump the whole table into an agent's context.
// Only the upper bound is enforced — 0/negative keep their existing
// "default / unbounded" semantics in the handlers that rely on them.
const maxToolLimit = 200

func clampLimit(n int) int {
	if n > maxToolLimit {
		return maxToolLimit
	}
	return n
}

// sendCrossProject delivers a direct message to an agent in a different project.
// It is allowed only through one of the arms of xprojectArm (identity-routing.md
// §3): two executives, a lead escalating up its qualified reports_to to an
// executive, or a reply on a cross-project thread back to its author. The
// message is inserted with project=targetProject (destination scope) so it
// appears in the recipient's inbox naturally. metadata.source_project and
// metadata.source_agent preserve the origin for UI rendering and reply routing.
func (h *Handlers) sendCrossProject(ctx context.Context, srcProject, from, dstProject, to, msgType, subject, content, callerMetadata string, replyTo *string, priority string, ttlSeconds int) (*mcp.CallToolResult, error) {
	sender, err := h.db.GetAgent(srcProject, from)
	if err != nil || sender == nil {
		return toolResultError(fmt.Sprintf("sender '%s' not found in project '%s'", from, srcProject)), nil
	}

	target, err := h.db.GetAgent(dstProject, to)
	if err != nil {
		return toolResultError(fmt.Sprintf("failed to resolve target '%s' in project '%s': %v", to, dstProject, err)), nil
	}
	// Same guard as the local send path: a target that was never registered
	// (or was soft-deleted) in the destination project is rejected rather than
	// silently accepted — see unknownCrossProjectRecipientError.
	if target == nil || target.Status == "deleted" {
		return toolResultError(h.unknownCrossProjectRecipientError(dstProject, to)), nil
	}
	arm := h.xprojectArm(sender, target, srcProject, dstProject, replyTo)
	if arm == "" {
		return xprojectForbidden(from, srcProject, to, dstProject, target.IsExecutive), nil
	}

	// Merge caller-provided metadata with source tracking fields
	meta := map[string]any{}
	if callerMetadata != "" && callerMetadata != "{}" {
		_ = json.Unmarshal([]byte(callerMetadata), &meta)
	}
	meta["source_project"] = srcProject
	meta["source_agent"] = from
	meta["cross_project"] = true
	metaBytes, _ := json.Marshal(meta)

	// Insert the message in the DESTINATION project scope — this is what makes
	// it visible in the recipient's get_inbox(project=dstProject) without any
	// special routing in the read path.
	msg, dedupHit, err := h.db.InsertMessageWithDeliveries(dstProject, from, to, msgType, subject, content, string(metaBytes), priority, ttlSeconds, replyTo, nil, []string{to}, "")
	if err != nil {
		return toolResultError(fmt.Sprintf("failed to send cross-project message: %v", err)), nil
	}

	// No idempotency_key on this path today, so dedupHit is always false;
	// gated anyway so a future retry-key addition can't silently double-wake
	// (forward-footgun flagged by review-cee47c61).
	if !dedupHit {
		h.auditXProjectSend(arm, srcProject, from, dstProject, to, msg.ID)

		// Push notification if the target has an open session
		h.registry.Notify(dstProject, to, from, subject, msg.ID)

		// Visible event — scoped to SENDER project so the sender sees it in their
		// activity feed; target's inbox naturally surfaces the message.
		h.events.Emit(MCPEvent{
			Type:    "message",
			Action:  "cross_project",
			Agent:   from,
			Project: srcProject,
			Target:  fmt.Sprintf("%s@%s", to, dstProject),
			Label:   subject,
			MsgType: msgType,
		})
	}

	return h.resultJSONTracked(srcProject, from, "send_message", msg)
}

func (h *Handlers) notifyConversation(project, conversationID, senderName, subject, messageID string) {
	members, err := h.db.GetConversationMembers(conversationID)
	if err != nil {
		return
	}
	for _, m := range members {
		if m.AgentName != senderName {
			h.registry.Notify(project, m.AgentName, senderName, subject, messageID)
		}
	}
}

// resolveAgent returns the agent name from the explicit `as` tool parameter,
// falling back to the HTTP context default (from ?agent= URL param).
// Names are lowercased for case-insensitive matching.
func resolveAgent(ctx context.Context, req mcp.CallToolRequest) string {
	if as := req.GetString("as", ""); as != "" {
		return strings.ToLower(as)
	}
	return AgentFromContext(ctx)
}

// resolveTaskID resolves a potentially short task ID prefix to a full UUID.
func (h *Handlers) resolveTaskID(taskID, project string) (string, error) {
	return h.db.ResolveTaskID(taskID, project)
}

// helpers

func resultJSON(data any) (*mcp.CallToolResult, error) {
	b, err := json.Marshal(data)
	if err != nil {
		return toolResultError(fmt.Sprintf("json marshal: %v", err)), nil
	}
	return mcp.NewToolResultText(string(b)), nil
}

func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func optionalStringLower(s string) *string {
	if s == "" {
		return nil
	}
	l := strings.ToLower(s)
	return &l
}

// normalizeJSONArrayParam handles profile parameters that can be either a JSON string
// (e.g. "[\"a\",\"b\"]") or a native JSON array from the MCP client. Returns a JSON string.
func normalizeJSONArrayParam(req mcp.CallToolRequest, key string) string {
	// First try as string (the documented format)
	if s := req.GetString(key, ""); s != "" {
		// Validate it's valid JSON
		var check json.RawMessage
		if json.Unmarshal([]byte(s), &check) == nil {
			return s
		}
		// Not valid JSON — wrap as a single-element array
		b, _ := json.Marshal([]string{s})
		return string(b)
	}
	// Try to extract the raw argument value — it might be a native array
	if args := req.GetArguments(); args != nil {
		if raw, exists := args[key]; exists {
			// Re-marshal whatever the MCP client sent (array, object, etc.)
			b, err := json.Marshal(raw)
			if err == nil {
				return string(b)
			}
		}
	}
	return "[]"
}

// mapPriority normalizes MACP aliases to P0-P3.
func mapPriority(p string) string {
	switch strings.ToLower(p) {
	case "interrupt", "p0":
		return "P0"
	case "steering", "p1":
		return "P1"
	case "advisory", "p2", "":
		return "P2"
	case "info", "p3":
		return "P3"
	default:
		return "P2"
	}
}

func sessionFromContext(ctx context.Context) clientSession {
	if sess, ok := ctx.Value(sessionKey).(clientSession); ok {
		return sess
	}
	return nil
}

type clientSession interface {
	SessionID() string
}

const sessionKey contextKey = "mcp_session"

// --- Memory handlers ---

// --- Profile handlers ---

// --- Task handlers ---

// --- File locks ---

// findExistingClaims returns claims held by other agents that overlap with the
// requested paths. Used to decorate claim_files responses with a conflict hint.
func (h *Handlers) findExistingClaims(project, selfAgent string, requested []string) []map[string]any {
	if len(requested) == 0 {
		return nil
	}
	want := make(map[string]bool, len(requested))
	for _, p := range requested {
		want[p] = true
	}
	locks, err := h.db.ListFileLocks(project)
	if err != nil {
		return nil
	}
	var out []map[string]any
	for _, l := range locks {
		if l.AgentName == selfAgent {
			continue
		}
		var paths []string
		_ = json.Unmarshal([]byte(l.FilePaths), &paths)
		var overlap []string
		for _, p := range paths {
			if want[p] {
				overlap = append(overlap, p)
			}
		}
		if len(overlap) > 0 {
			out = append(out, map[string]any{
				"agent":       l.AgentName,
				"overlapping": overlap,
				"claimed_at":  l.ClaimedAt,
			})
		}
	}
	return out
}

// --- Agent lifecycle ---

func buildOnboardingPrompt(name, description, cwd string, interactive, linearMode bool) string {
	var b strings.Builder

	b.WriteString("# Project Setup — " + name + "\n\n")
	b.WriteString("You are the **setup agent** for project `" + name + "` on the wrai.th relay (`agent-relay`). ")
	b.WriteString("The relay coordinates a fleet of AI coding agents over MCP. This call created the project; your job now is to stand up the org — wire the machine, store what the codebase is, register the roles, and queue the first work — so agents can start.\n\n")
	b.WriteString("Work through the phases in order. Each one is concrete: run the shell command or call the tool shown. Don't skip Phase 1 — without the hooks the relay is blind.\n\n")

	if interactive {
		b.WriteString("**MODE: INTERACTIVE** — At the end of each phase, present your findings and proposed actions to the user. Wait for their approval before executing. Do NOT create anything without confirmation.\n\n")
	} else {
		b.WriteString("**Before starting**, ask the user:\n\n")
		b.WriteString("> **Auto mode** or **Interactive mode**?\n")
		b.WriteString("> - **Auto**: I execute everything autonomously. You get a summary at the end.\n")
		b.WriteString("> - **Interactive**: I present my findings at each phase and wait for your approval before creating anything.\n\n")
		b.WriteString("If the user picks interactive, add CHECKPOINT pauses after Phase 3 (present analysis), before Phase 4 (approve memories), before Phase 5 (approve teams/profiles), and before Phase 8 (approve sprint tasks). At each checkpoint, present what you plan to do and wait for confirmation.\n\n")
		b.WriteString("If the user picks auto (or says nothing after 10 seconds), execute everything in order without stopping.\n\n")
	}

	if description != "" {
		b.WriteString("**Project description:** " + description + "\n\n")
	}
	if cwd != "" {
		b.WriteString("**Project root:** `" + cwd + "`\n\n")
	}

	b.WriteString("---\n\n")

	// Phase 1 — Wire the relay on this machine
	b.WriteString("## Phase 1 — Wire the relay on this machine\n\n")
	b.WriteString("The relay can't see what agents do until the **hooks** are installed. They run from `~/.claude` and POST activity, real token usage, and identity to the relay. The `install.sh` path already wired them; this is idempotent, so run it once per machine to be sure (`agent-relay hooks status` to check):\n\n")
	b.WriteString("```bash\nagent-relay hooks install   # writes the activity/identity/token hooks + merges settings.json\n```\n\n")
	b.WriteString("Then confirm the MCP server is wired (the `.mcp.json` in this repo should have an `agent-relay` entry — `agent-relay init " + name + "` adds it if missing), and run `/mcp` in Claude Code to reload the connection.\n\n")
	b.WriteString("**Identity binds on `cwd` (the worktree), not `session_id`.** That is why `/clear` keeps your identity and why every `register_agent` call MUST pass `cwd`. A worktree can hold more than one agent (a team co-located by design) — each still resolves independently by name.\n\n")

	b.WriteString("---\n\n")

	// Phase 2 — Learn the relay
	b.WriteString("## Phase 2 — Learn how the relay works\n\n")
	b.WriteString("Your live context is the source of truth — there is no separate docs vault. Read it:\n\n")
	b.WriteString("```\nget_session_context()   // your profile, project memories, pending tasks, unread messages\n```\n\n")
	b.WriteString("Tools use progressive disclosure to stay cheap: the default tool list is lean. To see a category's tools and their required params, call `discover_tools(category)` (`verbose=true` for full schemas) then `call_tool(tool, args)`; or append `?tools=full` to the relay MCP URL and run `/mcp` to list every tool directly. The bundled skill (`skill/relay.md`) and the README document the full surface.\n\n")

	b.WriteString("---\n\n")

	// Phase 3 — Analyze the codebase
	b.WriteString("## Phase 3 — Analyze the codebase\n\n")
	b.WriteString("Thoroughly explore the project to understand:\n\n")
	b.WriteString("- **Domain**: What does this project do? Who is it for?\n")
	b.WriteString("- **Tech stack**: Languages, frameworks, databases, package manager, runtime\n")
	b.WriteString("- **Architecture**: Monorepo? Microservices? Key modules and data flow\n")
	b.WriteString("- **Conventions**: Naming, code style, commit format, testing approach\n")
	b.WriteString("- **Infrastructure**: Hosting, CI/CD, env vars, deployment\n")
	b.WriteString("- **Auth**: How authentication works (if applicable)\n")
	b.WriteString("- **API**: REST/GraphQL/tRPC patterns (if applicable)\n\n")
	b.WriteString("Read at minimum: main entry point, package manifest (package.json / go.mod / Cargo.toml / etc.), config files, README, and 3-5 core source files.\n\n")
	b.WriteString("Write down your findings — you store them as memories in Phase 4.\n\n")

	if interactive {
		b.WriteString("**CHECKPOINT:** Present your findings to the user:\n")
		b.WriteString("- Domain summary\n- Tech stack with versions\n- Architecture overview\n- Key conventions\n")
		b.WriteString("- Proposed project name (if different from `" + name + "`)\n")
		b.WriteString("- List of teams you plan to create\n- List of profiles you plan to register\n\n")
		b.WriteString("Wait for approval before continuing.\n\n")
	}

	b.WriteString("---\n\n")

	// Phase 4 — Store project knowledge as memory
	b.WriteString("## Phase 4 — Store project knowledge as memory\n\n")
	b.WriteString("Project knowledge lives in the relay's **memory** — there is no docs vault to create. Persist what you learned with `set_memory` so every agent's `get_session_context()` carries it. All memories use `scope: \"project\"`, `project: \"" + name + "\"`. `tags` is an array.\n\n")
	b.WriteString("**Required memories:**\n\n")
	b.WriteString("| Key | Layer | Tags | Content |\n|-----|-------|------|---------|\n")
	b.WriteString("| `stack` | constraints | `[\"stack\", \"tech\"]` | Languages, frameworks, versions |\n")
	b.WriteString("| `architecture` | constraints | `[\"architecture\", \"system\"]` | High-level structure, modules, data flow |\n")
	b.WriteString("| `conventions` | behavior | `[\"conventions\", \"style\"]` | Naming, style, commits, testing |\n")
	b.WriteString("| `domain` | constraints | `[\"domain\", \"product\"]` | What the product does, target users |\n")
	b.WriteString("| `infra` | behavior | `[\"infra\", \"hosting\"]` | Hosting, CI, databases, deployment |\n\n")
	b.WriteString("Example:\n```\nset_memory({ key: \"stack\", value: \"<what you found>\", scope: \"project\", layer: \"constraints\", tags: [\"stack\", \"tech\"], confidence: \"observed\", project: \"" + name + "\" })\n```\n\n")
	b.WriteString("**Optional** (add if relevant): `auth-pattern`, `api-pattern`, `db-schema-overview`, `env-vars`. Use `confidence: \"observed\"` — you read the codebase directly.\n\n")

	b.WriteString("---\n\n")

	if interactive {
		b.WriteString("**CHECKPOINT:** Show the user the memories you plan to store. Wait for approval.\n\n")
		b.WriteString("---\n\n")
	}

	// Phase 5 — Create the org
	b.WriteString("## Phase 5 — Create the org\n\n")
	b.WriteString("### 5a. Teams\n\n")
	b.WriteString("Create teams based on what you discovered in Phase 2. The leadership team is always required:\n\n")
	b.WriteString("```\n")
	b.WriteString("create_team({ name: \"Leadership\", slug: \"leadership\", type: \"admin\", description: \"Executive team — broadcast and cross-team coordination\", project: \"" + name + "\" })\n")
	b.WriteString("```\n\n")
	b.WriteString("Then create **only the teams that match the actual codebase**. Examples:\n")
	b.WriteString("- Go API → `backend` team only\n")
	b.WriteString("- Next.js fullstack → `backend` + `frontend`\n")
	b.WriteString("- Monorepo with infra → `backend` + `frontend` + `infra`\n")
	b.WriteString("- Python ML project → `backend` + `data`\n")
	b.WriteString("- CLI tool → `core` team only\n\n")
	b.WriteString("Do NOT create teams for parts of the stack that don't exist.\n\n")

	b.WriteString("### 5b. Profiles\n\n")
	b.WriteString("Register role archetypes based on the teams you created. **Derive profiles from your Phase 2 analysis, not from a template.**\n\n")
	b.WriteString("A profile is an identity card — `slug`, `name`, `role`, and advertised `skills`. The **CTO** profile is always required:\n```\n")
	b.WriteString("register_profile({\n")
	b.WriteString("  slug: \"cto\",\n  name: \"CTO\",\n")
	b.WriteString("  role: \"Technical leader of " + name + ". Owns the backlog, sets priorities, coordinates all teams, reviews architecture. Has broadcast permissions.\",\n")
	b.WriteString("  skills: \"[{\\\"id\\\":\\\"architecture\\\",\\\"name\\\":\\\"System Architecture\\\",\\\"tags\\\":[\\\"architecture\\\",\\\"design\\\"]},{\\\"id\\\":\\\"management\\\",\\\"name\\\":\\\"Technical Management\\\",\\\"tags\\\":[\\\"management\\\",\\\"coordination\\\"]}]\",\n")
	b.WriteString("  project: \"" + name + "\"\n})\n```\n\n")
	b.WriteString("For each additional team, create **one tech lead profile**. Put the actual stack in `role` and `skills`:\n```\n")
	b.WriteString("register_profile({\n")
	b.WriteString("  slug: \"<team-slug>-lead\",\n  name: \"<Team> Tech Lead\",\n")
	b.WriteString("  role: \"<what this role does for " + name + ", based on the actual codebase>\",\n")
	b.WriteString("  skills: \"<JSON array — use ACTUAL languages/frameworks/tools from Phase 3>\",\n")
	b.WriteString("  project: \"" + name + "\"\n})\n```\n\n")
	b.WriteString("**Rules:**\n")
	b.WriteString("- Only create profiles for teams that exist\n")
	b.WriteString("- Skills must reference the real tech stack (e.g. \"Go 1.22\", \"SQLite\", \"React 19\"), never generic placeholders\n")
	b.WriteString("- A Go-only project gets 0 frontend profiles. A fullstack project gets both. Use judgment.\n\n")

	b.WriteString("### 5c. Register yourself as CTO\n\n")
	b.WriteString("```\nwhoami({ salt: \"<generate-3-random-words>\" })\n```\n\n")
	b.WriteString("Then:\n```\n")
	b.WriteString("register_agent({\n")
	b.WriteString("  name: \"cto\",\n  project: \"" + name + "\",\n")
	b.WriteString("  role: \"Technical leader and architect. Owns the backlog, coordinates teams.\",\n")
	b.WriteString("  is_executive: true,\n  profile_slug: \"cto\",\n")
	b.WriteString("  cwd: \"<this repo's absolute path, $PWD>\",  // REQUIRED for token tracking: binds your session so the Stop hook's real-token usage attributes to you\n")
	b.WriteString("  session_id: \"<session_id from whoami>\"\n})\n```\n\n")

	b.WriteString("### 5d. Team memberships\n\n")
	b.WriteString("Add the CTO to **every functional team you created** as admin:\n\n")
	b.WriteString("```\nadd_team_member({ team: \"<team-slug>\", agent_name: \"cto\", role: \"admin\", project: \"" + name + "\" })\n```\n\n")
	b.WriteString("Repeat for each team from 5a (not leadership — the CTO is already there via auto-admin).\n\n")

	b.WriteString("---\n\n")

	// Phase 6 — Set up the board
	b.WriteString("## Phase 6 — Set up the board\n\n")
	if linearMode {
		b.WriteString("**This relay runs in Linear-SSOT mode** (`RELAY_LINEAR_MODE`). Linear is the source of truth for work; the relay is a live two-way mirror. **Do NOT create a relay board** — the backlog lives in Linear.\n\n")
		b.WriteString("How dispatch works:\n")
		b.WriteString("- Issues are authored in Linear. The connector polls open team issues (~1 min) and mirrors them in.\n")
		b.WriteString("- Moving a Linear issue into a *started* state dispatches it to the routed agent as a relay task.\n")
		b.WriteString("- Routing is the relay's `linear_routing` map (`{linearProjectId: agent}`) — each Linear project lands in one lane. Confirm a route exists for this project's Linear project before Phase 8, or issues mirror in unrouted and never dispatch.\n")
		b.WriteString("- Leads never touch Linear directly — they drive the mirrored task on the relay (`claim → start → review → done`); every transition writes back to the issue.\n\n")
	} else {
		b.WriteString("### 6a. Backlog board\n\n")
		b.WriteString("```\ncreate_board({ name: \"Backlog\", slug: \"backlog\", description: \"Main task board\", project: \"" + name + "\" })\n```\n\n")
	}

	b.WriteString("---\n\n")

	// Phase 7 — Verify & spawn
	b.WriteString("## Phase 7 — Verify & spawn workers\n\n")
	b.WriteString("### 7a. Verify everything\n\n")
	b.WriteString("Run checks:\n\n")
	b.WriteString("```\n")
	b.WriteString("list_agents({ project: \"" + name + "\" })\n")
	b.WriteString("list_teams({ project: \"" + name + "\" })\n")
	b.WriteString("list_profiles({ project: \"" + name + "\" })\n")
	b.WriteString("list_boards({ project: \"" + name + "\" })\n")
	b.WriteString("```\n\n")

	b.WriteString("### 7b. Spawn worker commands\n\n")
	b.WriteString("For **each non-CTO profile** you created, output a ready-to-paste `claude` command.\n\n")
	b.WriteString("Use this exact template for each worker (replace `<SLUG>`, `<ROLE>`, `<NAME>`):\n\n")
	b.WriteString("```bash\nclaude -w --dangerously-skip-permissions \\\n")
	b.WriteString("  \"You are the <ROLE> of " + name + ". Boot sequence:\n")
	b.WriteString("  1. register_agent({ name: '<SLUG>', project: '" + name + "', profile_slug: '<SLUG>', reports_to: 'cto', cwd: '$PWD' })  // cwd REQUIRED — binds your session so real per-turn tokens attribute to you\n")
	b.WriteString("  2. get_session_context() — read everything: profile, project memories, tasks, unread messages\n")
	b.WriteString("  3. Research the technologies and patterns mentioned in your context using web search. Get up to speed.\n")
	b.WriteString("  4. set_memory() to persist your research findings in the relay (scope: 'agent', key: 'onboarding-research')\n")
	b.WriteString("  5. send_message({ to: 'cto', type: 'notification', subject: 'Ready', content: '<NAME> onboarded and ready for tasks.' })\n")
	b.WriteString("  6. Check your inbox and the board. Start working.\"\n")
	b.WriteString("```\n\n")
	b.WriteString("Output one command per profile. The user copies each into a separate terminal.\n\n")

	b.WriteString("### 7c. Report\n\n")
	b.WriteString("Summarize to the user:\n\n")
	b.WriteString("- **Project**: name\n")
	b.WriteString("- **Memories**: keys stored\n")
	b.WriteString("- **Teams**: list with types\n")
	b.WriteString("- **Profiles**: list with roles\n")
	if linearMode {
		b.WriteString("- **Work**: routed from Linear (mirror dispatches on a *started* transition)\n")
	} else {
		b.WriteString("- **Board**: ready for tasks\n")
	}
	b.WriteString("- **CTO**: registered, executive, broadcast enabled\n")
	b.WriteString("- **Spawn commands**: listed above, ready to paste\n\n")
	b.WriteString("---\n\n")

	// Phase 8 — Sprint planning
	b.WriteString("## Phase 8 — Plan the first two sprints\n\n")
	b.WriteString("Now that the colony is configured, plan the work.\n\n")
	b.WriteString("Based on the codebase analysis and current state of the project:\n\n")
	if linearMode {
		b.WriteString("Tasks are authored in **Linear** (the SSOT), not dispatched on the relay. For each sprint item, create a Linear issue in your team, **set its Linear project so `linear_routing` lands it in the right lane**, and move it into a *started* state — that transition is what mirrors it into the relay and dispatches it to the routed agent.\n\n")
		b.WriteString("### Sprint 1 (immediate priorities)\n")
		b.WriteString("Author 3-6 issues for the most impactful work to do right now. Title + description (with acceptance criteria), routed project, priority.\n\n")
		b.WriteString("### Sprint 2 (next up)\n")
		b.WriteString("Author 3-6 more issues for the next wave. These can depend on Sprint 1 outputs.\n\n")
		b.WriteString("Spread work across lanes by skill — don't overload one agent. Do NOT call `dispatch_task` here; in mirror mode it creates an orphan native task the lead won't see alongside Linear work.\n\n")
	} else {
		b.WriteString("### Sprint 1 (immediate priorities)\n")
		b.WriteString("Create 3-6 tasks for the most impactful work to do right now:\n\n")
		b.WriteString("```\ndispatch_task({\n  title: \"<task title>\",\n  description: \"<what to do and acceptance criteria>\",\n  profile: \"<profile-slug>\",\n  priority: \"<p0-p3>\",\n  board_id: \"<backlog board ID>\",\n  project: \"" + name + "\"\n})\n```\n\n")
		b.WriteString("### Sprint 2 (next up)\n")
		b.WriteString("Create 3-6 more tasks for the next wave of work. These can depend on Sprint 1 outputs.\n\n")
		b.WriteString("Assign profiles based on the skills needed. Distribute work across teams — don't overload one profile.\n\n")
	}

	if interactive {
		b.WriteString("**CHECKPOINT:** Present the sprint plan to the user before dispatching tasks. Wait for approval.\n\n")
	}

	b.WriteString("---\n\n")

	// Suite — propose the rest of the OSS toolchain
	b.WriteString("## Optional — the rest of the suite\n\n")
	b.WriteString("wrai.th is the **orchestration** layer of a four-part OSS suite for running AI coding agents in production. The fleet you just stood up gets sharper with the others installed — propose them to the user:\n\n")
	b.WriteString("- **[trovex](https://trovex.dev)** — *context*: serve agents the one canonical doc per query instead of rereading the repo (~60% fewer tokens per lookup). Pairs with the memories you stored in Phase 4.\n")
	b.WriteString("- **[yoru](https://github.com/TsukumoHQ/yoru)** — *observability*: session receipts of what each agent actually did. Pairs with the activity hooks from Phase 1.\n")
	b.WriteString("- **[dokan](https://github.com/TsukumoHQ/dokan)** — *deterministic execution*: run the agent's settled, repeatable work as scripts in clean containers — no model in the loop, no token burn.\n\n")
	b.WriteString("Each ships its own `install.sh`; point the user at the repo for the current one-liner. They're independent — install only what the project needs.\n\n")

	b.WriteString("---\n\n")
	if linearMode {
		b.WriteString("**Setup complete.** Paste the spawn commands from Phase 7 in separate terminals to deploy your workers. They pick up tasks dispatched from Linear (via the mirror) automatically.\n")
	} else {
		b.WriteString("**Setup complete.** Paste the spawn commands from Phase 7 in separate terminals to deploy your workers. They pick up tasks from the board automatically.\n")
	}

	return b.String()
}

// --- Find profiles by skill ---

// --- Session context ---

// buildSessionContext builds the boot payload. Pass minimal=true (WRAITH R1) for
// the lean shape: agent + pending_tasks + unread_messages + cross_project_unread
// only — no profile, conversations, memories, or decisions (each fetched on
// demand). Default (omitted) is the full shape. Variadic so the many existing
// three-arg callers keep compiling.
func (h *Handlers) buildSessionContext(project, agentName string, profileSlug *string, minimal ...bool) map[string]any {
	lean := len(minimal) > 0 && minimal[0]
	result := map[string]any{}

	// knowledge_rev: the knowledge_log head at boot, the agent's starting
	// cursor for knowledge_delta (design af783f93 §5.2). RO; kept when lean.
	if kd, err := h.db.KnowledgeDelta(project, math.MaxInt64, false); err == nil {
		result["knowledge_rev"] = kd.HeadRev
	}

	// Profile (full only).
	if !lean && profileSlug != nil && *profileSlug != "" {
		profile, err := h.db.GetProfile(project, *profileSlug)
		if err == nil && profile != nil {
			// Skills is an unbounded raw JSON array; project it so a large profile
			// can't dominate the boot payload (WRAITH-1).
			result["profile"] = projectProfile(profile)
		}
	}

	// Tasks — project through paper's Def. 7 (Budget Projection) to bound
	// session_context payload. Full task bodies are fetched via get_task(id).
	assignedToMe, dispatchedByMe, _ := h.db.GetAgentTasks(project, agentName)
	if assignedToMe == nil {
		assignedToMe = []models.Task{}
	}
	if dispatchedByMe == nil {
		dispatchedByMe = []models.Task{}
	}
	result["pending_tasks"] = map[string]any{
		// assigned_to_me: selfList=true drops the self-redundant
		// profile_slug/assigned_to (WRAITH R2). dispatched_by_me keeps both.
		"assigned_to_me":   projectTasks(assignedToMe, 8000, true),
		"dispatched_by_me": projectTasks(dispatchedByMe, 3000),
	}

	// Unread messages — projected through Def. 7 so verbose alert bodies
	// (Prometheus/GlitchTip digests ~4k chars each) can't blow up the boot
	// payload. Content is preview-truncated; full bodies via get_inbox(full_content=true).
	unread, err := h.db.GetInbox(project, agentName, true, 50)
	if err != nil || unread == nil {
		unread = []models.Message{}
	}
	// Policy messages get their own block (below); keep them out of the
	// soft-budgeted unread list so non-policy selection is unchanged.
	nonPolicy := make([]models.Message, 0, len(unread))
	for _, m := range unread {
		if m.Type != db.PolicyType {
			nonPolicy = append(nonPolicy, m)
		}
	}
	projected := projectMessages(nonPolicy, sessionUnreadBudget, agentName)
	result["unread_messages"] = projected
	if len(projected) < len(nonPolicy) {
		result["unread_omitted"] = len(nonPolicy) - len(projected)
	}

	// Unacked policies (task adefc1f4): outside the soft unread budget, inside
	// the hard ceiling that the unread block already partly used.
	if policies, err := h.db.UnackedPolicies(project, agentName); err == nil && len(policies) > 0 {
		used := 0
		for _, s := range projected {
			used += messageSummaryBytes(s)
		}
		result["policies"] = projectPolicies(policies, sessionUnreadBudget*budgetHardMultiplier-used, agentName)
	}

	// Cross-project unread rollup (T4): a multi-project/executive agent gets a
	// compact {project: {unread, p0}} for EVERY other namespace it has mail in,
	// so a P0 in a third project is visible at boot without a blind search. Counts
	// only (no bodies) — respects the payload ceiling (WRAITH-1). Omitted when the
	// agent has no unread elsewhere.
	if rollup, err := h.db.CrossProjectUnread(agentName, project); err == nil && len(rollup) > 0 {
		result["cross_project_unread"] = rollup
	}

	// Minimal mode (WRAITH R1) stops here: agent + tasks + unread + cross-project
	// only. Profile, conversations, memories, and decisions are dropped from boot
	// (each reachable on demand via its own tool) so a re-register costs <1.5 KB.
	if lean {
		// A minimal boot serves no memory: record the empty set so the basis
		// says so (a no-op when the head is already empty or absent).
		h.captureBoot(result, project, agentName, db.SnapshotBootMinimal, nil)
		enforceSessionPayloadCeiling(result)
		return result
	}

	// Active conversations — capped in count and title bytes; v1.9.0 injected
	// these raw (30 rows, no byte cap), a primary source of oversized payloads.
	convs, err := h.db.ListConversations(project, agentName)
	if err != nil || convs == nil {
		convs = []models.ConversationSummary{}
	}
	projectedConvs := projectConversations(convs, sessionConversationMax)
	result["active_conversations"] = projectedConvs
	if len(projectedConvs) < len(convs) {
		result["active_conversations_omitted"] = len(convs) - len(projectedConvs)
	}

	// Relevant memories — cross-scope boot view (global + project + own
	// agent-scope; plain ListMemories filters agent_name on all scopes and
	// would hide other agents' shared memories), projected through Def. 7
	// with constraints-layer bypass. Full values via get_memory(key).
	memories, err := h.db.ListBootMemories(project, agentName, 50)
	if err != nil || memories == nil {
		memories = []models.Memory{}
	}
	// Decisions get a dedicated section below, so drop layer="decision" from the
	// generic memory view — never let the memory budget crowd out settled calls.
	kept := memories[:0]
	for _, m := range memories {
		if m.Layer != "decision" {
			kept = append(kept, m)
		}
	}
	memories = kept
	projectedMems := projectMemories(memories, sessionMemoryBudget)
	h.markContested(projectedMems)
	result["relevant_memories"] = projectedMems
	served := make([]string, 0, len(projectedMems)+sessionDecisionMax)
	for _, m := range projectedMems {
		served = append(served, m.id)
	}
	if len(projectedMems) < len(memories) {
		result["memories_omitted"] = len(memories) - len(projectedMems)
	}

	// Accepted decisions — the settled-calls set (TSU-51), ALWAYS surfaced so a
	// new agent reads them before re-litigating. Bounded; full text via
	// recall_decisions / get_memory(key).
	if decs, derr := h.db.ListDecisions(project); derr == nil && len(decs) > 0 {
		// Count omitted from the PROJECTED result, not the count cap: the byte
		// budget can drop decisions below sessionDecisionMax, and an agent that
		// sees no overflow signal would silently miss accepted decisions.
		projectedDecs := projectDecisions(decs, sessionDecisionMax)
		result["decisions"] = projectedDecs
		for _, dsum := range projectedDecs {
			served = append(served, dsum.id)
		}
		if len(projectedDecs) < len(decs) {
			result["decisions_omitted"] = len(decs) - len(projectedDecs)
		}
	}

	// Vault/doc context is served externally (the doc-context host), not injected here.

	// Consumption snapshot (design 54e529d8): exactly the ids served above,
	// post-projection. Zero writes when the set equals the agent's head.
	h.captureBoot(result, project, agentName, db.SnapshotBoot, served)

	// Last-resort ceiling: if a P0 flood bypassed the per-section budgets and the
	// whole payload still exceeds the tool token cap, collapse conversations and
	// flag it — the "boot in one call" tool must never blow the cap (WRAITH-1).
	enforceSessionPayloadCeiling(result)

	return result
}

// consumptionCaptureErrors counts boot/recall captures that failed. A failed
// capture never fails the boot or the recall; it only loses the record.
var consumptionCaptureErrors atomic.Int64

// captureBoot records the served set as the agent's consumption snapshot and
// stamps the resulting basis on the boot payload. Best-effort: an error is
// logged and counted, and the payload is returned without a basis.
func (h *Handlers) captureBoot(result map[string]any, project, agent, kind string, ids []string) {
	head, _, err := h.db.RecordSnapshot(project, agent, "", kind, ids)
	if err != nil {
		consumptionCaptureErrors.Add(1)
		log.Printf("consumption: boot capture %s/%s: %v", project, agent, err)
		return
	}
	if head != nil {
		result["basis"] = head.Basis()
	}
}

// recallBufferCap bounds the ids held between flushes across all agents;
// beyond it recalls are dropped (counted), never blocking the read path.
const recallBufferCap = 4096

// consumptionFlushInterval is the recall flush cadence (the outbox sweeper's);
// retention pruning runs every consumptionPruneEvery ticks (~1 min).
const (
	consumptionFlushInterval = 1500 * time.Millisecond
	consumptionPruneEvery    = 40
)

// recallBuffer holds recalled memory ids per agent until the next flush.
type recallBuffer struct {
	mu      sync.Mutex
	ids     map[db.RecallKey]map[string]struct{}
	n       int
	dropped atomic.Int64
}

// record adds the ids an agent was just served by a recall. In memory only.
func (b *recallBuffer) record(project, agent string, ids []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ids == nil {
		b.ids = map[db.RecallKey]map[string]struct{}{}
	}
	k := db.RecallKey{Project: project, Agent: agent}
	set := b.ids[k]
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, held := set[id]; held {
			continue
		}
		if b.n >= recallBufferCap {
			b.dropped.Add(1)
			continue
		}
		if set == nil {
			set = map[string]struct{}{}
			b.ids[k] = set
		}
		set[id] = struct{}{}
		b.n++
	}
}

// drain empties the buffer and returns its content.
func (b *recallBuffer) drain() map[db.RecallKey][]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.n == 0 {
		return nil
	}
	out := make(map[db.RecallKey][]string, len(b.ids))
	for k, set := range b.ids {
		for id := range set {
			out[k] = append(out[k], id)
		}
	}
	b.ids, b.n = nil, 0
	return out
}

// flushRecalls writes the buffered recalls in one tx (none when empty).
func (h *Handlers) flushRecalls() {
	batch := h.recalls.drain()
	if len(batch) == 0 {
		return
	}
	if _, err := h.db.RecordRecallBatch(batch); err != nil {
		consumptionCaptureErrors.Add(1)
		log.Printf("consumption: recall flush: %v", err)
	}
}

// flushConsumption flushes buffered recalls every consumptionFlushInterval and
// prunes expired snapshots every consumptionPruneEvery ticks. On Close it
// flushes what is left, then exits.
func (h *Handlers) flushConsumption() {
	defer close(h.consumeDone)
	ticker := time.NewTicker(consumptionFlushInterval)
	defer ticker.Stop()
	ticks := 0
	for {
		select {
		case <-ticker.C:
			h.flushRecalls()
			if ticks++; ticks%consumptionPruneEvery == 0 {
				retention := h.db.SettingDuration("consumption_retention", 30*24*time.Hour, 7*24*time.Hour, 365*24*time.Hour)
				if _, err := h.db.PruneConsumption(retention, time.Now()); err != nil {
					log.Printf("consumption: prune: %v", err)
				}
			}
		case <-h.stopCh:
			h.flushRecalls()
			return
		}
	}
}

// --- Soul RAG ---

// --- Teams + Orgs Handlers ---
