package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
)

// The queries in this file are for website visitors, who are not Supabase
// users, so they run with the orchestrator's own role and row level security
// does not apply. Every query filters by tenant and, where it matters, by
// visitor.

// WidgetSettings is a tenant's widget configuration.
type WidgetSettings struct {
	Enabled        bool
	AllowedOrigins []string
	AgentTools     bool
}

// AllowsOrigin reports whether a page at origin may use the widget.
func (w WidgetSettings) AllowsOrigin(origin string) bool {
	return w.Enabled && (slices.Contains(w.AllowedOrigins, "*") || (origin != "" && slices.Contains(w.AllowedOrigins, origin)))
}

// WidgetSettings returns a tenant's settings, or ErrNotFound when the tenant
// has not set up the widget.
func (s *Store) WidgetSettings(ctx context.Context, tenantID string) (WidgetSettings, error) {
	var w WidgetSettings
	err := s.pool.QueryRow(ctx,
		"select enabled, allowed_origins, agent_tools from public.widget_settings where tenant_id = $1", tenantID).
		Scan(&w.Enabled, &w.AllowedOrigins, &w.AgentTools)
	if errors.Is(err, pgx.ErrNoRows) {
		return WidgetSettings{}, ErrNotFound
	}
	return w, err
}

// WidgetHistory returns the last limit messages of a visitor's conversation,
// oldest first.
func (s *Store) WidgetHistory(ctx context.Context, tenantID, visitorID, conversationID string, limit int) ([]Message, error) {
	var found bool
	if err := s.pool.QueryRow(ctx,
		"select exists (select 1 from public.widget_conversations where id = $1 and tenant_id = $2 and visitor_id = $3)",
		conversationID, tenantID, visitorID).Scan(&found); err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNotFound
	}
	rows, err := s.pool.Query(ctx,
		"select role, content from public.widget_messages where conversation_id = $1 order by id desc limit $2", conversationID, limit)
	if err != nil {
		return nil, err
	}
	msgs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Message])
	slices.Reverse(msgs)
	return msgs, err
}

// SaveWidgetTurn appends a question and its answer to a visitor's
// conversation, creating it when conversationID is empty.
func (s *Store) SaveWidgetTurn(ctx context.Context, tenantID, visitorID, origin, conversationID, question, answer string) (string, error) {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if conversationID == "" {
			if err := tx.QueryRow(ctx,
				"insert into public.widget_conversations (tenant_id, visitor_id, origin) values ($1, $2, $3) returning id::text",
				tenantID, visitorID, origin).Scan(&conversationID); err != nil {
				return err
			}
		}
		for _, m := range []Message{{"user", question}, {"assistant", answer}} {
			if _, err := tx.Exec(ctx,
				"insert into public.widget_messages (conversation_id, role, content) values ($1, $2, $3)",
				conversationID, m.Role, m.Content); err != nil {
				return err
			}
		}
		return nil
	})
	return conversationID, err
}

// SearchTenantChunks is SearchChunks for website visitors.
func (s *Store) SearchTenantChunks(ctx context.Context, tenantID string, embedding []float32, limit int) ([]Chunk, error) {
	vec, err := json.Marshal(embedding)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		select d.name, c.page, c.content, 1 - (c.embedding <=> $1::vector)
		from public.document_chunks c join public.documents d on d.id = c.document_id
		where c.tenant_id = $2 and d.tenant_id = $2
		order by c.embedding <=> $1::vector
		limit $3`, string(vec), tenantID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Chunk])
}
