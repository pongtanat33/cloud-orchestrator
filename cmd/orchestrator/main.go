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
	"strings"
	"syscall"
	"time"

	"cloud-orchestrator/internal/agents"
	"cloud-orchestrator/internal/api"
	"cloud-orchestrator/internal/auth"
	"cloud-orchestrator/internal/config"
	"cloud-orchestrator/internal/objstore"
	"cloud-orchestrator/internal/openrouter"
	"cloud-orchestrator/internal/planner"
	"cloud-orchestrator/internal/store"
	"cloud-orchestrator/internal/visitor"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "orchestrator:", err)
		os.Exit(1)
	}
}

func run() error {
	ignored, err := config.LoadDotEnv(".env")
	if err != nil {
		return err
	}
	if len(ignored) > 0 {
		fmt.Fprintf(os.Stderr, "warning: .env is ignored for %s: already set in this shell to another value. Unset them or open a new terminal.\n", strings.Join(ignored, ", "))
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Info("connecting to database")
	dbCtx, cancelDB := context.WithTimeout(ctx, 20*time.Second)
	db, err := store.Open(dbCtx, cfg.DatabaseURL)
	cancelDB()
	if err != nil {
		return fmt.Errorf("connect to database (is its port reachable from this network?): %w", err)
	}
	defer db.Close()

	llm := &openrouter.Client{BaseURL: cfg.OpenRouterURL, Key: cfg.OpenRouterKey, Model: cfg.Model,
		EmbeddingModel: cfg.EmbeddingModel, HTTP: &http.Client{Timeout: 2 * time.Minute}}
	registry := agents.NewRegistry()
	secret := []byte(cfg.WidgetTokenSecret)
	if len(secret) == 0 {
		log.Warn("WIDGET_TOKEN_SECRET is not set: widget visitors get new sessions after every restart")
		secret = visitor.RandomSecret()
	}
	visitors, err := visitor.NewIssuer(secret, 24*time.Hour)
	if err != nil {
		return err
	}
	s := &api.Server{
		Verifier: auth.New(cfg.KeycloakIssuer, cfg.KeycloakClientID, cfg.KeycloakAudience),
		Store:    db,
		Planner: &planner.Planner{LLM: llm, Log: log, Sources: []planner.Source{
			&planner.KnowledgeBase{Embedder: llm, Store: db, VisitorStore: db, Log: log},
			registry,
		}},
		Registry:       registry,
		AgentHandler:   &agents.Handler{Auth: db, Registry: registry, Log: log},
		AllowedOrigins: cfg.AllowedOrigins,
		Log:            log,
		Widget:         db,
		Visitors:       visitors,
		Admin:          db,
		Embedder:       llm,
	}
	if cfg.SupabaseURL != "" && cfg.SupabaseServiceKey != "" {
		s.Files = objstore.New(cfg.SupabaseURL, cfg.SupabaseServiceKey, cfg.StorageBucket)
	} else {
		log.Warn("SUPABASE_SERVICE_KEY is not set: knowledge uploads are refused")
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
	s.WaitIngestion(sctx) // files being indexed
	registry.CloseAll()
	if errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}
