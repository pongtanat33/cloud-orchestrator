package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud-orchestrator/internal/auth"
	"cloud-orchestrator/internal/store"
)

const (
	admUser     = "0f8fad5b-d9cb-469f-a165-70867728950e" // owns admTenant
	admNewUser  = "1f8fad5b-d9cb-469f-a165-70867728950e" // has no tenant
	admTenant   = "dddddddd-0000-0000-0000-000000000000"
	admDocument = "eeeeeeee-0000-0000-0000-000000000000"
)

type admVerifier struct{}

func (admVerifier) Verify(_ context.Context, token string) (auth.User, error) {
	if id, ok := strings.CutPrefix(token, "kc-"); ok {
		return auth.User{ID: id, Expires: time.Now().Add(time.Hour)}, nil
	}
	return auth.User{}, errors.New("bad token")
}

// admStore implements Store and AdminStore in memory.
type admStore struct {
	mu       sync.Mutex
	members  map[string]string // user -> tenant
	origins  []string
	docs     map[string]store.Document
	finished chan string
}

func newAdmStore() *admStore {
	return &admStore{members: map[string]string{admUser: admTenant}, docs: map[string]store.Document{
		admDocument: {ID: admDocument, Name: "a.txt", Status: "ready", StoragePath: admTenant + "/" + admDocument + ".txt"},
	}, finished: make(chan string, 4)}
}

func (*admStore) Ping(context.Context) error { return nil }
func (f *admStore) ResolveTenant(_ context.Context, user, requested string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.members[user]
	if t == "" || (requested != "" && requested != t) {
		return "", store.ErrNotFound
	}
	return t, nil
}
func (*admStore) History(context.Context, string, string, string, int) ([]store.Message, error) {
	return nil, store.ErrNotFound
}
func (*admStore) SaveTurn(context.Context, string, string, string, string, string) (string, error) {
	return "", nil
}
func (f *admStore) CreateTenant(_ context.Context, user, name string, origins []string) (store.NewTenant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.members[user] != "" {
		return store.NewTenant{}, store.ErrTenantExists
	}
	f.members[user] = "ffffffff-0000-0000-0000-000000000000"
	f.origins = origins
	return store.NewTenant{Tenant: store.Tenant{ID: f.members[user], Name: name}, AgentID: "default", AgentToken: "agt_new"}, nil
}
func (*admStore) Tenant(_ context.Context, id string) (store.Tenant, error) {
	return store.Tenant{ID: id, Name: "Acme"}, nil
}
func (f *admStore) WidgetSettings(context.Context, string) (store.WidgetSettings, error) {
	return store.WidgetSettings{Enabled: true, AllowedOrigins: f.origins}, nil
}
func (f *admStore) SetWidgetOrigins(_ context.Context, _ string, o []string) error {
	f.origins = o
	return nil
}
func (*admStore) CreateAgent(_ context.Context, a store.Agent, rotate bool) (string, error) {
	if a.TenantID != admTenant || a.ID != "default" || !rotate {
		return "", errors.New("unexpected agent")
	}
	return "agt_rotated", nil
}
func (*admStore) Usage(_ context.Context, _ string, since time.Time) (store.Usage, error) {
	return store.Usage{Since: since, WidgetMessages: 5, AppMessages: 2, Total: 7}, nil
}
func (f *admStore) CreateDocument(_ context.Context, tenant, name, ct string, size int64, pathFor func(string) string) (store.Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := "99999999-0000-0000-0000-000000000000"
	d := store.Document{ID: id, Name: name, ContentType: ct, SizeBytes: size, Status: "processing", StoragePath: pathFor(id)}
	f.docs[id] = d
	return d, nil
}
func (f *admStore) FinishDocument(_ context.Context, _, id string, chunks []store.ChunkRow, failure string) error {
	f.mu.Lock()
	d := f.docs[id]
	d.Status, d.Error, d.ChunkCount = "ready", failure, len(chunks)
	if failure != "" {
		d.Status = "failed"
	}
	f.docs[id] = d
	f.mu.Unlock()
	f.finished <- id
	return nil
}
func (f *admStore) Documents(context.Context, string) ([]store.Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.Document
	for _, d := range f.docs {
		out = append(out, d)
	}
	return out, nil
}
func (f *admStore) DeleteDocument(_ context.Context, tenant, id string) (store.Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.docs[id]
	if !ok || tenant != admTenant {
		return d, store.ErrNotFound
	}
	delete(f.docs, id)
	return d, nil
}

type admFiles struct {
	mu   sync.Mutex
	ops  []string
	fail bool
}

func (f *admFiles) Put(_ context.Context, path, ct string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("storage down")
	}
	f.ops = append(f.ops, "put "+path+" "+ct)
	return nil
}
func (f *admFiles) Delete(_ context.Context, paths ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "delete "+strings.Join(paths, ","))
	return nil
}

type admEmbedder struct{}

func (admEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	return []float32{float32(len(text))}, nil
}

func admServer(t *testing.T) (*httptest.Server, *admStore, *admFiles) {
	t.Helper()
	st, files := newAdmStore(), &admFiles{}
	s := &Server{Verifier: admVerifier{}, Store: st, Admin: st, Files: files, Embedder: admEmbedder{},
		AgentHandler: http.NotFoundHandler(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)), AllowedOrigins: []string{"http://localhost:3000"}}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv, st, files
}

func admCall(t *testing.T, srv *httptest.Server, method, path, user string, body io.Reader, ct string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, body)
	if user != "" {
		req.Header.Set("Authorization", "Bearer kc-"+user)
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func admJSON(v any) io.Reader { b, _ := json.Marshal(v); return bytes.NewReader(b) }

func admErrCode(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func TestAdminTenantFlow(t *testing.T) {
	srv, st, _ := admServer(t)

	if code, _ := admCall(t, srv, "GET", "/v1/admin/tenant", "", nil, ""); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	code, out := admCall(t, srv, "GET", "/v1/admin/tenant", admNewUser, nil, "")
	if code != 404 || admErrCode(out) != "no_tenant" {
		t.Fatalf("new user: %d %v", code, out)
	}
	for _, bad := range []any{
		map[string]any{"name": "x"},
		map[string]any{"name": "Acme", "allowed_origins": []string{"javascript:alert(1)"}},
		map[string]any{"name": "Acme", "allowed_origins": []string{"https://*.example.com"}},
	} {
		if code, out := admCall(t, srv, "POST", "/v1/admin/tenants", admNewUser, admJSON(bad), "application/json"); code != 400 {
			t.Errorf("%v: %d %v", bad, code, out)
		}
	}
	code, out = admCall(t, srv, "POST", "/v1/admin/tenants", admNewUser,
		admJSON(map[string]any{"name": "  ร้านค้า ABC ", "allowed_origins": []string{"https://Shop.Example.com/path", "shop.example.com", ""}}), "application/json")
	if code != 201 || out["agent_token"] != "agt_new" || out["tenant"].(map[string]any)["name"] != "ร้านค้า ABC" {
		t.Fatalf("create: %d %v", code, out)
	}
	if len(st.origins) != 1 || st.origins[0] != "https://shop.example.com" {
		t.Fatalf("origins %v", st.origins)
	}
	code, out = admCall(t, srv, "POST", "/v1/admin/tenants", admNewUser, admJSON(map[string]any{"name": "Again"}), "application/json")
	if code != 409 || admErrCode(out) != "tenant_exists" {
		t.Fatalf("second tenant: %d %v", code, out)
	}
	code, out = admCall(t, srv, "GET", "/v1/admin/tenant", admNewUser, nil, "")
	if code != 200 || out["widget"].(map[string]any)["allowed_origins"].([]any)[0] != "https://shop.example.com" {
		t.Fatalf("get tenant: %d %v", code, out)
	}

	code, out = admCall(t, srv, "PUT", "/v1/admin/widget", admUser, admJSON(map[string]any{"allowed_origins": []string{"http://localhost:5500"}}), "application/json")
	if code != 200 || st.origins[0] != "http://localhost:5500" {
		t.Fatalf("put widget: %d %v", code, out)
	}
	code, out = admCall(t, srv, "POST", "/v1/admin/agent-token", admUser, nil, "")
	if code != 200 || out["agent_token"] != "agt_rotated" {
		t.Fatalf("rotate: %d %v", code, out)
	}
	code, out = admCall(t, srv, "GET", "/v1/admin/usage", admUser, nil, "")
	if code != 200 || out["total"] != 7.0 || !strings.HasSuffix(out["since"].(string), "-01T00:00:00Z") {
		t.Fatalf("usage: %d %v", code, out)
	}
	// Asking for someone else's tenant.
	if code, _ := admCall(t, srv, "GET", "/v1/admin/usage?tenant_id=ffffffff-0000-0000-0000-000000000000", admUser, nil, ""); code != 403 {
		t.Fatalf("other tenant: %d", code)
	}
}

func admUpload(name string, data []byte) (io.Reader, string) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	fw, _ := w.CreateFormFile("file", name)
	_, _ = fw.Write(data)
	_ = w.Close()
	return &b, w.FormDataContentType()
}

func TestAdminKnowledge(t *testing.T) {
	srv, st, files := admServer(t)

	body, ct := admUpload("../../นโยบาย.md", []byte(strings.Repeat("ข้อความ ", 400)))
	code, out := admCall(t, srv, "POST", "/v1/admin/knowledge", admUser, body, ct)
	if code != 202 || out["status"] != "processing" || out["name"] != "นโยบาย.md" {
		t.Fatalf("upload: %d %v", code, out)
	}
	select {
	case <-st.finished:
	case <-time.After(5 * time.Second):
		t.Fatal("not processed")
	}
	d := st.docs["99999999-0000-0000-0000-000000000000"]
	if d.Status != "ready" || d.ChunkCount < 2 {
		t.Fatalf("processed: %+v", d)
	}
	if files.ops[0] != "put "+admTenant+"/99999999-0000-0000-0000-000000000000.md text/markdown; charset=utf-8" {
		t.Fatalf("storage: %v", files.ops)
	}

	body, ct = admUpload("scan.pdf", []byte("%PDF-1.4 broken"))
	if code, _ := admCall(t, srv, "POST", "/v1/admin/knowledge", admUser, body, ct); code != 202 {
		t.Fatalf("pdf upload: %d", code)
	}
	<-st.finished
	if d := st.docs["99999999-0000-0000-0000-000000000000"]; d.Status != "failed" || d.Error == "" {
		t.Fatalf("broken pdf: %+v", d)
	}

	body, ct = admUpload("a.docx", []byte("x"))
	if code, _ := admCall(t, srv, "POST", "/v1/admin/knowledge", admUser, body, ct); code != 415 {
		t.Fatalf("docx: %d", code)
	}
	body, ct = admUpload("big.txt", bytes.Repeat([]byte("a"), maxUpload+1))
	if code, _ := admCall(t, srv, "POST", "/v1/admin/knowledge", admUser, body, ct); code != 413 {
		t.Fatalf("too big: %d", code)
	}
	body, ct = admUpload("a.txt", []byte("hello"))
	if code, _ := admCall(t, srv, "POST", "/v1/admin/knowledge", admNewUser, body, ct); code != 404 {
		t.Fatalf("no tenant: %d", code)
	}

	files.fail = true
	body, ct = admUpload("a.txt", []byte("hello"))
	if code, out := admCall(t, srv, "POST", "/v1/admin/knowledge", admUser, body, ct); code != 502 || admErrCode(out) != "storage_failed" {
		t.Fatalf("storage down: %d %v", code, out)
	}
	if _, ok := st.docs["99999999-0000-0000-0000-000000000000"]; ok {
		t.Fatal("document left after a failed upload")
	}

	code, out = admCall(t, srv, "GET", "/v1/admin/knowledge", admUser, nil, "")
	if code != 200 || len(out["documents"].([]any)) != 1 {
		t.Fatalf("list: %d %v", code, out)
	}
	if code, _ := admCall(t, srv, "DELETE", "/v1/admin/knowledge/"+admDocument, admUser, nil, ""); code != 204 {
		t.Fatalf("delete: %d", code)
	}
	if last := files.ops[len(files.ops)-1]; last != "delete "+admTenant+"/"+admDocument+".txt" {
		t.Fatalf("storage delete: %v", files.ops)
	}
	if code, _ := admCall(t, srv, "DELETE", "/v1/admin/knowledge/"+admDocument, admUser, nil, ""); code != 404 {
		t.Fatalf("delete again: %d", code)
	}
	if code, _ := admCall(t, srv, "DELETE", "/v1/admin/knowledge/not-a-uuid", admUser, nil, ""); code != 400 {
		t.Fatalf("bad id: %d", code)
	}
}

func TestAdminCORS(t *testing.T) {
	srv, _, _ := admServer(t)
	req, _ := http.NewRequest("OPTIONS", srv.URL+"/v1/admin/knowledge/x", nil)
	req.Header.Set("Origin", "http://localhost:3000")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !strings.Contains(resp.Header.Get("Access-Control-Allow-Methods"), "DELETE") {
		t.Fatalf("methods: %q", resp.Header.Get("Access-Control-Allow-Methods"))
	}
}

func TestAdminDisabledWithoutStore(t *testing.T) {
	s := &Server{Verifier: admVerifier{}, Store: newAdmStore(), AgentHandler: http.NotFoundHandler(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	if code, _ := admCall(t, srv, "GET", "/v1/admin/tenant", admUser, nil, ""); code != 404 && code != 405 {
		t.Fatalf("admin served without Admin: %d", code)
	}
}
