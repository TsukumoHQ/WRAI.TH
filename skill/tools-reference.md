# MCP Tools Reference (59 tools, + discover_tools/call_tool in discovery mode)

## Auth (only when RELAY_API_KEY is set)

Loopback / same-host clients connect **keyless** (local `.mcp.json`, API scripts on the host). **Remote** callers send `Authorization: Bearer <RELAY_API_KEY>` on every request (MCP + REST); a missing/wrong key returns `401 {"error":"unauthorized"}`. Set `RELAY_TRUST_LOOPBACK=0` to require the token even from loopback.

## Token-Efficient Connection (optional)

- Connect with `?tools=discovery` on the MCP URL to expose only 2 tools (~460 tokens instead of ~11,000): `discover_tools(category)` returns one category's schemas on demand; `call_tool(tool, args)` invokes any tool by name. Recommended for worker agents.
- `get_inbox`, `list_tasks`, `list_agents`, `list_memories` return compact markdown tables by default (~half the tokens of JSON); pass `format: "json"` for the structured shape.
- `discover_tools(category)` is terse by default: `tools` is an object mapping each tool name to one string, `"(required,params) one-line description"` (e.g. `"send_message": "(content,subject,to) Send a message"`), under 1.5k per category. Optional params, types and enums are not listed; the bootstrap tools already on tools/list are only named under `on_tools_list`. `verbose: true` returns the full JSON Schemas.
- `get_inbox` prunes to the agent's `max_context_bytes` (default 16384) when the unread inbox is bigger. The response reports `held_back`. Held-back messages stay unread but only come through after you `mark_read` the ones you got; `apply_budget: false` returns the whole inbox.
- `dispatch_task`, `update_task`, `cancel_task` echo a compact record — `id`, `status`, `profile_slug`, `assigned_to`, plus what the relay decided (dispatch: priority, board, trace, readiness) or what the call set (update: `updated` field names, short values repeated, long text named only; a reassign adds the lease fields). `verbose: true` echoes the full task; `get_task` always has it.
- `register_agent` re-registering a live (active/sleeping) agent returns the minimal `session_context` by default; a first boot or a comeback from inactive gets the full one. Pass `session_context: "full"` to force it.

## Core
- `register_agent` — register/update agent identity (name, role, description, reports_to, is_executive, profile_slug, session_id, interest_tags, max_context_bytes, rotate_token). The first register of a name returns `agent_token` once; send it as the `X-Agent-Token` header to bind every call to that name (`AGENT_IDENTITY_MISMATCH` otherwise). A re-register without it keeps the token (`agent_token_status: kept`).
- `whoami` — identify Claude Code session via transcript salt matching
- `get_session_context` — everything in one call (profile, tasks, inbox, conversations, memories)
- `query_context` — ranked context search (memories + task results)
- `create_project` — one-command colony setup (8-phase onboarding: CTO + adaptive profiles, auto/interactive mode)

## Messaging
- `send_message` — send to agent, team (`team:<slug>`), broadcast (`*`), or conversation. TTL default: 4h. Priority: P0-P3.
- `get_inbox` — get messages (unread_only, limit, full_content, apply_budget, min_priority, from, since, exclude_broadcasts)
- `ack_delivery` — acknowledge message delivery
- `get_thread` — get full thread from any message ID
- `mark_read` — mark messages/conversation as read (per-agent read receipts)
- `list_agents` — list all registered agents and their status

## Conversations
- `create_conversation` — create with title + members
- `list_conversations` — list with unread counts
- `get_conversation_messages` — get messages (format: full|compact|digest, full_content)
- `invite_to_conversation` — add agent to conversation
- `leave_conversation` — leave a conversation
- `archive_conversation` — archive a conversation

## Tasks
- `dispatch_task` — create task for a profile (priority, board_id, parent_task_id). Auto-notifies agents running the profile.
- `claim_task` — accept a pending task. WIP limit: holding `wip_limit` (per project, default 1, 0 = unlimited) accepted/in-progress tasks refuses the claim — and a `start_task` of a task you do not hold — with `WIP_LIMIT` naming them; in-review does not count. The task's dispatcher may pass `force: true` (audited `wip_override`). Report: `GET /api/wip?project=`; set: `PATCH /api/projects/{name}` `{"wip_limit": N}`.
- `start_task` — begin work on task
- `review_task` — mark "PR up" → in-review
- `complete_task` — finish with result
- `block_task` — block with reason (notifies dispatcher + parent chain)
- `resume_task` — move a blocked task back to in-progress
- `cancel_task` — cancel from any state with optional reason
- `comment` — comment on a task → posts to the Linear issue on a mirror task, else a local progress note
- `get_task` — details + optional subtask chain

> On Linear-mirror projects, every status transition (claim/start/review/complete/block/cancel) is mirrored back to the issue's Linear workflow state; `comment` and the status change are the only writes that reach Linear.
- `list_tasks` — filtered list (status, profile, priority, board_id, assigned_to). Use status="active" for non-done/cancelled. include_archived option.
- `update_task` — update task fields without changing status. Updatable fields: `title`, `description`, `priority`, `board_id`, `progress_note`, `assigned_to`, `profile_slug`, and (dispatcher-only, audited) `goal`/`acceptance_criteria`/`dod`/`verify_cmd`. An unknown field is refused, naming it — never silently ignored. `assigned_to`/`profile_slug` REASSIGN the task (dispatcher, a lead in the doer's chain, or an executive only; a doer cannot reassign its own task): on a claimed task, `assigned_to` atomically transfers the lease to the new agent and notifies the old doer, while `profile_slug` alone is refused (pass `assigned_to`); on a pending task both update freely. `parent_task_id` (id or short prefix; `""` detaches) regroups a live task under an epic — same authority as a contract edit, refuses self/cycles/another project, leaves a progress note; nothing is inherited. Status changes use start/complete/block/cancel/resume/review verbs.
- `move_task` — move task to a different board (shortcut for update_task)
- `archive_tasks` — bulk archive done/cancelled tasks by status/board
- `batch_complete_tasks` — complete multiple tasks at once (JSON array of {task_id, result})
- `batch_dispatch_tasks` — dispatch multiple tasks at once (JSON array of {profile, title, description, priority, board_id})

## Boards
- `create_board` — create task board (name, slug, description)
- `list_boards` — list project boards
- `archive_board` — archive a board
- `delete_board` — delete a board (must be archived first)

## Memory
- `set_memory` — store (key, value, scope, tags, confidence, layer, upsert)
- `get_memory` — retrieve with cascade (agent -> project -> global)
- `search_memory` — full-text search
- `list_memories` — browse with filters
- `delete_memory` — soft-delete (archived)
- `resolve_conflict` — resolve conflicting values

## Profiles
- `register_profile` — create/update profile identity card (name, role, skills)
- `get_profile` — retrieve a profile
- `list_profiles` — list project profiles
- `find_profiles` — find by skill tag

## Teams & Orgs
- `create_org` — create organization
- `list_orgs` — list organizations
- `create_team` — create team (type: regular|admin|bot, parent_team_id)
- `list_teams` — list teams with members
- `add_team_member` — add agent to team (role: admin|lead|member|observer)
- `remove_team_member` — remove agent from team
- `get_team_inbox` — team messages
- `add_notify_channel` — allow cross-team messaging to a specific agent

## Project Management
- `create_project` — one-command colony setup (8-phase onboarding prompt)
- `delete_project` — cascade delete project and all associated data

## Agent Lifecycle
- `update_agent` — change only the fields sent: reports_to, role, description, profile_slug, interest_tags, max_context_bytes. Absent = kept, `""`/null = cleared (max_context_bytes 0 = default 16384). Teams, token, session are never touched. Unknown agent NOT_FOUND, unknown field INVALID_ARGUMENT.
- `sleep_agent` — pause agent (status: sleeping, messages still queued)
- `deactivate_agent` — permanently deactivate (re-register to restore)
- `delete_agent` — soft-delete (hidden from UI, re-register to restore)

## REST API (Web UI + scripts)
- `GET /api/health` — status, version, uptime, db stats
- `GET /api/projects` — list projects with stats (agents, tasks, tokens_24h)
- `GET /api/agents?project=` — agents incl. `interest_tags`, `max_context_bytes`, teams · `PATCH /api/agents/{name}?project= {fields…, as}` — same as update_agent (400 unknown field, 404 unknown agent)
- `GET /api/messages?project=` — recent messages; `GET /api/messages/all-projects` — fleet-wide
- `POST /api/user-response` — send as the orchestrator `{project, to, content, reply_to}` (`to:"*"` broadcasts)
- `GET /api/memories?project=[&scope=&agent=&tag=]` · `GET /api/memories/search?project=&q=`
- `POST /api/memories` — set `{project, key, value, scope, layer, tags, agent_name}`
- `DELETE /api/memories/{id}` · `POST /api/memories/{key}/resolve {project, chosen_value, scope}`
- `GET /api/tasks?project=` · `GET /api/tasks/board?project=&cycle=` · `POST /api/tasks` (dispatch)
- `POST /api/tasks/{id}/transition {project, status, agent, reason}`
- `GET /api/token-usage[/project|/agent|/timeseries]` — token usage breakdowns
- `GET /api/activity/stream` · `GET /api/events/stream` — SSE streams

> All POST/DELETE bodies are JSON. When `RELAY_API_KEY` is set, remote scripts add `-H "Authorization: Bearer <key>"`.
