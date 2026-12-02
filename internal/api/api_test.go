package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"cloud-orchestrator/internal/agents"
	"cloud-orchestrator/internal/auth"
	"cloud-orchestrator/internal/openrouter"
	"cloud-orchestrator/internal/planner"
	"cloud-orchestrator/internal/store"
)

const (
	tenantA = "aaaaaaaa-0000-0000-0000-000000000000"
	tenantB = "bbbbbbbb-0000-0000-0000-000000000000"
	convID  = "cccccccc-0000-0000-0000-000000000000"
)

// fakeStore: user "alice" is in tenant A and "bob" in B; agent tokens are
// "tok-a" and "tok-b".
type fakeStore struct {
	mu    sync.Mutex
	saved []string
}

func (*fakeStore) Ping(context.Context) error { return nil }

func (*fakeStore) ResolveTenant(_ context.Context, user, requested string) (string, error) {
	own := map[string]string{"alice": tenantA, "bob": tenantB}[user]
	if own == "" || (requested != "" && requested != own) {
		return "", store.ErrNotFound
	}
	return own, nil
}

func (*fakeStore) History(_ context.Context, user, _, id string, _ int) ([]store.Message, error) {
	if user != "alice" || id != convID {
		return nil, store.ErrNotFound
	}
	return []store.Message{{Role: "user", Content: "earlier question"}, {Role: "assistant", Content: "earlier answer"}}, nil
}

func (f *fakeStore) SaveTurn(_ context.Context, user, tenant, id, q, a string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saved = append(f.saved, strings.Join([]string{user, tenant, q, a}, "|"))
	if id == "" {
		id = convID
	}
	return id, nil
}

func (*fakeStore) AuthenticateAgent(_ context.Context, token string) (store.Agent, error) {
	switch token {
	case "tok-a":
		return store.Agent{TenantID: tenantA, ID: "agent-a"}, nil
	case "tok-b":
		return store.Agent{TenantID: tenantB, ID: "agent-b"}, nil
	}
	return store.Agent{}, store.ErrNotFound
}

type fakeVerifier struct{}

func (fakeVerifier) Verify(_ context.Context, token string) (auth.User, error) {
	id, ok := strings.CutPrefix(token, "jwt-")
	if !ok {
		return auth.User{}, errors.New("bad token")
	}
	return auth.User{ID: id, Expires: time.Now().Add(time.Hour)}, nil
}

// fakeLLM calls query_customer_db once, then answers with what came back.
type fakeLLM struct{}

func (fakeLLM) Chat(_ context.Context, msgs []openrouter.Message, tools []openrouter.Tool, _ bool) (openrouter.Message, error) {
	last := msgs[len(msgs)-1]
	if last.Role == "tool" {
		return openrouter.Message{Content: "answer from: " + last.Content}, nil
	}
	for _, t := range tools {
		if t.Function.Name == "query_customer_db" {
			var call openrouter.ToolCall
			call.ID, call.Type = "1", "function"
			call.Function.Name, call.Function.Arguments = t.Function.Name, `{"sql":"SELECT 1"}`
			return openrouter.Message{ToolCalls: []openrouter.ToolCall{call}}, nil
		}
	}
	var roles []string
	for _, m := range msgs {
		roles = append(roles, m.Role)
	}
	return openrouter.Message{Content: "no database; " + strings.Join(roles, ",")}, nil
}

func newServer(t *testing.T) (*httptest.Server, *fakeStore) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	db, reg := &fakeStore{}, agents.NewRegistry()
	s := &Server{Verifier: fakeVerifier{}, Store: db, Registry: reg, Log: log,
		Planner:        &planner.Planner{LLM: fakeLLM{}, Sources: []planner.Source{reg}, Log: log},
		AgentHandler:   &agents.Handler{Auth: db, Registry: reg, Log: log},
		AllowedOrigins: []string{"https://app.example"}}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(func() { reg.CloseAll(); srv.Close() })
	return srv, db
}

// wsConn is the agent's side of the tunnel.
type wsConn struct{ *websocket.Conn }

func (c wsConn) Connect(context.Context) (mcp.Connection, error) { return c, nil }
func (c wsConn) SessionID() string                               { return "" }
func (c wsConn) Read(context.Context) (jsonrpc.Message, error) {
	_, data, err := c.ReadMessage()
	if err != nil {
		return nil, io.EOF
	}
	return jsonrpc.DecodeMessage(data)
}
func (c wsConn) Write(_ context.Context, m jsonrpc.Message) error {
	data, err := jsonrpc.EncodeMessage(m)
	if err != nil {
		return err
	}
	return c.WriteMessage(websocket.TextMessage, data)
}

func dialAgent(srv *httptest.Server, token, id string) (*websocket.Conn, int) {
	d := websocket.Dialer{Subprotocols: []string{"mcp"}}
	conn, resp, _ := d.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/agent/connect",
		http.Header{"Authorization": {"Bearer " + token}, "X-Agent-ID": {id}})
	if resp == nil {
		return conn, 0
	}
	return conn, resp.StatusCode
}

// startAgent connects an agent whose database answers every query with result.
func startAgent(t *testing.T, srv *httptest.Server, token, id, user, result string) *websocket.Conn {
	t.Helper()
	conn, _ := dialAgent(srv, token, id)
	if conn == nil {
		t.Fatal("agent could not connect")
	}
	m := mcp.NewServer(&mcp.Implementation{Name: "agent", Version: "1"}, nil)
	mcp.AddTool(m, &mcp.Tool{Name: "query_customer_db"}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		SQL string `json:"sql"`
	}) (*mcp.CallToolResult, any, error) {
		return nil, map[string]string{"sql": in.SQL, "result": result}, nil
	})
	go func() {
		if s, err := m.Connect(context.Background(), wsConn{conn}, nil); err == nil {
			_ = s.Wait()
		}
	}()
	waitFor(t, func() bool { return strings.Contains(do(t, srv, "GET", "/v1/agents", user, "").body, id) })
	return conn
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}

type reply struct {
	status int
	body   string
	header http.Header
}

func do(t *testing.T, srv *httptest.Server, method, path, user, body string) reply {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if user != "" {
		req.Header.Set("Authorization", "Bearer jwt-"+user)
	}
	req.Header.Set("Origin", "https://app.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, string(b), resp.Header}
}

func TestChatReachesOnlyTheOwnAgent(t *testing.T) {
	srv, db := newServer(t)
	startAgent(t, srv, "tok-a", "agent-a", "alice", "stock of A")

	// Bob's tenant has no agent: he must not get A's.
	r := do(t, srv, "POST", "/v1/chat", "bob", `{"message":"stock?"}`)
	if r.status != 200 || !strings.Contains(r.body, "no database") {
		t.Fatalf("bob without agent: %+v", r)
	}
	startAgent(t, srv, "tok-b", "agent-b", "bob", "stock of B")

	for user, want := range map[string]string{"alice": "stock of A", "bob": "stock of B"} {
		r := do(t, srv, "POST", "/v1/chat", user, `{"message":"stock?"}`)
		var res chatResponse
		_ = json.Unmarshal([]byte(r.body), &res)
		if r.status != 200 || !strings.Contains(res.Answer, want) || !strings.Contains(res.Answer, "SELECT 1") ||
			len(res.Steps) != 1 || res.Steps[0].Route != planner.RouteLocalAgent || res.ConversationID != convID {
			t.Errorf("%s: %+v", user, r)
		}
		if r.header.Get("Access-Control-Allow-Origin") != "https://app.example" {
			t.Error("no CORS header")
		}
	}
	if len(db.saved) != 3 || !strings.HasPrefix(db.saved[0], "bob|"+tenantB+"|stock?|") {
		t.Errorf("saved = %q", db.saved)
	}
}

func TestRequestErrors(t *testing.T) {
	srv, _ := newServer(t)
	for _, c := range []struct {
		name, user, body string
		status           int
	}{
		{"no token", "", `{"message":"x"}`, 401},
		{"not a member", "mallory", `{"message":"x"}`, 403},
		{"other tenant", "alice", `{"message":"x","tenant_id":"` + tenantB + `"}`, 403},
		{"bad tenant id", "alice", `{"message":"x","tenant_id":"' or 1=1"}`, 400},
		{"other user's conversation", "bob", `{"message":"x","conversation_id":"` + convID + `"}`, 404},
		{"empty message", "alice", `{"message":"  "}`, 400},
		{"too long", "alice", `{"message":"` + strings.Repeat("ก", maxQuestion+1) + `"}`, 400},
		{"not JSON", "alice", `message`, 400},
	} {
		if r := do(t, srv, "POST", "/v1/chat", c.user, c.body); r.status != c.status {
			t.Errorf("%s: %+v", c.name, r)
		}
	}
	r := do(t, srv, "POST", "/v1/chat", "alice", `{"message":"x","conversation_id":"`+convID+`"}`)
	if !strings.Contains(r.body, "system,user,assistant,user") {
		t.Errorf("history not sent: %+v", r)
	}
}

func TestAgentHandshakeAndReconnect(t *testing.T) {
	srv, _ := newServer(t)
	for _, c := range []struct {
		token, id string
		status    int
	}{{"wrong", "agent-a", 401}, {"", "agent-a", 401}, {"tok-a", "agent-b", 403}} {
		if conn, status := dialAgent(srv, c.token, c.id); conn != nil || status != c.status {
			t.Errorf("%+v: got %d", c, status)
		}
	}
	old := startAgent(t, srv, "tok-a", "agent-a", "alice", "old")
	startAgent(t, srv, "tok-a", "agent-a", "alice", "new")
	waitFor(t, func() bool {
		return strings.Contains(do(t, srv, "POST", "/v1/chat", "alice", `{"message":"q"}`).body, "new")
	})
	// The replaced socket going away must not unregister the new one.
	old.Close()
	time.Sleep(50 * time.Millisecond)
	if r := do(t, srv, "POST", "/v1/chat", "alice", `{"message":"q"}`); !strings.Contains(r.body, "new") {
		t.Errorf("after the old socket closed: %+v", r)
	}
}

func TestChatSocket(t *testing.T) {
	srv, _ := newServer(t)
	startAgent(t, srv, "tok-a", "agent-a", "alice", "stock of A")
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/chat/ws"

	if _, resp, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {"https://evil.example"}}); err == nil || resp.StatusCode != 403 {
		t.Error("foreign origin was accepted")
	}
	exchange := func(conn *websocket.Conn, send string) map[string]any {
		t.Helper()
		if send != "" {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(send))
		}
		var m map[string]any
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if err := conn.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	dial := func() *websocket.Conn {
		conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {"https://app.example"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	if m := exchange(dial(), `{"type":"chat","message":"no auth"}`); m["type"] != "error" {
		t.Errorf("chat before auth: %v", m)
	}
	conn := dial()
	if m := exchange(conn, `{"type":"auth","token":"jwt-alice"}`); m["type"] != "ready" {
		t.Fatalf("auth: %v", m)
	}
	if m := exchange(conn, `{"type":"chat","message":"stock?"}`); m["type"] != "step" {
		t.Errorf("step: %v", m)
	}
	m := exchange(conn, "")
	if res, _ := m["result"].(map[string]any); m["type"] != "answer" || !strings.Contains(res["answer"].(string), "stock of A") {
		t.Errorf("answer: %v", m)
	}
	// Switching to another user on the same socket is refused.
	if m := exchange(conn, `{"type":"auth","token":"jwt-bob"}`); m["type"] != "error" {
		t.Errorf("user switch: %v", m)
	}
}
