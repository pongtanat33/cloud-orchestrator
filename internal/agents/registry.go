// Package agents accepts connections from Local Go Agents and keeps track of
// which tenant each belongs to.
//
// The agent dials in, but it is the MCP server: for every accepted socket the
// orchestrator is the MCP client and sends initialize.
package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"cloud-orchestrator/internal/planner"
)

// callTimeout is a little longer than the agent's own limit for extracting a
// document, so that the agent's more precise error arrives first.
const callTimeout = 130 * time.Second

// connection is one agent with a completed MCP handshake.
type connection struct {
	tenantID, agentID string
	since             time.Time
	session           *mcp.ClientSession
	tools             []*mcp.Tool
	close             func() error // closes the socket
}

// Registry holds the live agent connections of every tenant. It is per
// process: an agent is only reachable from the instance it connected to.
type Registry struct {
	mu      sync.RWMutex
	tenants map[string]map[string]*connection // tenant id -> agent id
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{tenants: map[string]map[string]*connection{}}
}

// add registers c. A previous connection of the same agent is closed: after a
// network failure the agent is back before the old socket has timed out.
func (r *Registry) add(c *connection) {
	r.mu.Lock()
	byAgent := r.tenants[c.tenantID]
	if byAgent == nil {
		byAgent = map[string]*connection{}
		r.tenants[c.tenantID] = byAgent
	}
	old := byAgent[c.agentID]
	byAgent[c.agentID] = c
	r.mu.Unlock()
	if old != nil {
		_ = old.close()
	}
}

// remove forgets c unless a newer connection already took its place.
func (r *Registry) remove(c *connection) {
	r.mu.Lock()
	defer r.mu.Unlock()
	byAgent := r.tenants[c.tenantID]
	if byAgent[c.agentID] != c {
		return
	}
	delete(byAgent, c.agentID)
	if len(byAgent) == 0 {
		delete(r.tenants, c.tenantID)
	}
}

// connections returns a tenant's connections ordered by agent id.
func (r *Registry) connections(tenantID string) []*connection {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []*connection
	for _, c := range r.tenants[tenantID] {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b *connection) int { return strings.Compare(a.agentID, b.agentID) })
	return out
}

// CloseAll disconnects every agent, for shutdown.
func (r *Registry) CloseAll() {
	r.mu.RLock()
	var all []*connection
	for _, byAgent := range r.tenants {
		for _, c := range byAgent {
			all = append(all, c)
		}
	}
	r.mu.RUnlock()
	for _, c := range all {
		_ = c.close()
	}
}

// Status describes a connected agent.
type Status struct {
	AgentID        string    `json:"agent_id"`
	ConnectedSince time.Time `json:"connected_since"`
	Tools          []string  `json:"tools"`
}

// Connected lists a tenant's connected agents.
func (r *Registry) Connected(tenantID string) []Status {
	out := []Status{}
	for _, c := range r.connections(tenantID) {
		st := Status{AgentID: c.agentID, ConnectedSince: c.since, Tools: []string{}}
		for _, t := range c.tools {
			st.Tools = append(st.Tools, t.Name)
		}
		out = append(out, st)
	}
	return out
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// Tools implements planner.Source with the tools of the caller's agents. When a
// tenant has several agents, tool names get the agent id as a suffix.
// Website visitors get them only when the tenant allowed it.
func (r *Registry) Tools(_ context.Context, caller planner.Caller) ([]planner.Tool, error) {
	if caller.Visitor && !caller.AgentTools {
		return nil, nil
	}
	conns := r.connections(caller.TenantID)
	var tools []planner.Tool
	for _, c := range conns {
		for _, t := range c.tools {
			pt := planner.Tool{
				Name: t.Name, Description: t.Description, Parameters: t.InputSchema, Route: planner.RouteLocalAgent,
				Call: func(ctx context.Context, args json.RawMessage) (string, error) { return c.call(ctx, t.Name, args) },
			}
			if len(conns) > 1 {
				pt.Name += "__" + unsafeName.ReplaceAllString(c.agentID, "_")
				pt.Description = fmt.Sprintf("[Site %q] %s", c.agentID, t.Description)
			}
			tools = append(tools, pt)
		}
	}
	return tools, nil
}

func (c *connection) call(ctx context.Context, name string, args json.RawMessage) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	res, err := c.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", err
	}
	// The agent repeats structuredContent as JSON text.
	var b strings.Builder
	for _, part := range res.Content {
		if t, ok := part.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	if res.IsError {
		return "", errors.New(b.String())
	}
	return b.String(), nil
}
