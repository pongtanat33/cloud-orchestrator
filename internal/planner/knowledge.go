package planner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"cloud-orchestrator/internal/store"
)

const chunksPerSearch = 8

// KnowledgeBase is the RAG source: semantic search over a tenant's embedded
// documents.
type KnowledgeBase struct {
	Embedder interface {
		Embed(ctx context.Context, text string) ([]float32, error)
	}
	Store interface {
		SearchChunks(ctx context.Context, userID, tenantID string, embedding []float32, limit int) ([]store.Chunk, error)
	}
	// VisitorStore searches for website visitors, who are not tenant members
	// and so cannot pass row level security. Without it visitors get no
	// knowledge base.
	VisitorStore interface {
		SearchTenantChunks(ctx context.Context, tenantID string, embedding []float32, limit int) ([]store.Chunk, error)
	}
	Log *slog.Logger
}

// Tools implements Source.
func (k *KnowledgeBase) Tools(_ context.Context, caller Caller) ([]Tool, error) {
	if caller.Visitor && k.VisitorStore == nil {
		return nil, nil
	}
	return []Tool{{
		Name: "search_knowledge_base",
		Description: "Semantic search over the documents the company has uploaded: policies, manuals, product specifications. " +
			"Returns the closest passages, which are not necessarily relevant.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "what to look for, as a full phrase in the documents' likely language"},
			},
			"required": []string{"query"},
		},
		Route: RouteKnowledgeBase,
		Call: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Query string `json:"query"`
			}
			if err := json.Unmarshal(args, &in); err != nil || in.Query == "" {
				return "", errors.New("query must be a non-empty string")
			}
			chunks, err := k.search(ctx, caller, in.Query)
			if err != nil {
				k.Log.Error("knowledge base search failed", "tenant_id", caller.TenantID, "err", err)
				return "", errors.New("the knowledge base is unavailable right now")
			}
			if len(chunks) == 0 {
				return "The knowledge base has no documents.", nil
			}
			out, err := json.Marshal(chunks)
			return string(out), err
		},
	}}, nil
}

func (k *KnowledgeBase) search(ctx context.Context, caller Caller, query string) ([]store.Chunk, error) {
	vec, err := k.Embedder.Embed(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}
	if caller.Visitor {
		return k.VisitorStore.SearchTenantChunks(ctx, caller.TenantID, vec, chunksPerSearch)
	}
	return k.Store.SearchChunks(ctx, caller.UserID, caller.TenantID, vec, chunksPerSearch)
}
