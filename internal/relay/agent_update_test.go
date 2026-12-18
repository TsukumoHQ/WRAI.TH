package relay

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"agent-relay/internal/db"
	"agent-relay/internal/models"
)

// Task eed09e2b: update_agent / PATCH /api/agents/{name} changes only the
// fields sent; GET /api/agents exposes interest_tags + max_context_bytes.

func strp(s string) *string { return &s }

// seedFullAgent registers bot-a in p1 with every patchable field set, plus a
// team membership, an executive flag and a session id, and returns the row.
func seedFullAgent(t *testing.T, d *db.DB) models.Agent {
	t.Helper()
	if _, _, err := d.RegisterAgent("p1", "lead", "lead", "", nil, nil, false, nil, "[]", 0, db.RegisterOptions{}); err != nil {
		t.Fatalf("register lead: %v", err)
	}
	if _, _, err := d.RegisterAgent("p1", "founder", "founder", "", nil, nil, true, nil, "[]", 0, db.RegisterOptions{}); err != nil {
		t.Fatalf("register founder: %v", err)
	}
	a, _, err := d.RegisterAgent("p1", "bot-a", "backend dev", "owns the db layer", strp("lead"), strp("backend"),
		true, strp("sess-1"), `["go","sqlite"]`, 9000,
		db.RegisterOptions{ReportsToSet: true, ProfileSlugSet: true, IsExecutiveSet: true, SessionIDSet: true})
	if err != nil {
		t.Fatalf("register bot-a: %v", err)
	}
	team, err := d.CreateTeam("Core", "core", "p1", "", "regular", nil, nil)
	if err != nil {
		t.Fatalf("create team: %v", err)
	}
	if err := d.AddTeamMember(team.ID, "bot-a", "p1", "member"); err != nil {
		t.Fatalf("add member: %v", err)
	}
	return *a
}

func teamsOf(t *testing.T, d *db.DB, project, name string) []string {
	t.Helper()
	ms, err := d.GetAllTeamMemberships()
	if err != nil {
		t.Fatalf("memberships: %v", err)
	}
	var out []string
	for _, m := range ms {
		if m.Project == project && m.AgentName == name {
			out = append(out, m.TeamSlug+":"+m.Role)
		}
	}
	return out
}

func mustAgent(t *testing.T, d *db.DB, name string) models.Agent {
	t.Helper()
	a, err := d.GetAgent("p1", name)
	if err != nil || a == nil {
		t.Fatalf("get %s: %v (%v)", name, a, err)
	}
	return *a
}

// AC1: PATCH reports_to leaves role, description, interest_tags,
// max_context_bytes, profile_slug and team memberships unchanged.
func TestAPIPatchAgentChangesOnlyReportsTo(t *testing.T) {
	r := testRelay(t)
	before := seedFullAgent(t, r.DB)
	teamsBefore := teamsOf(t, r.DB, "p1", "bot-a")

	w := doAPI(r, http.MethodPatch, "/agents/bot-a?project=p1", `{"reports_to":"founder"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("patch: want 200, got %d (%s)", w.Code, w.Body.String())
	}
	if got := decodeJSON(t, w)["changed"]; !reflect.DeepEqual(got, []any{"reports_to"}) {
		t.Errorf("changed = %v, want [reports_to]", got)
	}

	after := mustAgent(t, r.DB, "bot-a")
	if after.ReportsTo == nil || *after.ReportsTo != "founder" {
		t.Fatalf("reports_to = %v, want founder", after.ReportsTo)
	}
	want := before
	want.ReportsTo = after.ReportsTo
	if !reflect.DeepEqual(after, want) {
		t.Errorf("other fields changed:\nbefore %+v\nafter  %+v", before, after)
	}
	if got := teamsOf(t, r.DB, "p1", "bot-a"); !reflect.DeepEqual(got, teamsBefore) {
		t.Errorf("teams = %v, want %v", got, teamsBefore)
	}
}

// AC2: the same through the MCP tool, called as founder via call_tool (the
// wrapped handler, identity guard included).
func TestUpdateAgentMCPAsFounder(t *testing.T) {
	r := testRelay(t)
	h := r.Handlers
	before := seedFullAgent(t, r.DB)
	teamsBefore := teamsOf(t, r.DB, "p1", "bot-a")

	res, err := h.HandleCallTool(context.Background(), call(map[string]any{
		"tool": "update_agent",
		"args": map[string]any{"as": "founder", "project": "p1", "name": "bot-a", "reports_to": "founder"},
	}))
	if err != nil {
		t.Fatalf("call_tool: %v", err)
	}
	data := parseJSON(t, res)
	if got := data["changed"]; !reflect.DeepEqual(got, []any{"reports_to"}) {
		t.Errorf("changed = %v, want [reports_to]", got)
	}

	after := mustAgent(t, r.DB, "bot-a")
	want := before
	want.ReportsTo = strp("founder")
	if !reflect.DeepEqual(after, want) {
		t.Errorf("update_agent changed more than reports_to:\nbefore %+v\nafter  %+v", before, after)
	}
	if got := teamsOf(t, r.DB, "p1", "bot-a"); !reflect.DeepEqual(got, teamsBefore) {
		t.Errorf("teams = %v, want %v", got, teamsBefore)
	}
}

// AC3: absent = kept, explicit empty = cleared, unknown agent = 404.
func TestAgentPatchAbsentKeptEmptyCleared(t *testing.T) {
	r := testRelay(t)
	before := seedFullAgent(t, r.DB)

	w := doAPI(r, http.MethodPatch, "/agents/bot-a?project=p1",
		`{"description":"","profile_slug":null,"interest_tags":"","max_context_bytes":0}`)
	if w.Code != http.StatusOK {
		t.Fatalf("patch: want 200, got %d (%s)", w.Code, w.Body.String())
	}
	after := mustAgent(t, r.DB, "bot-a")
	if after.Description != "" || after.ProfileSlug != nil || after.InterestTags != "[]" || after.MaxContextBytes != db.DefaultMaxContextBytes {
		t.Errorf("sent-empty fields not cleared: %+v", after)
	}
	if after.Role != before.Role || after.ReportsTo == nil || *after.ReportsTo != "lead" ||
		!after.IsExecutive || after.SessionID == nil || *after.SessionID != "sess-1" {
		t.Errorf("absent fields not kept: before %+v after %+v", before, after)
	}

	// Values set over MCP: a native tag array and a number.
	h := r.Handlers
	res, _ := h.HandleUpdateAgent(context.Background(), call(map[string]any{
		"project": "p1", "name": "bot-a", "role": "", "interest_tags": []any{"ops"}, "max_context_bytes": float64(4096),
	}))
	parseJSON(t, res)
	after = mustAgent(t, r.DB, "bot-a")
	if after.Role != "" || after.InterestTags != `["ops"]` || after.MaxContextBytes != 4096 {
		t.Errorf("mcp patch: %+v", after)
	}

	// Unknown agent: 404 over REST, NOT_FOUND over MCP.
	w = doAPI(r, http.MethodPatch, "/agents/ghost?project=p1", `{"role":"x"}`)
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown agent: want 404, got %d (%s)", w.Code, w.Body.String())
	}
	if msg := expectError(t, result(h.HandleUpdateAgent(context.Background(), call(map[string]any{
		"project": "p1", "name": "ghost", "role": "x",
	})))); !strings.Contains(msg, "NOT_FOUND") {
		t.Errorf("mcp unknown agent: %s", msg)
	}

	// A tombstoned agent is not updatable.
	if err := r.DB.DeleteAgent("p1", "lead"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if w = doAPI(r, http.MethodPatch, "/agents/lead?project=p1", `{"role":"x"}`); w.Code != http.StatusNotFound {
		t.Errorf("deleted agent: want 404, got %d", w.Code)
	}
}

// Unknown field and malformed values are 400 / INVALID_ARGUMENT and write nothing.
func TestAgentPatchRejectsBadInput(t *testing.T) {
	r := testRelay(t)
	before := seedFullAgent(t, r.DB)

	for _, body := range []string{
		`{"role":"x","is_executive":false}`, // unknown field
		`{}`,                                // nothing to update
		`{"role":5}`,
		`{"interest_tags":"not json"}`,
		`{"interest_tags":[1,2]}`,
		`{"max_context_bytes":-1}`,
		`{"max_context_bytes":1.5}`,
		`{"reports_to":"bot-a"}`, // self
		`{"reports_to":"x@nowhere"}`,
		`[]`,
	} {
		w := doAPI(r, http.MethodPatch, "/agents/bot-a?project=p1", body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %d (%s)", body, w.Code, w.Body.String())
		}
	}
	if after := mustAgent(t, r.DB, "bot-a"); !reflect.DeepEqual(after, before) {
		t.Errorf("a refused patch wrote: before %+v after %+v", before, after)
	}

	msg := expectError(t, result(r.Handlers.HandleUpdateAgent(context.Background(), call(map[string]any{
		"project": "p1", "name": "bot-a", "is_service": true,
	}))))
	if !strings.Contains(msg, "INVALID_ARGUMENT") || !strings.Contains(msg, "is_service") {
		t.Errorf("mcp unknown field: %s", msg)
	}
}

// AC4: GET /api/agents (and /api/agents/all) carry interest_tags and
// max_context_bytes.
func TestAPIGetAgentsExposesBudgetFields(t *testing.T) {
	r := testRelay(t)
	seedFullAgent(t, r.DB)

	for _, path := range []string{"/agents?project=p1", "/agents/all"} {
		w := doAPI(r, http.MethodGet, path, "")
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, w.Code)
		}
		bot := findAgent(decodeJSONArray(t, w), "bot-a")
		if bot == nil {
			t.Fatalf("%s: bot-a missing", path)
		}
		if bot["interest_tags"] != `["go","sqlite"]` || bot["max_context_bytes"] != float64(9000) {
			t.Errorf("%s: interest_tags=%v max_context_bytes=%v", path, bot["interest_tags"], bot["max_context_bytes"])
		}
	}
}

// Gate r1 finding 1: a body "project" is a routing param. Present but not a
// usable string (number, null, blank) is 400 and nothing is written: the
// write never falls back to the default namespace the caller never named. A
// body project that disagrees with ?project= is 400 too.
func TestAPIPatchAgentBodyProjectRefusedNotDropped(t *testing.T) {
	r := testRelay(t)
	seedFullAgent(t, r.DB)
	def, _, err := r.DB.RegisterAgent("default", "bot-a", "default role", "", nil, nil, false, nil, "[]", 0, db.RegisterOptions{})
	if err != nil {
		t.Fatalf("register default bot-a: %v", err)
	}
	p1Before := mustAgent(t, r.DB, "bot-a")

	for _, tc := range []struct{ path, body string }{
		{"/agents/bot-a", `{"project":5,"role":"patched"}`},
		{"/agents/bot-a", `{"project":null,"role":"patched"}`},
		{"/agents/bot-a", `{"project":"  ","role":"patched"}`},
		{"/agents/bot-a", `{"project":["p1"],"role":"patched"}`},
		{"/agents/bot-a?project=default", `{"project":"p1","role":"patched"}`},
	} {
		w := doAPI(r, http.MethodPatch, tc.path, tc.body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s %s: want 400, got %d (%s)", tc.path, tc.body, w.Code, w.Body.String())
		}
	}
	if got, _ := r.DB.GetAgent("default", "bot-a"); got == nil || got.Role != def.Role {
		t.Errorf("default-namespace bot-a was written: %+v", got)
	}
	if after := mustAgent(t, r.DB, "bot-a"); !reflect.DeepEqual(after, p1Before) {
		t.Errorf("p1 bot-a was written: before %+v after %+v", p1Before, after)
	}

	// A usable body project (no ?project=, or the same one) still routes.
	for _, path := range []string{"/agents/bot-a", "/agents/bot-a?project=P1"} {
		w := doAPI(r, http.MethodPatch, path, `{"project":"p1","role":"patched"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: want 200, got %d (%s)", path, w.Code, w.Body.String())
		}
	}
	if got := mustAgent(t, r.DB, "bot-a"); got.Role != "patched" {
		t.Errorf("p1 role = %q, want patched", got.Role)
	}
	if got, _ := r.DB.GetAgent("default", "bot-a"); got == nil || got.Role != def.Role {
		t.Errorf("default-namespace bot-a changed by a p1 patch: %+v", got)
	}
}

// Gate r1 finding 2: update_agent usage is attributed like sleep_agent /
// send_message (resolveAgent: lowercased `as`, else the connection identity),
// never to a raw mixed-case `as` or an empty bucket.
func TestUpdateAgentTokenUsageAttributedToResolvedAgent(t *testing.T) {
	r := testRelay(t)
	h := r.Handlers
	seedFullAgent(t, r.DB)

	if _, err := h.HandleUpdateAgent(context.Background(), call(map[string]any{
		"as": "Founder", "project": "p1", "name": "bot-a", "role": "r1",
	})); err != nil {
		t.Fatalf("update as=Founder: %v", err)
	}
	ctx := context.WithValue(context.Background(), agentNameKey, "lead")
	if _, err := h.HandleUpdateAgent(ctx, call(map[string]any{
		"project": "p1", "name": "bot-a", "role": "r2",
	})); err != nil {
		t.Fatalf("update from connection identity: %v", err)
	}
	h.Close() // flush the batched token records

	rows, err := r.DB.GetTokenUsageByAgent("p1", "1970-01-01T00:00:00Z")
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	got := map[string]bool{}
	for _, row := range rows {
		got[row.Key] = true
	}
	if !got["founder"] || !got["lead"] || got["Founder"] || got[""] {
		t.Errorf("usage buckets = %v, want founder + lead only", got)
	}
}
