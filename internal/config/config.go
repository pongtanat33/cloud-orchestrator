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
	// KeycloakIssuer is the realm's URL, https://<host>/realms/<realm>; user
	// tokens must be issued by it.
	KeycloakIssuer string
	// KeycloakClientID is the frontend's client: tokens must have it in "azp".
	KeycloakClientID string
	// KeycloakAudience is also accepted in "aud", for tokens issued to other
	// clients with an audience mapper. Optional.
	KeycloakAudience string
	// SupabaseURL and SupabaseServiceKey are for Supabase Storage, where
	// uploaded knowledge files are kept. Without the key, uploads are refused.
	SupabaseURL        string
	SupabaseServiceKey string
	StorageBucket      string
	OpenRouterKey      string
	OpenRouterURL      string
	Model              string
	EmbeddingModel     string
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
		ListenAddr:         optional("LISTEN_ADDR", ":8080"),
		DatabaseURL:        required("DATABASE_URL"),
		KeycloakIssuer:     strings.TrimRight(required("KEYCLOAK_ISSUER"), "/"),
		KeycloakClientID:   required("KEYCLOAK_CLIENT_ID"),
		KeycloakAudience:   os.Getenv("KEYCLOAK_AUDIENCE"),
		SupabaseURL:        strings.TrimRight(os.Getenv("SUPABASE_URL"), "/"),
		SupabaseServiceKey: os.Getenv("SUPABASE_SERVICE_KEY"),
		StorageBucket:      optional("STORAGE_BUCKET", "knowledge-base"),
		OpenRouterKey:      required("OPENROUTER_API_KEY"),
		OpenRouterURL:      strings.TrimRight(optional("OPENROUTER_BASE_URL", "https://openrouter.ai/api/v1"), "/"),
		Model:              optional("OPENROUTER_MODEL", "anthropic/claude-sonnet-5.5"),
		EmbeddingModel:     optional("EMBEDDING_MODEL", "openai/text-embedding-3-small"),
		WidgetTokenSecret:  os.Getenv("WIDGET_TOKEN_SECRET"),
	}
	if c.WidgetTokenSecret != "" && len(c.WidgetTokenSecret) < 32 {
		errs = append(errs, errors.New("WIDGET_TOKEN_SECRET must have at least 32 characters (openssl rand -hex 32)"))
	}
	// Both postgresql:// URLs and "host=... password=..." strings are valid.
	if strings.HasPrefix(c.DatabaseURL, "http://") || strings.HasPrefix(c.DatabaseURL, "https://") {
		errs = append(errs, errors.New("DATABASE_URL must be a Postgres connection string, not the project URL"))
	}
	if c.KeycloakIssuer != "" && !strings.Contains(c.KeycloakIssuer, "/realms/") {
		errs = append(errs, errors.New("KEYCLOAK_ISSUER must be the realm URL, such as https://auth.example.com/realms/aiwidget"))
	}
	if os.Getenv("SUPABASE_JWT_SECRET") != "" {
		errs = append(errs, errors.New("SUPABASE_JWT_SECRET is no longer used: users sign in with Keycloak. Remove it from .env"))
	}
	// The publishable key would make every upload fail with a permission error.
	if strings.HasPrefix(c.SupabaseServiceKey, "sb_publishable_") {
		errs = append(errs, errors.New("SUPABASE_SERVICE_KEY must be the secret key (sb_secret_...) or the legacy service_role key, not the publishable key"))
	}
	if c.SupabaseServiceKey != "" && c.SupabaseURL == "" {
		errs = append(errs, errors.New("SUPABASE_SERVICE_KEY is set but SUPABASE_URL is not"))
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
