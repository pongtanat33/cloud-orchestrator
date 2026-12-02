// Package store is the orchestrator's access to Supabase Postgres.
//
// Everything done for a user runs through asUser, which switches to the role
// "authenticated" so that row level security applies. Queries still filter by
// tenant; RLS is the second line of defence, not the only one.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrNotFound means the row does not exist or the user may not see it.
	ErrNotFound = errors.New("not found")
	// ErrTenantRequired means the user has several tenants and named none.
	ErrTenantRequired = errors.New("tenant_id is required")
	// ErrAgentExists is returned by CreateAgent.
	ErrAgentExists = errors.New("agent already exists")
)

// Store is safe for concurrent use.
type Store struct{ pool *pgxpool.Pool }

// Open connects to url and checks the connection.
func Open(ctx context.Context, url string) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return &Store{pool}, nil
}

// Close closes all connections.
func (s *Store) Close() { s.pool.Close() }

// Ping checks the database is reachable.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// asUser runs fn in a transaction that has only the rights of userID.
func (s *Store) asUser(ctx context.Context, userID string, fn func(pgx.Tx) error) error {
	claims, err := json.Marshal(map[string]string{"sub": userID, "role": "authenticated"})
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "select set_config('request.jwt.claims', $1, true)", string(claims)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "set local role authenticated"); err != nil {
			return err
		}
		return fn(tx)
	})
}

// Agent identifies an authenticated Local Go Agent.
type Agent struct {
	TenantID string
	ID       string
}

// AuthenticateAgent returns the agent that owns token, or ErrNotFound.
func (s *Store) AuthenticateAgent(ctx context.Context, token string) (Agent, error) {
	hash := sha256.Sum256([]byte(token))
	var a Agent
	err := s.pool.QueryRow(ctx,
		"select tenant_id::text, agent_id from public.agents where token_hash = $1 and revoked_at is null", hash[:]).
		Scan(&a.TenantID, &a.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, ErrNotFound
	}
	return a, err
}

// CreateAgent registers an agent and returns its token, which is not stored and
// cannot be shown again. With rotate, an existing agent gets a new token and
// its old one stops working.
func (s *Store) CreateAgent(ctx context.Context, a Agent, rotate bool) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := "agt_" + base64.RawURLEncoding.EncodeToString(raw)
	hash := sha256.Sum256([]byte(token))
	sql := "insert into public.agents (tenant_id, agent_id, token_hash) values ($1, $2, $3)"
	if rotate {
		sql += " on conflict (tenant_id, agent_id) do update set token_hash = excluded.token_hash, revoked_at = null"
	}
	_, err := s.pool.Exec(ctx, sql, a.TenantID, a.ID, hash[:])
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505":
			return "", ErrAgentExists
		case "23503":
			return "", fmt.Errorf("tenant %s: %w", a.TenantID, ErrNotFound)
		}
	}
	if err != nil {
		return "", err
	}
	return token, nil
}

// ResolveTenant returns the tenant a request is for. requested may be empty
// when the user belongs to exactly one tenant.
func (s *Store) ResolveTenant(ctx context.Context, userID, requested string) (string, error) {
	var ids []string
	err := s.asUser(ctx, userID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "select tenant_id::text from public.tenant_members where user_id = $1", userID)
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	switch {
	case err != nil:
		return "", err
	case requested != "" && slices.Contains(ids, requested):
		return requested, nil
	case requested != "" || len(ids) == 0:
		return "", ErrNotFound
	case len(ids) > 1:
		return "", ErrTenantRequired
	}
	return ids[0], nil
}

// Message is one stored chat message.
type Message struct {
	Role    string `json:"role"` // user | assistant
	Content string `json:"content"`
}

// History returns the last limit messages of a conversation, oldest first.
func (s *Store) History(ctx context.Context, userID, tenantID, conversationID string, limit int) ([]Message, error) {
	var msgs []Message
	err := s.asUser(ctx, userID, func(tx pgx.Tx) error {
		var found bool
		if err := tx.QueryRow(ctx,
			"select exists (select 1 from public.conversations where id = $1 and tenant_id = $2 and user_id = $3)",
			conversationID, tenantID, userID).Scan(&found); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		rows, err := tx.Query(ctx,
			"select role, content from public.messages where conversation_id = $1 order by id desc limit $2", conversationID, limit)
		if err != nil {
			return err
		}
		msgs, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Message])
		return err
	})
	slices.Reverse(msgs)
	return msgs, err
}

// SaveTurn appends a question and its answer to a conversation, creating it
// when conversationID is empty, and returns the conversation's id.
func (s *Store) SaveTurn(ctx context.Context, userID, tenantID, conversationID, question, answer string) (string, error) {
	err := s.asUser(ctx, userID, func(tx pgx.Tx) error {
		if conversationID == "" {
			if err := tx.QueryRow(ctx,
				"insert into public.conversations (tenant_id, user_id) values ($1, $2) returning id::text", tenantID, userID).
				Scan(&conversationID); err != nil {
				return err
			}
		}
		for _, m := range []Message{{"user", question}, {"assistant", answer}} {
			if _, err := tx.Exec(ctx,
				"insert into public.messages (conversation_id, role, content) values ($1, $2, $3)",
				conversationID, m.Role, m.Content); err != nil {
				return err
			}
		}
		return nil
	})
	return conversationID, err
}

// Chunk is one search result.
type Chunk struct {
	Document   string  `json:"document"`
	Page       *int    `json:"page,omitempty"`
	Content    string  `json:"content"`
	Similarity float64 `json:"similarity"`
}

// SearchChunks returns the limit chunks of a tenant closest to embedding.
func (s *Store) SearchChunks(ctx context.Context, userID, tenantID string, embedding []float32, limit int) ([]Chunk, error) {
	vec, err := json.Marshal(embedding) // pgvector's text form is a JSON array
	if err != nil {
		return nil, err
	}
	var chunks []Chunk
	err = s.asUser(ctx, userID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select d.name, c.page, c.content, 1 - (c.embedding <=> $1::vector)
			from public.document_chunks c join public.documents d on d.id = c.document_id
			where c.tenant_id = $2
			order by c.embedding <=> $1::vector
			limit $3`, string(vec), tenantID, limit)
		if err != nil {
			return err
		}
		chunks, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Chunk])
		return err
	})
	return chunks, err
}
