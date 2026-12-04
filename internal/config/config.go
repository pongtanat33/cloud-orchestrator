// Package config reads the orchestrator's settings from the environment.
package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Config holds every setting. Secrets come only from the environment.
type Config struct {
	ListenAddr string
	// DatabaseURL is the Supabase Postgres connection string.
	DatabaseURL string
	// SupabaseURL is https://<project>.supabase.co; user tokens must be issued by it.
	SupabaseURL string
	// SupabaseJWTSecret is only for projects still on the legacy HS256 secret.
	// When empty, tokens are verified with the project's public keys.
	SupabaseJWTSecret string
	OpenRouterKey     string
	OpenRouterURL     string
	Model             string
	EmbeddingModel    string
	// AllowedOrigins are the browser origins that may call the API.
	AllowedOrigins []string
	// WidgetTokenSecret signs the session tokens of website visitors. When
	// empty a random one is used, and visitors get new sessions after a
	// restart.
	WidgetTokenSecret string
}

// Load reads the environment and reports every missing variable at once.
func Load() (Config, error) {
	var errs []error
	required := func(name string) string {
		v := os.Getenv(name)
		if v == "" {
			errs = append(errs, fmt.Errorf("%s is required", name))
		}
		return v
	}
	c := Config{
		ListenAddr:        optional("LISTEN_ADDR", ":8080"),
		DatabaseURL:       required("DATABASE_URL"),
		SupabaseURL:       strings.TrimRight(required("SUPABASE_URL"), "/"),
		SupabaseJWTSecret: os.Getenv("SUPABASE_JWT_SECRET"),
		OpenRouterKey:     required("OPENROUTER_API_KEY"),
		OpenRouterURL:     strings.TrimRight(optional("OPENROUTER_BASE_URL", "https://openrouter.ai/api/v1"), "/"),
		Model:             optional("OPENROUTER_MODEL", "anthropic/claude-sonnet-5.5"),
		EmbeddingModel:    optional("EMBEDDING_MODEL", "openai/text-embedding-3-small"),
		WidgetTokenSecret: os.Getenv("WIDGET_TOKEN_SECRET"),
	}
	if c.WidgetTokenSecret != "" && len(c.WidgetTokenSecret) < 32 {
		errs = append(errs, errors.New("WIDGET_TOKEN_SECRET must have at least 32 characters (openssl rand -hex 32)"))
	}
	// Both postgresql:// URLs and "host=... password=..." strings are valid.
	if strings.HasPrefix(c.DatabaseURL, "http://") || strings.HasPrefix(c.DatabaseURL, "https://") {
		errs = append(errs, errors.New("DATABASE_URL must be a Postgres connection string, not the project URL"))
	}
	// The publishable key is public: as a signing secret it would let anyone
	// forge a user's token.
	if strings.HasPrefix(c.SupabaseJWTSecret, "sb_") {
		errs = append(errs, errors.New("SUPABASE_JWT_SECRET is set to a Supabase API key; leave it empty unless the project uses the legacy JWT secret"))
	}
	if strings.HasPrefix(c.OpenRouterKey, "sb_") {
		errs = append(errs, errors.New("OPENROUTER_API_KEY is set to a Supabase API key"))
	}
	for _, o := range strings.Split(os.Getenv("ALLOWED_ORIGINS"), ",") {
		if o = strings.TrimRight(strings.TrimSpace(o), "/"); o != "" {
			c.AllowedOrigins = append(c.AllowedOrigins, o)
		}
	}
	return c, errors.Join(errs...)
}

func optional(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
