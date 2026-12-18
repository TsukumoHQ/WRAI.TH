package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"agent-relay/internal/db"
	"agent-relay/internal/models"

	"github.com/mark3labs/mcp-go/mcp"
)

// update_agent / PATCH /api/agents/{name} (task eed09e2b): change some fields of
// an existing agent without touching the rest. register_agent cannot do this: a
// re-register is a respawn, so it rewrites role, description, interest_tags and
// max_context_bytes from whatever the call carries (blank when omitted). Here a
// field absent from the request keeps its stored value, a field sent empty
// (""/null, or 0 for max_context_bytes) is cleared, and a field the relay does
// not know is refused.

// agentPatchFields are the fields update_agent may change, in response order.
var agentPatchFields = []string{"reports_to", "role", "description", "profile_slug", "interest_tags", "max_context_bytes"}

var agentPatchFieldSet = func() map[string]bool {
	m := make(map[string]bool, len(agentPatchFields))
	for _, f := range agentPatchFields {
		m[f] = true
	}
	return m
}()

// parseAgentPatch turns the request's fields into a db.AgentPatch. raw holds
// the request object; keys in meta (routing: as, project, name) are skipped.
// It returns the patch, the names of the fields it sets (sorted), and a
// non-empty error message for a 400 / INVALID_ARGUMENT.
func (h *Handlers) parseAgentPatch(project, name string, raw map[string]any, meta map[string]bool) (db.AgentPatch, []string, string) {
	var p db.AgentPatch
	var changed []string
	var unknown []string
	for k := range raw {
		if !meta[k] && !agentPatchFieldSet[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return p, nil, fmt.Sprintf("unknown field(s) %s: update_agent changes only %s", strings.Join(unknown, ", "), strings.Join(agentPatchFields, ", "))
	}
	str := func(field string) (*string, string) {
		v, ok := raw[field]
		if !ok {
			return nil, ""
		}
		switch s := v.(type) {
		case nil:
			empty := ""
			return &empty, ""
		case string:
			return &s, ""
		default:
			return nil, fmt.Sprintf("%s must be a string (empty string or null clears it)", field)
		}
	}
	for _, field := range agentPatchFields {
		if _, ok := raw[field]; !ok {
			continue
		}
		changed = append(changed, field)
		switch field {
		case "reports_to":
			s, msg := str(field)
			if msg != "" {
				return p, nil, msg
			}
			v := strings.ToLower(strings.TrimSpace(*s))
			if strings.Contains(v, "@") {
				q, err := h.qualifyReportsTo(v, project)
				if err != "" {
					return p, nil, err
				}
				v = q
			}
			if v == name {
				return p, nil, fmt.Sprintf("reports_to %q: an agent cannot report to itself", v)
			}
			p.ReportsTo = &v
		case "role":
			s, msg := str(field)
			if msg != "" {
				return p, nil, msg
			}
			p.Role = s
		case "description":
			s, msg := str(field)
			if msg != "" {
				return p, nil, msg
			}
			p.Description = s
		case "profile_slug":
			s, msg := str(field)
			if msg != "" {
				return p, nil, msg
			}
			v := strings.ToLower(strings.TrimSpace(*s))
			p.ProfileSlug = &v
		case "interest_tags":
			tags, msg := parseInterestTags(raw[field])
			if msg != "" {
				return p, nil, msg
			}
			p.InterestTags = &tags
		case "max_context_bytes":
			n, msg := parseMaxContextBytes(raw[field])
			if msg != "" {
				return p, nil, msg
			}
			p.MaxContextBytes = &n
		}
	}
	if p.Empty() {
		return p, nil, "nothing to update: send at least one of " + strings.Join(agentPatchFields, ", ")
	}
	sort.Strings(changed)
	return p, changed, ""
}

// parseInterestTags accepts a JSON array of strings, either native or as its
// JSON text. ""/null/[] clear the tags. Returns the compact JSON text stored.
func parseInterestTags(v any) (string, string) {
	const bad = "interest_tags must be a JSON array of strings (empty string, null or [] clears it)"
	var tags []string
	switch t := v.(type) {
	case nil:
		return "[]", ""
	case string:
		if strings.TrimSpace(t) == "" {
			return "[]", ""
		}
		if err := json.Unmarshal([]byte(t), &tags); err != nil {
			return "", bad
		}
	case []any:
		for _, e := range t {
			s, ok := e.(string)
			if !ok {
				return "", bad
			}
			tags = append(tags, s)
		}
	default:
		return "", bad
	}
	if tags == nil {
		tags = []string{}
	}
	b, _ := json.Marshal(tags)
	return string(b), ""
}

// parseMaxContextBytes accepts a non-negative integer; 0, null and "" clear it
// back to the default budget.
func parseMaxContextBytes(v any) (int, string) {
	const bad = "max_context_bytes must be a non-negative integer (0, null or empty string resets it to the default)"
	var f float64
	switch t := v.(type) {
	case nil:
		return 0, ""
	case string:
		if strings.TrimSpace(t) == "" {
			return 0, ""
		}
		return 0, bad
	case float64:
		f = t
	case int:
		f = float64(t)
	case int64:
		f = float64(t)
	case json.Number:
		n, err := t.Float64()
		if err != nil {
			return 0, bad
		}
		f = n
	default:
		return 0, bad
	}
	if f < 0 || f != math.Trunc(f) || f > math.MaxInt32 {
		return 0, bad
	}
	return int(f), ""
}

// applyAgentPatch runs the update and the side effects every caller needs. It
// returns the stored agent, or nil when no live agent has that name.
func (h *Handlers) applyAgentPatch(project, name string, p db.AgentPatch) (*models.Agent, error) {
	agent, err := h.db.UpdateAgent(project, name, p)
	if err != nil || agent == nil {
		return agent, err
	}
	// The identity cache holds the agent row (inbox budget reads
	// max_context_bytes/interest_tags from it): drop it so the change is seen now.
	h.idCache.invalidate(project, name)
	h.events.Emit(MCPEvent{Type: "register", Action: "update", Agent: name, Project: project, Label: agent.Role})
	return agent, nil
}

// HandleUpdateAgent is the MCP update_agent tool.
func (h *Handlers) HandleUpdateAgent(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	project := h.resolveProject(ctx, req)
	name := strings.ToLower(strings.TrimSpace(req.GetString("name", "")))
	if name == "" {
		return validationError(CodeInvalidArgument, "name is required: the agent to update"), nil
	}
	patch, changed, msg := h.parseAgentPatch(project, name, req.GetArguments(), map[string]bool{"as": true, "project": true, "name": true})
	if msg != "" {
		return validationError(CodeInvalidArgument, msg), nil
	}
	agent, err := h.applyAgentPatch(project, name, patch)
	if err != nil {
		return toolResultError(fmt.Sprintf("failed to update agent: %v", err)), nil
	}
	if agent == nil {
		return validationError(CodeNotFound, fmt.Sprintf("agent %q not found in project %q", name, project)), nil
	}
	// Attribute usage like sleep_agent/send_message: lowercased `as`, else the
	// connection identity (never a raw "" or mixed-case bucket).
	return h.resultJSONTracked(project, resolveAgent(ctx, req), "update_agent", map[string]any{
		"agent":   agent,
		"changed": changed,
	})
}

func updateAgentTool() mcp.Tool {
	return mcp.NewTool(
		"update_agent",
		mcp.WithDescription("Change only the fields sent on an agent; the rest is kept. \"\"/null clears one."),
		asParam,
		projectParam,
		mcp.WithString("name", mcp.Required()),
		mcp.WithString("reports_to", mcp.Description("name or name@project")),
		mcp.WithString("role"),
		mcp.WithString("description"),
		mcp.WithString("profile_slug"),
		mcp.WithString("interest_tags", mcp.Description("JSON array")),
		mcp.WithNumber("max_context_bytes", mcp.Description("0 = default")),
	)
}
