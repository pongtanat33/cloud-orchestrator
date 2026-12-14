package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// The queries in this file serve the dashboard. They run with the
// orchestrator's own role, because members may not write these tables
// themselves; the API has checked membership with ResolveTenant first, and
// every query filters by tenant.

// DefaultAgentID is the agent created with a tenant. Its token is the
// AGENT_BEARER_TOKEN of the customer's Local Go Agent.
const DefaultAgentID = "default"

// ErrTenantExists means the user already has a tenant.
var ErrTenantExists = errors.New("you already have an organization")

// Tenant is a customer organization.
type Tenant struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

// NewTenant is the result of CreateTenant.
type NewTenant struct {
	Tenant     Tenant `json:"tenant"`
	AgentID    string `json:"agent_id"`
	AgentToken string `json:"agent_token"`
}

func newAgentToken() (token string, hash []byte, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	token = "agt_" + base64.RawURLEncoding.EncodeToString(raw)
	h := sha256.Sum256([]byte(token))
	return token, h[:], nil
}

// CreateTenant creates a tenant with userID as its only member, enables its
// widget for origins, and registers its default agent. A user may create only
// one tenant.
func (s *Store) CreateTenant(ctx context.Context, userID, name string, origins []string) (NewTenant, error) {
	token, hash, err := newAgentToken()
	if err != nil {
		return NewTenant{}, err
	}
	out := NewTenant{AgentID: DefaultAgentID, AgentToken: token}
	if origins == nil {
		origins = []string{}
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Two onboarding tabs submitting at once must not create two tenants.
		if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock(hashtext('tenant-signup:' || $1))", userID); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, "select exists (select 1 from public.tenant_members where user_id = $1)", userID).
			Scan(&exists); err != nil {
			return err
		}
		if exists {
			return ErrTenantExists
		}
		if err := tx.QueryRow(ctx, "insert into public.tenants (name) values ($1) returning id::text, name, created_at", name).
			Scan(&out.Tenant.ID, &out.Tenant.Name, &out.Tenant.CreatedAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "insert into public.tenant_members (tenant_id, user_id) values ($1, $2)", out.Tenant.ID, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "insert into public.widget_settings (tenant_id, allowed_origins) values ($1, $2)", out.Tenant.ID, origins); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "insert into public.agents (tenant_id, agent_id, token_hash) values ($1, $2, $3)",
			out.Tenant.ID, DefaultAgentID, hash)
		return err
	})
	return out, err
}

// Tenant returns a tenant.
func (s *Store) Tenant(ctx context.Context, tenantID string) (Tenant, error) {
	var t Tenant
	err := s.pool.QueryRow(ctx, "select id::text, name, created_at from public.tenants where id = $1", tenantID).
		Scan(&t.ID, &t.Name, &t.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// SetWidgetOrigins replaces the websites that may embed a tenant's widget.
func (s *Store) SetWidgetOrigins(ctx context.Context, tenantID string, origins []string) error {
	if origins == nil {
		origins = []string{}
	}
	_, err := s.pool.Exec(ctx, `
		insert into public.widget_settings (tenant_id, allowed_origins) values ($1, $2)
		on conflict (tenant_id) do update set allowed_origins = excluded.allowed_origins, updated_at = now()`,
		tenantID, origins)
	return err
}

// Usage counts the questions asked of a tenant's assistant since a time.
type Usage struct {
	Since          time.Time `json:"since"`
	WidgetMessages int64     `json:"widget_messages"` // by website visitors
	AppMessages    int64     `json:"app_messages"`    // by members, in the web app
	Total          int64     `json:"total"`
}

// Usage returns the number of questions asked since since.
func (s *Store) Usage(ctx context.Context, tenantID string, since time.Time) (Usage, error) {
	u := Usage{Since: since}
	err := s.pool.QueryRow(ctx, `
		select
		  (select count(*) from public.widget_messages m join public.widget_conversations c on c.id = m.conversation_id
		   where c.tenant_id = $1 and m.role = 'user' and m.created_at >= $2),
		  (select count(*) from public.messages m join public.conversations c on c.id = m.conversation_id
		   where c.tenant_id = $1 and m.role = 'user' and m.created_at >= $2)`, tenantID, since).
		Scan(&u.WidgetMessages, &u.AppMessages)
	u.Total = u.WidgetMessages + u.AppMessages
	return u, err
}

// Document is an uploaded knowledge file.
type Document struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	ContentType string    `json:"content_type"`
	SizeBytes   int64     `json:"size_bytes"`
	Status      string    `json:"status"` // processing | ready | failed
	Error       string    `json:"error,omitempty"`
	ChunkCount  int       `json:"chunk_count"`
	CreatedAt   time.Time `json:"created_at"`
	StoragePath string    `json:"-"`
}

const documentColumns = `id::text, name, coalesce(content_type, ''), coalesce(size_bytes, 0), status,
	coalesce(error, ''), chunk_count, created_at, coalesce(storage_path, '')`

func scanDocument(row pgx.Row) (Document, error) {
	var d Document
	err := row.Scan(&d.ID, &d.Name, &d.ContentType, &d.SizeBytes, &d.Status, &d.Error, &d.ChunkCount, &d.CreatedAt, &d.StoragePath)
	return d, err
}

// CreateDocument records an upload as processing. pathFor returns the storage
// path for the new document's id.
func (s *Store) CreateDocument(ctx context.Context, tenantID, name, contentType string, size int64, pathFor func(id string) string) (Document, error) {
	var d Document
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var id string
		if err := tx.QueryRow(ctx, "select gen_random_uuid()::text").Scan(&id); err != nil {
			return err
		}
		var err error
		d, err = scanDocument(tx.QueryRow(ctx, `
			insert into public.documents (id, tenant_id, name, content_type, size_bytes, storage_path, status)
			values ($1, $2, $3, $4, $5, $6, 'processing') returning `+documentColumns,
			id, tenantID, name, contentType, size, pathFor(id)))
		return err
	})
	return d, err
}

// ChunkRow is a passage with its embedding.
type ChunkRow struct {
	Page      int
	Content   string
	Embedding []float32
}

// FinishDocument stores the chunks of a document and marks it ready, or marks
// it failed with failure when that is not empty. Nothing happens if the
// document was deleted meanwhile.
func (s *Store) FinishDocument(ctx context.Context, tenantID, documentID string, chunks []ChunkRow, failure string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var one int
		err := tx.QueryRow(ctx, "select 1 from public.documents where id = $1 and tenant_id = $2 for update",
			documentID, tenantID).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if failure != "" {
			_, err := tx.Exec(ctx, "update public.documents set status = 'failed', error = $3 where id = $1 and tenant_id = $2",
				documentID, tenantID, failure)
			return err
		}
		batch := &pgx.Batch{}
		for _, c := range chunks {
			vec, err := json.Marshal(c.Embedding)
			if err != nil {
				return err
			}
			var page *int
			if c.Page > 0 {
				page = &c.Page
			}
			batch.Queue(`insert into public.document_chunks (tenant_id, document_id, page, content, embedding)
				values ($1, $2, $3, $4, $5::vector)`, tenantID, documentID, page, c.Content, string(vec))
		}
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "update public.documents set status = 'ready', error = null, chunk_count = $3 where id = $1 and tenant_id = $2",
			documentID, tenantID, len(chunks))
		return err
	})
}

// Documents lists a tenant's documents, newest first.
func (s *Store) Documents(ctx context.Context, tenantID string) ([]Document, error) {
	rows, err := s.pool.Query(ctx, "select "+documentColumns+" from public.documents where tenant_id = $1 order by created_at desc", tenantID)
	if err != nil {
		return nil, err
	}
	docs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Document, error) { return scanDocument(r) })
	if docs == nil {
		docs = []Document{}
	}
	return docs, err
}

// DeleteDocument deletes a document and its chunks, and returns it so that
// its file can be removed from storage.
func (s *Store) DeleteDocument(ctx context.Context, tenantID, documentID string) (Document, error) {
	d, err := scanDocument(s.pool.QueryRow(ctx,
		"delete from public.documents where id = $1 and tenant_id = $2 returning "+documentColumns, documentID, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}
