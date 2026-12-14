package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"cloud-orchestrator/internal/auth"
	"cloud-orchestrator/internal/ingest"
	"cloud-orchestrator/internal/store"
)

// Dashboard endpoints, under /v1/admin. Every one needs a Keycloak access
// token; all but POST /v1/admin/tenants also need the caller's tenant, which
// comes from tenant_members as for chat.

const (
	maxUpload        = 20 << 20 // bytes, the bucket's limit too
	maxOrigins       = 20
	ingestTimeout    = 10 * time.Minute
	embedConcurrency = 4
	maxIngesting     = 2 // files processed at once, across all tenants
)

// AdminStore is what the dashboard needs from the database.
type AdminStore interface {
	CreateTenant(ctx context.Context, userID, name string, origins []string) (store.NewTenant, error)
	Tenant(ctx context.Context, tenantID string) (store.Tenant, error)
	WidgetSettings(ctx context.Context, tenantID string) (store.WidgetSettings, error)
	SetWidgetOrigins(ctx context.Context, tenantID string, origins []string) error
	CreateAgent(ctx context.Context, a store.Agent, rotate bool) (string, error)
	Usage(ctx context.Context, tenantID string, since time.Time) (store.Usage, error)
	CreateDocument(ctx context.Context, tenantID, name, contentType string, size int64, pathFor func(id string) string) (store.Document, error)
	FinishDocument(ctx context.Context, tenantID, documentID string, chunks []store.ChunkRow, failure string) error
	Documents(ctx context.Context, tenantID string) ([]store.Document, error)
	DeleteDocument(ctx context.Context, tenantID, documentID string) (store.Document, error)
}

// FileStore keeps the original uploaded files (Supabase Storage).
type FileStore interface {
	Put(ctx context.Context, path, contentType string, data []byte) error
	Delete(ctx context.Context, paths ...string) error
}

// Embedder turns a passage into a vector for the knowledge base.
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
}

// ingestion runs uploads in the background, a few at a time.
type ingestion struct {
	slots chan struct{}
	wg    sync.WaitGroup
}

func (s *Server) ingestion() *ingestion {
	s.ingestOnce.Do(func() { s.ingest = &ingestion{slots: make(chan struct{}, maxIngesting)} })
	return s.ingest
}

// WaitIngestion waits until files being processed are done, or ctx ends.
func (s *Server) WaitIngestion(ctx context.Context) {
	done := make(chan struct{})
	go func() { s.ingestion().wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

var (
	errNoOrg           = &apiError{http.StatusNotFound, "no_tenant", "you have not created an organization yet"}
	errStorageDisabled = &apiError{http.StatusServiceUnavailable, "storage_disabled", "file uploads are not configured on the server (SUPABASE_URL, SUPABASE_SERVICE_KEY)"}
)

func (s *Server) adminRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/admin/tenants", s.postTenant)
	mux.HandleFunc("GET /v1/admin/tenant", s.admin(s.getTenant))
	mux.HandleFunc("PUT /v1/admin/widget", s.admin(s.putWidget))
	mux.HandleFunc("POST /v1/admin/agent-token", s.admin(s.postAgentToken))
	mux.HandleFunc("GET /v1/admin/usage", s.admin(s.getUsage))
	mux.HandleFunc("GET /v1/admin/knowledge", s.admin(s.listKnowledge))
	mux.HandleFunc("POST /v1/admin/knowledge", s.admin(s.postKnowledge))
	mux.HandleFunc("DELETE /v1/admin/knowledge/{id}", s.admin(s.deleteKnowledge))
}

// admin authenticates the caller and resolves their tenant. A user without a
// tenant gets no_tenant, which sends the dashboard to onboarding.
func (s *Server) admin(next func(w http.ResponseWriter, r *http.Request, u auth.User, tenantID string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, err := s.bearer(r)
		if err != nil {
			s.fail(w, err)
			return
		}
		c, err := s.caller(r.Context(), u, r.URL.Query().Get("tenant_id"))
		if errors.Is(err, errNoTenant) && r.URL.Query().Get("tenant_id") == "" {
			err = errNoOrg
		}
		if err != nil {
			s.fail(w, err)
			return
		}
		next(w, r, u, c.TenantID)
	}
}

// normalizeOrigins checks website origins such as https://shop.example.com,
// accepting full URLs and dropping their paths.
func normalizeOrigins(in []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, o := range in {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		if !strings.Contains(o, "://") {
			o = "https://" + o
		}
		u, err := url.Parse(o)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || strings.ContainsAny(u.Host, "*") {
			return nil, badRequest(fmt.Sprintf("%q is not a website address such as https://www.example.com", o))
		}
		o = u.Scheme + "://" + strings.ToLower(u.Host)
		if !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	if len(out) > maxOrigins {
		return nil, badRequest(fmt.Sprintf("at most %d websites", maxOrigins))
	}
	return out, nil
}

type tenantRequest struct {
	Name           string   `json:"name"`
	AllowedOrigins []string `json:"allowed_origins"`
}

// postTenant creates the caller's organization. The agent token in the answer
// is shown once and not stored.
func (s *Server) postTenant(w http.ResponseWriter, r *http.Request) {
	u, err := s.bearer(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var req tenantRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		s.fail(w, badRequest("the body must be a JSON object"))
		return
	}
	name := strings.TrimSpace(req.Name)
	if n := utf8.RuneCountInString(name); n < 2 || n > 100 || strings.ContainsRune(name, 0) {
		s.fail(w, badRequest("the organization name must have between 2 and 100 characters"))
		return
	}
	origins, err := normalizeOrigins(req.AllowedOrigins)
	if err != nil {
		s.fail(w, err)
		return
	}
	created, err := s.Admin.CreateTenant(r.Context(), u.ID, name, origins)
	if errors.Is(err, store.ErrTenantExists) {
		s.fail(w, &apiError{http.StatusConflict, "tenant_exists", "you already have an organization"})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Info("tenant created", "tenant_id", created.Tenant.ID)
	writeJSON(w, http.StatusCreated, created)
}

type tenantResponse struct {
	Tenant store.Tenant `json:"tenant"`
	Widget widgetView   `json:"widget"`
}

type widgetView struct {
	Enabled        bool     `json:"enabled"`
	AllowedOrigins []string `json:"allowed_origins"`
	AgentTools     bool     `json:"agent_tools"`
}

func (s *Server) getTenant(w http.ResponseWriter, r *http.Request, _ auth.User, tenantID string) {
	t, err := s.Admin.Tenant(r.Context(), tenantID)
	if err != nil {
		s.fail(w, err)
		return
	}
	ws, err := s.Admin.WidgetSettings(r.Context(), tenantID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(w, err)
		return
	}
	if ws.AllowedOrigins == nil {
		ws.AllowedOrigins = []string{}
	}
	writeJSON(w, http.StatusOK, tenantResponse{Tenant: t, Widget: widgetView{ws.Enabled, ws.AllowedOrigins, ws.AgentTools}})
}

func (s *Server) putWidget(w http.ResponseWriter, r *http.Request, _ auth.User, tenantID string) {
	var req struct {
		AllowedOrigins []string `json:"allowed_origins"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		s.fail(w, badRequest("the body must be a JSON object"))
		return
	}
	origins, err := normalizeOrigins(req.AllowedOrigins)
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := s.Admin.SetWidgetOrigins(r.Context(), tenantID, origins); err != nil {
		s.fail(w, err)
		return
	}
	if origins == nil {
		origins = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"allowed_origins": origins})
}

// postAgentToken replaces the default agent's token; the old one stops
// working within a minute.
func (s *Server) postAgentToken(w http.ResponseWriter, r *http.Request, _ auth.User, tenantID string) {
	token, err := s.Admin.CreateAgent(r.Context(), store.Agent{TenantID: tenantID, ID: store.DefaultAgentID}, true)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Info("agent token rotated", "tenant_id", tenantID)
	writeJSON(w, http.StatusOK, map[string]string{"agent_id": store.DefaultAgentID, "agent_token": token})
}

// getUsage counts this calendar month's questions, in UTC.
func (s *Server) getUsage(w http.ResponseWriter, r *http.Request, _ auth.User, tenantID string) {
	now := time.Now().UTC()
	u, err := s.Admin.Usage(r.Context(), tenantID, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

func (s *Server) listKnowledge(w http.ResponseWriter, r *http.Request, _ auth.User, tenantID string) {
	docs, err := s.Admin.Documents(r.Context(), tenantID)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"documents": docs})
}

// postKnowledge accepts one file in the multipart field "file", keeps it in
// storage, and adds its text to the knowledge base in the background. The
// answer is 202 with the document in status "processing".
func (s *Server) postKnowledge(w http.ResponseWriter, r *http.Request, _ auth.User, tenantID string) {
	if s.Files == nil || s.Embedder == nil {
		s.fail(w, errStorageDisabled)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload+64<<10)
	file, header, err := r.FormFile("file")
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			s.fail(w, &apiError{http.StatusRequestEntityTooLarge, "too_large", "files may have at most 20 MB"})
			return
		}
		s.fail(w, badRequest(`send the file as multipart/form-data in the field "file"`))
		return
	}
	defer file.Close()
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	name := cleanName(header.Filename)
	if !ingest.Supported(name) {
		s.fail(w, &apiError{http.StatusUnsupportedMediaType, "unsupported", ingest.ErrUnsupported.Error()})
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, maxUpload+1))
	if err != nil {
		s.fail(w, err)
		return
	}
	if len(data) > maxUpload {
		s.fail(w, &apiError{http.StatusRequestEntityTooLarge, "too_large", "files may have at most 20 MB"})
		return
	}
	if len(data) == 0 {
		s.fail(w, badRequest("the file is empty"))
		return
	}
	// Supabase Storage refuses non-ASCII keys, so the path uses the id and
	// the name stays in the database.
	ext := strings.ToLower(filepath.Ext(name))
	contentType := ingest.ContentType(name)
	doc, err := s.Admin.CreateDocument(r.Context(), tenantID, name, contentType, int64(len(data)),
		func(id string) string { return tenantID + "/" + id + ext })
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := s.Files.Put(r.Context(), doc.StoragePath, contentType, data); err != nil {
		s.Log.Error("store upload", "tenant_id", tenantID, "err", err)
		_, _ = s.Admin.DeleteDocument(context.WithoutCancel(r.Context()), tenantID, doc.ID)
		s.fail(w, &apiError{http.StatusBadGateway, "storage_failed", "the file could not be stored, please try again"})
		return
	}
	in := s.ingestion()
	in.wg.Add(1)
	go func() {
		defer in.wg.Done()
		in.slots <- struct{}{}
		defer func() { <-in.slots }()
		ctx, cancel := context.WithTimeout(context.Background(), ingestTimeout)
		defer cancel()
		s.process(ctx, tenantID, doc, data)
	}()
	writeJSON(w, http.StatusAccepted, doc)
}

// process extracts, splits and embeds a file, and stores its chunks.
func (s *Server) process(ctx context.Context, tenantID string, doc store.Document, data []byte) {
	fail := func(msg string) {
		if err := s.Admin.FinishDocument(context.WithoutCancel(ctx), tenantID, doc.ID, nil, msg); err != nil {
			s.Log.Error("mark document failed", "tenant_id", tenantID, "document_id", doc.ID, "err", err)
		}
	}
	pages, err := ingest.Extract(doc.Name, data)
	if err != nil {
		fail(err.Error())
		return
	}
	chunks := ingest.Split(pages)
	if len(chunks) > ingest.MaxChunks {
		fail(fmt.Sprintf("the file is too long: %d passages, at most %d. Split it into smaller files.", len(chunks), ingest.MaxChunks))
		return
	}
	rows := make([]store.ChunkRow, len(chunks))
	errs := make(chan error, len(chunks))
	sem := make(chan struct{}, embedConcurrency)
	var wg sync.WaitGroup
	for i, c := range chunks {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			vec, err := s.Embedder.Embed(ctx, c.Content)
			if err != nil {
				errs <- err
				return
			}
			rows[i] = store.ChunkRow{Page: c.Page, Content: c.Content, Embedding: vec}
		}()
	}
	wg.Wait()
	close(errs)
	if err := <-errs; err != nil {
		s.Log.Error("embed document", "tenant_id", tenantID, "document_id", doc.ID, "err", err)
		fail("the text could not be indexed, please upload the file again")
		return
	}
	if err := s.Admin.FinishDocument(ctx, tenantID, doc.ID, rows, ""); err != nil {
		s.Log.Error("save chunks", "tenant_id", tenantID, "document_id", doc.ID, "err", err)
		fail("the text could not be saved, please upload the file again")
		return
	}
	s.Log.Info("document indexed", "tenant_id", tenantID, "document_id", doc.ID, "chunks", len(rows))
}

func (s *Server) deleteKnowledge(w http.ResponseWriter, r *http.Request, _ auth.User, tenantID string) {
	id := r.PathValue("id")
	if !uuidPattern.MatchString(id) {
		s.fail(w, badRequest("the document id must be a lower-case UUID"))
		return
	}
	doc, err := s.Admin.DeleteDocument(r.Context(), tenantID, id)
	if errors.Is(err, store.ErrNotFound) {
		s.fail(w, &apiError{http.StatusNotFound, "not_found", "there is no such document"})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	// The passages are gone with the row; a leftover file is only storage.
	if doc.StoragePath != "" && s.Files != nil {
		if err := s.Files.Delete(context.WithoutCancel(r.Context()), doc.StoragePath); err != nil {
			s.Log.Error("delete stored file", "tenant_id", tenantID, "path", doc.StoragePath, "err", err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// cleanName keeps the base name of an uploaded file, without control
// characters, at most 200 characters.
func cleanName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	if r := []rune(name); len(r) > 200 {
		ext := filepath.Ext(name)
		name = string(r[:200-len([]rune(ext))]) + ext
	}
	return name
}
