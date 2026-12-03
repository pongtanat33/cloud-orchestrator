package config

import (
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	set := func(db, jwt, key string) {
		t.Setenv("SUPABASE_URL", "https://p.supabase.co/")
		t.Setenv("DATABASE_URL", db)
		t.Setenv("SUPABASE_JWT_SECRET", jwt)
		t.Setenv("OPENROUTER_API_KEY", key)
	}
	set("postgresql://u:p@h/db", "", "sk-or-x")
	if c, err := Load(); err != nil || c.SupabaseURL != "https://p.supabase.co" {
		t.Errorf("%+v, %v", c, err)
	}
	set("host=h user=u password=a=b dbname=db", "", "sk-or-x")
	if _, err := Load(); err != nil {
		t.Errorf("keyword/value connection string: %v", err)
	}
	set("https://p.supabase.co", "sb_publishable_x", "sb_publishable_x")
	_, err := Load()
	for _, name := range []string{"DATABASE_URL", "SUPABASE_JWT_SECRET", "OPENROUTER_API_KEY"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s not reported: %v", name, err)
		}
	}
}
