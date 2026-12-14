package config

import (
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	set := func(db, issuer, storageKey, key string) {
		t.Setenv("DATABASE_URL", db)
		t.Setenv("KEYCLOAK_ISSUER", issuer)
		t.Setenv("KEYCLOAK_CLIENT_ID", "aiwidget-web")
		t.Setenv("SUPABASE_URL", "https://p.supabase.co/")
		t.Setenv("SUPABASE_SERVICE_KEY", storageKey)
		t.Setenv("SUPABASE_JWT_SECRET", "")
		t.Setenv("OPENROUTER_API_KEY", key)
	}
	set("postgresql://u:p@h/db", "http://localhost:8081/realms/chat-widget/", "sb_secret_x", "sk-or-x")
	c, err := Load()
	if err != nil || c.SupabaseURL != "https://p.supabase.co" || c.KeycloakIssuer != "http://localhost:8081/realms/chat-widget" ||
		c.KeycloakClientID != "aiwidget-web" || c.StorageBucket != "knowledge-base" {
		t.Errorf("%+v, %v", c, err)
	}
	set("host=h user=u password=a=b dbname=db", "http://localhost:8081/realms/chat-widget", "sb_secret_x", "sk-or-x")
	if _, err := Load(); err != nil {
		t.Errorf("keyword/value connection string: %v", err)
	}
	set("https://p.supabase.co", "http://localhost:8081", "sb_publishable_x", "sb_publishable_x")
	t.Setenv("SUPABASE_JWT_SECRET", "old")
	_, err = Load()
	for _, name := range []string{"DATABASE_URL", "KEYCLOAK_ISSUER", "SUPABASE_SERVICE_KEY", "SUPABASE_JWT_SECRET", "OPENROUTER_API_KEY"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s not reported: %v", name, err)
		}
	}
	set("postgresql://u:p@h/db", "http://localhost:8081/realms/chat-widget", "", "sk-or-x")
	if _, err := Load(); err != nil {
		t.Errorf("SUPABASE_URL without key (uploads off): %v", err)
	}
	t.Setenv("SUPABASE_URL", "")
	t.Setenv("SUPABASE_SERVICE_KEY", "sb_secret_x")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "SUPABASE_URL") {
		t.Errorf("key without SUPABASE_URL: %v", err)
	}
}
