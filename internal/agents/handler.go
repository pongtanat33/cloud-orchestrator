package agents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"cloud-orchestrator/internal/store"
)

const initTimeout = 20 * time.Second

// recheckEvery bounds how long a revoked or rotated token keeps its connection.
// A variable so tests can shorten it.
var recheckEvery = time.Minute

// Authenticator maps an agent's bearer token to its identity. It returns
// store.ErrNotFound for a token that is not valid.
type Authenticator interface {
	AuthenticateAgent(ctx context.Context, token string) (store.Agent, error)
}

// Handler accepts agent WebSockets.
type Handler struct {
	Auth     Authenticator
	Registry *Registry
	Log      *slog.Logger
}

var upgrader = websocket.Upgrader{Subprotocols: []string{Subprotocol}, HandshakeTimeout: 10 * time.Second}

// ServeHTTP authenticates an agent, performs the MCP handshake and serves the
// connection until it ends.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	agent, err := h.Auth.AuthenticateAgent(r.Context(), token)
	if errors.Is(err, store.ErrNotFound) {
		h.Log.Warn("agent rejected", "remote", r.RemoteAddr)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if err != nil {
		h.Log.Error("agent authentication failed", "err", err)
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	// The token decides who the agent is; a different id is a config mistake.
	if id := r.Header.Get("X-Agent-ID"); id != agent.ID {
		h.Log.Warn("agent id does not match its token", "tenant_id", agent.TenantID, "agent_id", agent.ID, "claimed", id)
		http.Error(w, "X-Agent-ID does not match the token", http.StatusForbidden)
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade has replied
	}

	log := h.Log.With("tenant_id", agent.TenantID, "agent_id", agent.ID)
	t := newTransport(conn, log)
	defer t.Close()
	c, err := handshake(t, agent)
	if err != nil {
		log.Warn("MCP handshake failed", "err", err)
		return
	}
	h.Registry.add(c)
	defer h.Registry.remove(c)
	log.Info("agent connected", "tools", len(c.tools))

	stop := make(chan struct{})
	defer close(stop)
	go h.recheck(stop, token, agent, t, log)
	err = c.session.Wait()
	log.Info("agent disconnected", "err", err)
}

// handshake sends initialize and reads the agent's tools.
func handshake(t *transport, agent store.Agent) (*connection, error) {
	ctx, cancel := context.WithTimeout(context.Background(), initTimeout)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "cloud-orchestrator", Version: "1"},
		&mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
	session, err := client.Connect(ctx, t, nil)
	if err != nil {
		return nil, fmt.Errorf("initialize: %w", err)
	}
	c := &connection{tenantID: agent.TenantID, agentID: agent.ID, since: time.Now().UTC(), session: session, close: t.Close}
	// The agent's tools are fixed when it starts, and a restart reconnects.
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			return nil, fmt.Errorf("list tools: %w", err)
		}
		c.tools = append(c.tools, tool)
	}
	return c, nil
}

func (h *Handler) recheck(stop <-chan struct{}, token string, agent store.Agent, t *transport, log *slog.Logger) {
	tick := time.NewTicker(recheckEvery)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			now, err := h.Auth.AuthenticateAgent(ctx, token)
			cancel()
			// A database outage is no reason to drop a working connection.
			if errors.Is(err, store.ErrNotFound) || (err == nil && now != agent) {
				log.Warn("agent token is no longer valid, disconnecting")
				_ = t.Close()
				return
			}
		}
	}
}
