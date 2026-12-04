package api

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"cloud-orchestrator/internal/openrouter"
	"cloud-orchestrator/internal/planner"
	"cloud-orchestrator/internal/store"
	"cloud-orchestrator/internal/visitor"
)

// Limits for anonymous website visitors, whose questions cost the tenant model
// calls.
const (
	widgetMaxQuestion   = 2000 // characters
	widgetSessionsPerIP = 20   // new sessions per IP address and minute
	widgetChatsPerMin   = 10   // questions per visitor and minute
	widgetTenantPerMin  = 120  // questions per tenant and minute, all visitors
)

// WidgetStore is what the widget endpoints need from the database.
type WidgetStore interface {
	WidgetSettings(ctx context.Context, tenantID string) (store.WidgetSettings, error)
	WidgetHistory(ctx context.Context, tenantID, visitorID, conversationID string, limit int) ([]store.Message, error)
	SaveWidgetTurn(ctx context.Context, tenantID, visitorID, origin, conversationID, question, answer string) (string, error)
}

// widgetLimits are created on first use, so that a Server literal needs no
// setup.
type widgetLimits struct {
	sessions, visitors, tenants *limiter
}

func (s *Server) limits() *widgetLimits {
	s.limitsOnce.Do(func() {
		s.widgetLimits = &widgetLimits{
			sessions: newLimiter(widgetSessionsPerIP, time.Minute),
			visitors: newLimiter(widgetChatsPerMin, time.Minute),
			tenants:  newLimiter(widgetTenantPerMin, time.Minute),
		}
	})
	return s.widgetLimits
}

var (
	errWidgetOff     = &apiError{http.StatusForbidden, "widget_disabled", "the chat widget is not enabled for this website"}
	errTooMany       = &apiError{http.StatusTooManyRequests, "rate_limited", "too many messages, please wait a minute"}
	errVisitorExpiry = &apiError{http.StatusUnauthorized, "session_expired", "the chat session expired, start a new one"}
)

// settingsFor returns the tenant's settings if a page at origin may use its
// widget. Unknown tenants get the same answer as disabled ones.
func (s *Server) settingsFor(ctx context.Context, tenantID, origin string) (store.WidgetSettings, error) {
	w, err := s.Widget.WidgetSettings(ctx, tenantID)
	if errors.Is(err, store.ErrNotFound) {
		return w, errWidgetOff
	}
	if err != nil {
		return w, err
	}
	if !w.AllowsOrigin(origin) {
		return w, errWidgetOff
	}
	return w, nil
}

type widgetSessionRequest struct {
	TenantID string `json:"tenant_id"`
	// PreviousToken is the visitor's last token, even an expired one: the new
	// session then keeps the same visitor id and conversations.
	PreviousToken string `json:"previous_token"`
}

type widgetSessionResponse struct {
	Token     string    `json:"token"`
	VisitorID string    `json:"visitor_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

// postWidgetSession starts or renews an anonymous visitor's session.
func (s *Server) postWidgetSession(w http.ResponseWriter, r *http.Request) {
	if !s.limits().sessions.allow(clientIP(r)) {
		s.fail(w, errTooMany)
		return
	}
	var req widgetSessionRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		s.fail(w, badRequest("the body must be a JSON object"))
		return
	}
	if !uuidPattern.MatchString(req.TenantID) {
		s.fail(w, badRequest("tenant_id must be a lower-case UUID"))
		return
	}
	origin := r.Header.Get("Origin")
	if _, err := s.settingsFor(r.Context(), req.TenantID, origin); err != nil {
		s.fail(w, err)
		return
	}
	sess := visitor.Session{VisitorID: visitor.NewVisitorID(), TenantID: req.TenantID, Origin: origin}
	if req.PreviousToken != "" {
		if old, err := s.Visitors.Verify(req.PreviousToken, true); err == nil && old.TenantID == req.TenantID && old.Origin == origin {
			sess.VisitorID = old.VisitorID
		}
	}
	token, sess, err := s.Visitors.Issue(sess)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, widgetSessionResponse{Token: token, VisitorID: sess.VisitorID, ExpiresAt: sess.Expires})
}

type widgetChatRequest struct {
	Message        string `json:"message"`
	ConversationID string `json:"conversation_id"`
}

type widgetChatResponse struct {
	ConversationID string `json:"conversation_id"`
	Answer         string `json:"answer"`
}

// postWidgetChat answers one question of a visitor.
func (s *Server) postWidgetChat(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		s.fail(w, errUnauthorized)
		return
	}
	sess, err := s.Visitors.Verify(token, false)
	if err != nil {
		s.Log.Info("visitor token rejected", "err", err)
		s.fail(w, errVisitorExpiry)
		return
	}
	// A token only works on the website it was issued to.
	origin := r.Header.Get("Origin")
	if origin != sess.Origin {
		s.fail(w, errVisitorExpiry)
		return
	}
	var req widgetChatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		s.fail(w, badRequest("the body must be a JSON object of at most 64 KiB"))
		return
	}
	question := strings.TrimSpace(req.Message)
	if question == "" || utf8.RuneCountInString(question) > widgetMaxQuestion || strings.ContainsRune(question, 0) {
		s.fail(w, badRequest("message must have between 1 and 2000 characters"))
		return
	}
	if req.ConversationID != "" && !uuidPattern.MatchString(req.ConversationID) {
		s.fail(w, badRequest("conversation_id must be a lower-case UUID"))
		return
	}
	lim := s.limits()
	if !lim.visitors.allow(sess.VisitorID) || !lim.tenants.allow(sess.TenantID) {
		s.fail(w, errTooMany)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), chatTimeout)
	defer cancel()
	// Checked for every question, so that turning the widget off or removing
	// an origin takes effect at once.
	settings, err := s.settingsFor(ctx, sess.TenantID, origin)
	if err != nil {
		s.fail(w, err)
		return
	}
	var history []openrouter.Message
	if req.ConversationID != "" {
		stored, err := s.Widget.WidgetHistory(ctx, sess.TenantID, sess.VisitorID, req.ConversationID, historyLimit)
		if errors.Is(err, store.ErrNotFound) {
			s.fail(w, &apiError{http.StatusNotFound, "not_found", "there is no such conversation"})
			return
		}
		if err != nil {
			s.fail(w, err)
			return
		}
		for _, m := range stored {
			history = append(history, openrouter.Message{Role: m.Role, Content: m.Content})
		}
	}
	caller := planner.Caller{UserID: sess.VisitorID, TenantID: sess.TenantID, Visitor: true, AgentTools: settings.AgentTools}
	answer, _, err := s.Planner.Answer(ctx, caller, history, question, nil)
	if err != nil {
		s.fail(w, err)
		return
	}
	id, err := s.Widget.SaveWidgetTurn(ctx, sess.TenantID, sess.VisitorID, origin, req.ConversationID, question, answer)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, widgetChatResponse{ConversationID: id, Answer: answer})
}

// clientIP is the peer's address. Behind a proxy that is the proxy's, so the
// per-IP limit then applies to all visitors together.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
