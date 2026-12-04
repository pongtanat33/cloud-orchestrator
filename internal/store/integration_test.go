package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

const (
	tenantA = "aaaaaaaa-0000-0000-0000-000000000000"
	tenantB = "bbbbbbbb-0000-0000-0000-000000000000"
	alice   = "a11ce000-0000-0000-0000-000000000000" // member of A
	bob     = "b0b00000-0000-0000-0000-000000000000" // member of B
	carol   = "ca401000-0000-0000-0000-000000000000" // member of A and B
)

// TestIntegration applies the migration to the database in ORCH_TEST_DSN, which
// must be an EMPTY, DISPOSABLE plain PostgreSQL, and checks tenant isolation.
func TestIntegration(t *testing.T) {
	dsn := os.Getenv("ORCH_TEST_DSN")
	if dsn == "" {
		t.Skip("ORCH_TEST_DSN is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	file := func(path string) string {
		t.Helper()
		b, err := os.ReadFile("../../" + path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	exec(file("dev/supabase_shim.sql"))
	migration := file("supabase/migrations/20261202000001_init.sql")
	var real bool
	if err := admin.QueryRow(ctx, "select exists (select 1 from pg_available_extensions where name = 'vector')").Scan(&real); err != nil {
		t.Fatal(err)
	}
	if !real {
		t.Log("pgvector is not installed here; using dev/fake_vector.sql")
		exec(file("dev/fake_vector.sql"))
		migration = strings.ReplaceAll(migration, "create extension if not exists vector with schema extensions;", "")
		migration = strings.ReplaceAll(migration, "vector(1536)", "vector")
	}
	exec(migration)
	exec(file("supabase/migrations/20261204000001_widget.sql"))
	exec("insert into auth.users values ($1), ($2), ($3)", alice, bob, carol)
	exec("insert into tenants (id, name) values ($1, 'A'), ($2, 'B')", tenantA, tenantB)
	exec("insert into tenant_members values ($1, $3), ($2, $4), ($1, $5), ($2, $5)", tenantA, tenantB, alice, bob, carol)

	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	t.Run("tenants", func(t *testing.T) {
		for _, c := range []struct {
			user, ask, want string
			err             error
		}{
			{alice, "", tenantA, nil}, {alice, tenantA, tenantA, nil}, {alice, tenantB, "", ErrNotFound},
			{carol, "", "", ErrTenantRequired}, {carol, tenantB, tenantB, nil},
			{"00000000-0000-0000-0000-000000000000", "", "", ErrNotFound},
		} {
			if got, err := s.ResolveTenant(ctx, c.user, c.ask); got != c.want || !errors.Is(err, c.err) {
				t.Errorf("%+v: %q, %v", c, got, err)
			}
		}
	})

	t.Run("agents", func(t *testing.T) {
		a := Agent{TenantID: tenantA, ID: "agent-1"}
		token, err := s.CreateAgent(ctx, a, false)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.AuthenticateAgent(ctx, token); got != a || err != nil {
			t.Errorf("%+v, %v", got, err)
		}
		if _, err := s.CreateAgent(ctx, a, false); !errors.Is(err, ErrAgentExists) {
			t.Errorf("duplicate: %v", err)
		}
		renewed, err := s.CreateAgent(ctx, a, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AuthenticateAgent(ctx, token); !errors.Is(err, ErrNotFound) {
			t.Errorf("rotated token still works: %v", err)
		}
		exec("update agents set revoked_at = now()")
		if _, err := s.AuthenticateAgent(ctx, renewed); !errors.Is(err, ErrNotFound) {
			t.Errorf("revoked token still works: %v", err)
		}
	})

	t.Run("conversations", func(t *testing.T) {
		id, err := s.SaveTurn(ctx, carol, tenantA, "", "q1", "a1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.SaveTurn(ctx, carol, tenantA, id, "q2", "a2"); err != nil {
			t.Fatal(err)
		}
		h, err := s.History(ctx, carol, tenantA, id, 3)
		if err != nil || len(h) != 3 || h[0].Content != "a1" || h[2].Content != "a2" {
			t.Errorf("history = %+v, %v", h, err)
		}
		// Not for a colleague, and not under the user's other tenant.
		for _, c := range [][2]string{{alice, tenantA}, {carol, tenantB}} {
			if _, err := s.History(ctx, c[0], c[1], id, 3); !errors.Is(err, ErrNotFound) {
				t.Errorf("%v reads it: %v", c, err)
			}
		}
		if _, err := s.SaveTurn(ctx, alice, tenantA, id, "q", "a"); err == nil {
			t.Error("a colleague added to the conversation")
		}
		if _, err := s.SaveTurn(ctx, alice, tenantB, "", "q", "a"); err == nil {
			t.Error("conversation created in a foreign tenant")
		}
	})

	t.Run("search", func(t *testing.T) {
		for tenant, name := range map[string]string{tenantA: "policy-a.pdf", tenantB: "policy-b.pdf"} {
			var doc string
			if err := admin.QueryRow(ctx, "insert into documents (tenant_id, name) values ($1, $2) returning id::text", tenant, name).Scan(&doc); err != nil {
				t.Fatal(err)
			}
			for i, text := range []string{"near", "far"} {
				exec("insert into document_chunks (tenant_id, document_id, page, content, embedding) values ($1, $2, 1, $3, $4::vector)",
					tenant, doc, text, vector(i))
			}
		}
		query := make([]float32, 1536)
		query[0], query[1] = 1, 0.1
		got, err := s.SearchChunks(ctx, alice, tenantA, query, 5)
		if err != nil || len(got) != 2 || got[0].Content != "near" || got[0].Document != "policy-a.pdf" || got[0].Similarity < 0.9 {
			t.Errorf("search = %+v, %v", got, err)
		}
		// Even if the tenant check were missed, RLS returns nothing.
		if got, err := s.SearchChunks(ctx, alice, tenantB, query, 5); err != nil || len(got) != 0 {
			t.Errorf("foreign search = %+v, %v", got, err)
		}
	})

	t.Run("widget", func(t *testing.T) {
		const v1, v2 = "11111111-0000-4000-8000-000000000000", "22222222-0000-4000-8000-000000000000"
		if _, err := s.WidgetSettings(ctx, tenantB); !errors.Is(err, ErrNotFound) {
			t.Errorf("tenant without widget: %v", err)
		}
		exec("insert into widget_settings (tenant_id, allowed_origins) values ($1, '{https://a.example}')", tenantA)
		w, err := s.WidgetSettings(ctx, tenantA)
		if err != nil || !w.AllowsOrigin("https://a.example") || w.AllowsOrigin("https://b.example") || w.AgentTools {
			t.Errorf("settings = %+v, %v", w, err)
		}
		id, err := s.SaveWidgetTurn(ctx, tenantA, v1, "https://a.example", "", "q1", "a1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.SaveWidgetTurn(ctx, tenantA, v1, "https://a.example", id, "q2", "a2"); err != nil {
			t.Fatal(err)
		}
		if h, err := s.WidgetHistory(ctx, tenantA, v1, id, 3); err != nil || len(h) != 3 || h[2].Content != "a2" {
			t.Errorf("history = %+v, %v", h, err)
		}
		for _, c := range [][2]string{{tenantA, v2}, {tenantB, v1}} {
			if _, err := s.WidgetHistory(ctx, c[0], c[1], id, 3); !errors.Is(err, ErrNotFound) {
				t.Errorf("%v reads it: %v", c, err)
			}
		}
		query := make([]float32, 1536)
		query[0] = 1
		if got, err := s.SearchTenantChunks(ctx, tenantA, query, 5); err != nil || len(got) != 2 || got[0].Document != "policy-a.pdf" {
			t.Errorf("visitor search = %+v, %v", got, err)
		}
		// Members read their tenant's visitor conversations; others do not.
		var n int
		for user, want := range map[string]int{alice: 1, bob: 0} {
			if err := s.asUser(ctx, user, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, "select count(*) from widget_conversations").Scan(&n)
			}); err != nil || n != want {
				t.Errorf("%s sees %d visitor conversations, want %d (%v)", user, n, want, err)
			}
		}
	})

	t.Run("row level security", func(t *testing.T) {
		count := func(user, table string) (n int, err error) {
			err = s.asUser(ctx, user, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, "select count(*) from "+table).Scan(&n)
			})
			return n, err
		}
		for table, want := range map[string]int{"tenants": 1, "tenant_members": 1, "documents": 1, "document_chunks": 2, "conversations": 0, "messages": 0} {
			if n, err := count(alice, table); n != want || err != nil {
				t.Errorf("alice sees %d rows of %s, want %d (%v)", n, table, want, err)
			}
		}
		if _, err := count(alice, "agents"); err == nil {
			t.Error("a user can read agents")
		}
		for _, sql := range []string{
			"insert into tenant_members values ('" + tenantB + "', '" + alice + "')",
			"update tenants set name = 'x'", "delete from documents",
		} {
			if err := s.asUser(ctx, alice, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, sql); return err }); err == nil {
				t.Errorf("allowed: %s", sql)
			}
		}
		// The role must not stick to the pooled connection.
		var role string
		if err := s.pool.QueryRow(ctx, "select current_user").Scan(&role); err != nil || role == "authenticated" {
			t.Errorf("role after a user transaction = %q, %v", role, err)
		}
	})
}

// vector returns the i-th unit vector in pgvector's text form.
func vector(i int) string {
	v := make([]string, 1536)
	for j := range v {
		v[j] = "0"
	}
	v[i] = "1"
	return "[" + strings.Join(v, ",") + "]"
}
