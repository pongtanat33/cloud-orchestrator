// Package api is the HTTP and WebSocket API for the web frontend.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"cloud-orchestrator/internal/agents"
	"cloud-orchestrator/internal/auth"
	"cloud-orchestrator/internal/openrouter"
	"cloud-orchestrator/internal/planner"
	"cloud-orchestrator/internal/store"
	"cloud-orchestrator/internal/visitor"
)

const (
	maxBody      = 64 << 10
	maxQuestion  = 8000 // characters
	historyLimit = 20   // messages
	chatTimeout  = 5 * time.Minute
)

// Store is what the API needs from the database.
type Store interface {
	Ping(ctx context.Context) error
	ResolveTenant(ctx context.Context, userID, requested string) (string, error)
	History(ctx context.Context, userID, tenantID, conversationID string, limit int) ([]store.Message, error)
	SaveTurn(ctx context.Context, userID, tenantID, conversationID, question, answer string) (string, error)
}

// Server serves the API.
type Server struct {
	Verifier interface {
		Verify(ctx context.Context, token string) (auth.User, error)
	}
	Store          Store
	Planner        *planner.Planner
	Registry       *agents.Registry
	AgentHandler   http.Handler
	AllowedOrigins []string
	Log            *slog.Logger

	// Widget and Visitors serve the embeddable chat widget. With either nil,
	// its endpoints are not served.
	Widget   WidgetStore
	Visitors *visitor.Issuer

	// Admin serves the dashboard (/v1/admin). With it nil, those endpoints
	// are not served. Files and Embedder are for knowledge uploads; with
	// either nil, uploads are refused.
	Admin    AdminStore
	Files    FileStore
	Embedder Embedder

	limitsOnce   sync.Once
	widgetLimits *widgetLimits
	ingestOnce   sync.Once
	ingest       *ingestion
}

// Handler returns the routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.Handle("GET /v1/agent/connect", s.AgentHandler)
	mux.HandleFunc("POST /v1/chat", s.postChat)
	mux.HandleFunc("GET /v1/chat/ws", s.chatSocket)
	mux.HandleFunc("GET /v1/agents", s.listAgents)
	if s.Widget != nil && s.Visitors != nil {
		mux.HandleFunc("POST /v1/widget/session", s.postWidgetSession)
		mux.HandleFunc("POST /v1/widget/chat", s.postWidgetChat)
	}
	if s.Admin != nil {
		s.adminRoutes(mux)
	}
	return s.cors(mux)
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Origin")
		origin := r.Header.Get("Origin")
		// The widget runs on tenants' own websites. Its endpoints answer any
		// origin here and check it against the tenant's widget_settings
		// themselves. They use no cookies, so credentials are not allowed.
		widget := strings.HasPrefix(r.URL.Path, "/v1/widget/") && origin != ""
		if widget || slices.Contains(s.AllowedOrigins, origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE")
			w.Header().Set("Access-Control-Max-Age", "600")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// apiError is an error the client may see.
type apiError struct {
	status  int
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

var (
	errUnauthorized = &apiError{http.StatusUnauthorized, "unauthorized", "a valid access token is required"}
	errNoTenant     = &apiError{http.StatusForbidden, "forbidden", "you are not a member of this tenant"}
)

func badRequest(msg string) error { return &apiError{http.StatusBadRequest, "bad_request", msg} }

// public turns any error into one that is safe to send, logging the rest.
func (s *Server) public(err error) *apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &apiError{http.StatusGatewayTimeout, "timeout", "the answer took too long"}
	}
	if !errors.Is(err, context.Canceled) {
		s.Log.Error("request failed", "err", err)
	}
	return &apiError{http.StatusInternalServerError, "internal", "something went wrong, please try again"}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	ae := s.public(err)
	writeJSON(w, ae.status, map[string]any{"error": ae})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.Store.Ping(ctx); err != nil {
		s.Log.Error("health check", "err", err)
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

// verify maps every token problem to errUnauthorized.
func (s *Server) verify(ctx context.Context, token string) (auth.User, error) {
	u, err := s.Verifier.Verify(ctx, token)
	if err != nil {
		s.Log.Info("access token rejected", "err", err)
		return auth.User{}, errUnauthorized
	}
	return u, nil
}

func (s *Server) bearer(r *http.Request) (auth.User, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return auth.User{}, errUnauthorized
	}
	return s.verify(r.Context(), token)
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// caller checks the user's membership in the tenant they ask for. It runs for
// every request, so removing a member takes effect at once.
func (s *Server) caller(ctx context.Context, u auth.User, tenantID string) (planner.Caller, error) {
	if tenantID != "" && !uuidPattern.MatchString(tenantID) {
		return planner.Caller{}, badRequest("tenant_id must be a lower-case UUID")
	}
	tenant, err := s.Store.ResolveTenant(ctx, u.ID, tenantID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return planner.Caller{}, errNoTenant
	case errors.Is(err, store.ErrTenantRequired):
		return planner.Caller{}, badRequest("you belong to several tenants, so tenant_id is required")
	case err != nil:
		return planner.Caller{}, err
	}
	return planner.Caller{UserID: u.ID, TenantID: tenant}, nil
}

func (s *Server) listAgents(w http.ResponseWriter, r *http.Request) {
	u, err := s.bearer(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	c, err := s.caller(r.Context(), u, r.URL.Query().Get("tenant_id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": s.Registry.Connected(c.TenantID)})
}

type chatRequest struct {
	Message        string `json:"message"`
	ConversationID string `json:"conversation_id"` // empty starts a new one
	TenantID       string `json:"tenant_id"`       // optional with a single tenant
}

type chatResponse struct {
	ConversationID string         `json:"conversation_id"`
	Answer         string         `json:"answer"`
	Steps          []planner.Step `json:"steps"`
}

func (s *Server) postChat(w http.ResponseWriter, r *http.Request) {
	u, err := s.bearer(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var req chatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		s.fail(w, badRequest("the body must be a JSON object of at most 64 KiB"))
		return
	}
	res, err := s.chat(r.Context(), u, req, nil)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// chat answers one question and stores the turn.
func (s *Server) chat(ctx context.Context, u auth.User, req chatRequest, onStep func(planner.Step)) (*chatResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, chatTimeout)
	defer cancel()
	question := strings.TrimSpace(req.Message)
	if question == "" || utf8.RuneCountInString(question) > maxQuestion || strings.ContainsRune(question, 0) {
		return nil, badRequest("message must have between 1 and 8000 characters")
	}
	if req.ConversationID != "" && !uuidPattern.MatchString(req.ConversationID) {
		return nil, badRequest("conversation_id must be a lower-case UUID")
	}
	caller, err := s.caller(ctx, u, req.TenantID)
	if err != nil {
		return nil, err
	}
	var history []openrouter.Message
	if req.ConversationID != "" {
		stored, err := s.Store.History(ctx, caller.UserID, caller.TenantID, req.ConversationID, historyLimit)
		if errors.Is(err, store.ErrNotFound) {
			return nil, &apiError{http.StatusNotFound, "not_found", "there is no such conversation"}
		}
		if err != nil {
			return nil, err
		}
		for _, m := range stored {
			history = append(history, openrouter.Message{Role: m.Role, Content: m.Content})
		}
	}
	answer, steps, err := s.Planner.Answer(ctx, caller, history, question, onStep)
	if err != nil {
		return nil, err
	}
	id, err := s.Store.SaveTurn(ctx, caller.UserID, caller.TenantID, req.ConversationID, question, answer)
	if err != nil {
		return nil, err
	}
	return &chatResponse{ConversationID: id, Answer: answer, Steps: steps}, nil
}
