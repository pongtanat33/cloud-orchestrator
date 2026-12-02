// Command orchestrator is the cloud backend. It accepts connections from Local
// Go Agents, and answers questions from the web frontend with the tenant's data.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cloud-orchestrator/internal/agents"
	"cloud-orchestrator/internal/api"
	"cloud-orchestrator/internal/auth"
	"cloud-orchestrator/internal/config"
	"cloud-orchestrator/internal/openrouter"
	"cloud-orchestrator/internal/planner"
	"cloud-orchestrator/internal/store"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "orchestrator:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	defer db.Close()

	llm := &openrouter.Client{BaseURL: cfg.OpenRouterURL, Key: cfg.OpenRouterKey, Model: cfg.Model,
		EmbeddingModel: cfg.EmbeddingModel, HTTP: &http.Client{Timeout: 2 * time.Minute}}
	registry := agents.NewRegistry()
	s := &api.Server{
		Verifier: auth.New(cfg.SupabaseURL, cfg.SupabaseJWTSecret),
		Store:    db,
		Planner: &planner.Planner{LLM: llm, Log: log, Sources: []planner.Source{
			&planner.KnowledgeBase{Embedder: llm, Store: db, Log: log},
			registry,
		}},
		Registry:       registry,
		AgentHandler:   &agents.Handler{Auth: db, Registry: registry, Log: log},
		AllowedOrigins: cfg.AllowedOrigins,
		Log:            log,
	}
	srv := &http.Server{Addr: cfg.ListenAddr, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}

	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Info("listening", "addr", cfg.ListenAddr, "model", cfg.Model)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	// Requests in flight may still need an agent, so agents are closed last.
	sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = srv.Shutdown(sctx)
	registry.CloseAll()
	if errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}
