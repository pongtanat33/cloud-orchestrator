package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud-orchestrator/internal/agents"
	"cloud-orchestrator/internal/planner"
	"cloud-orchestrator/internal/store"
	"cloud-orchestrator/internal/visitor"
)

const (
	shopA  = "https://shop-a.example"
	tenant = "cccccccc-1111-0000-0000-000000000000" // no widget_settings row
)

// fakeWidgetStore: tenant A allows shopA without agent tools; tenant B allows
// any origin with agent tools.
type fakeWidgetStore struct {
	mu    sync.Mutex
	convs map[string]string // conversation -> visitor
	saved []string
}

func (*fakeWidgetStore) WidgetSettings(_ context.Context, tenantID string) (store.WidgetSettings, error) {
	switch tenantID {
	case tenantA:
		return store.WidgetSettings{Enabled: true, AllowedOrigins: []string{shopA}}, nil
	case tenantB:
		return store.WidgetSettings{Enabled: true, AllowedOrigins: []string{"*"}, AgentTools: true}, nil
	}
	return store.WidgetSettings{}, store.ErrNotFound
}

func (f *fakeWidgetStore) WidgetHistory(_ context.Context, _, visitorID, id string, _ int) ([]store.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.convs[id] != visitorID {
		return nil, store.ErrNotFound
	}
	return []store.Message{{Role: "user", Content: "q"}, {Role: "assistant", Content: "a"}}, nil
}

func (f *fakeWidgetStore) SaveWidgetTurn(_ context.Context, tenantID, visitorID, origin, id, q, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id == "" {
		id = visitor.NewVisitorID()
		f.convs[id] = visitorID
	}
	f.saved = append(f.saved, strings.Join([]string{tenantID, visitorID, origin, q}, "|"))
	return id, nil
}

func newWidgetServer(t *testing.T) (*httptest.Server, *fakeWidgetStore) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	db, reg := &fakeStore{}, agents.NewRegistry()
	ws := &fakeWidgetStore{convs: map[string]string{}}
	issuer, err := visitor.NewIssuer(visitor.RandomSecret(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Verifier: fakeVerifier{}, Store: db, Registry: reg, Log: log,
		Planner:        &planner.Planner{LLM: fakeLLM{}, Sources: []planner.Source{reg}, Log: log},
		AgentHandler:   &agents.Handler{Auth: db, Registry: reg, Log: log},
		AllowedOrigins: []string{"https://app.example"},
		Widget:         ws, Visitors: issuer}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(func() { reg.CloseAll(); srv.Close() })
	return srv, ws
}

func widgetDo(t *testing.T, srv *httptest.Server, method, path, origin, token, body string) reply {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, string(b), resp.Header}
}

func session(t *testing.T, srv *httptest.Server, origin, tenantID, previous string) widgetSessionResponse {
	t.Helper()
	body, _ := json.Marshal(widgetSessionRequest{TenantID: tenantID, PreviousToken: previous})
	r := widgetDo(t, srv, "POST", "/v1/widget/session", origin, "", string(body))
	var res widgetSessionResponse
	if r.status != 200 || json.Unmarshal([]byte(r.body), &res) != nil || res.Token == "" {
		t.Fatalf("session: %+v", r)
	}
	return res
}

func TestWidgetSessionChecksTenantAndOrigin(t *testing.T) {
	srv, _ := newWidgetServer(t)

	r := widgetDo(t, srv, "OPTIONS", "/v1/widget/session", "https://anything.example", "", "")
	if r.status != 204 || r.header.Get("Access-Control-Allow-Origin") != "https://anything.example" ||
		!strings.Contains(r.header.Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Errorf("preflight: %+v", r)
	}
	if r := widgetDo(t, srv, "OPTIONS", "/v1/chat", "https://anything.example", "", ""); r.header.Get("Access-Control-Allow-Origin") != "" {
		t.Error("the user API must keep its own origin list")
	}
	for _, c := range []struct{ origin, tenant string }{
		{"https://evil.example", tenantA}, {"", tenantA}, {shopA, tenant},
	} {
		r := widgetDo(t, srv, "POST", "/v1/widget/session", c.origin, "", `{"tenant_id":"`+c.tenant+`"}`)
		if r.status != 403 || !strings.Contains(r.body, "widget_disabled") {
			t.Errorf("%+v: %+v", c, r)
		}
	}
	if r := widgetDo(t, srv, "POST", "/v1/widget/session", shopA, "", `{"tenant_id":"nope"}`); r.status != 400 {
		t.Errorf("bad tenant id: %+v", r)
	}

	first := session(t, srv, shopA, tenantA, "")
	again := session(t, srv, shopA, tenantA, first.Token)
	if again.VisitorID != first.VisitorID {
		t.Error("renewing must keep the visitor id")
	}
	// A token of another tenant or website does not carry the visitor over.
	if other := session(t, srv, "https://b.example", tenantB, first.Token); other.VisitorID == first.VisitorID {
		t.Error("visitor id carried to another tenant")
	}
}

func TestWidgetChat(t *testing.T) {
	srv, ws := newWidgetServer(t)
	startAgent(t, srv, "tok-a", "agent-a", "alice", "stock of A")
	startAgent(t, srv, "tok-b", "agent-b", "bob", "stock of B")

	// Tenant A has not allowed agent tools: its visitors must not reach them.
	a := session(t, srv, shopA, tenantA, "")
	r := widgetDo(t, srv, "POST", "/v1/widget/chat", shopA, a.Token, `{"message":"stock?"}`)
	var res widgetChatResponse
	_ = json.Unmarshal([]byte(r.body), &res)
	if r.status != 200 || !strings.Contains(res.Answer, "no database") || res.ConversationID == "" ||
		r.header.Get("Access-Control-Allow-Origin") != shopA {
		t.Fatalf("tenant A: %+v", r)
	}
	if ws.saved[0] != tenantA+"|"+a.VisitorID+"|"+shopA+"|stock?" {
		t.Errorf("saved = %q", ws.saved)
	}
	// The conversation continues with its history.
	r = widgetDo(t, srv, "POST", "/v1/widget/chat", shopA, a.Token, `{"message":"more","conversation_id":"`+res.ConversationID+`"}`)
	if r.status != 200 || !strings.Contains(r.body, "system,user,assistant,user") {
		t.Errorf("history: %+v", r)
	}

	// Tenant B allowed them, and gets only its own agent.
	b := session(t, srv, "https://b.example", tenantB, "")
	r = widgetDo(t, srv, "POST", "/v1/widget/chat", "https://b.example", b.Token, `{"message":"stock?"}`)
	if r.status != 200 || !strings.Contains(r.body, "stock of B") {
		t.Errorf("tenant B: %+v", r)
	}

	// Another visitor cannot continue A's conversation.
	r = widgetDo(t, srv, "POST", "/v1/widget/chat", "https://b.example", b.Token, `{"message":"x","conversation_id":"`+res.ConversationID+`"}`)
	if r.status != 404 {
		t.Errorf("foreign conversation: %+v", r)
	}
	// A token only works from its own website, and is not a user token.
	if r := widgetDo(t, srv, "POST", "/v1/widget/chat", "https://evil.example", a.Token, `{"message":"x"}`); r.status != 401 {
		t.Errorf("other origin: %+v", r)
	}
	if r := widgetDo(t, srv, "POST", "/v1/widget/chat", shopA, "jwt-alice", `{"message":"x"}`); r.status != 401 {
		t.Errorf("user token: %+v", r)
	}
	if r := widgetDo(t, srv, "POST", "/v1/chat", "https://app.example", a.Token, `{"message":"x"}`); r.status != 401 {
		t.Errorf("visitor token on the user API: %+v", r)
	}
	if r := widgetDo(t, srv, "POST", "/v1/widget/chat", shopA, a.Token, `{"message":"`+strings.Repeat("x", 2001)+`"}`); r.status != 400 {
		t.Errorf("long message: %+v", r)
	}
}

func TestWidgetRateLimit(t *testing.T) {
	srv, _ := newWidgetServer(t)
	a := session(t, srv, shopA, tenantA, "")
	var last int
	for range widgetChatsPerMin + 1 {
		last = widgetDo(t, srv, "POST", "/v1/widget/chat", shopA, a.Token, `{"message":"hi"}`).status
	}
	if last != 429 {
		t.Errorf("status after %d questions = %d", widgetChatsPerMin+1, last)
	}
}
