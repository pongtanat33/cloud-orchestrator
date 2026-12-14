package store

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"
)

// TestAdminIntegration needs ORCH_ADMIN_TEST_DSN: a DISPOSABLE database with
// all of supabase/migrations applied (plain PostgreSQL with
// dev/supabase_shim.sql works). It creates tenants with random ids and leaves
// them there.
func TestAdminIntegration(t *testing.T) {
	dsn := os.Getenv("ORCH_ADMIN_TEST_DSN")
	if dsn == "" {
		t.Skip("ORCH_ADMIN_TEST_DSN is not set")
	}
	ctx := context.Background()
	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var user, other string
	if err := s.pool.QueryRow(ctx, "select gen_random_uuid()::text, gen_random_uuid()::text").Scan(&user, &other); err != nil {
		t.Fatal(err)
	}

	// Keycloak users are not in auth.users. Concurrent signups make one tenant.
	var wg sync.WaitGroup
	results := make([]error, 5)
	created := make([]NewTenant, 5)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			created[i], results[i] = s.CreateTenant(ctx, user, "บริษัท ทดสอบ", []string{"https://shop.example"})
		}()
	}
	wg.Wait()
	var nt NewTenant
	ok := 0
	for i, err := range results {
		switch {
		case err == nil:
			ok++
			nt = created[i]
		case !errors.Is(err, ErrTenantExists):
			t.Fatal(err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d tenants created", ok)
	}
	tenant := nt.Tenant.ID

	if got, err := s.ResolveTenant(ctx, user, ""); err != nil || got != tenant {
		t.Fatalf("ResolveTenant: %q %v", got, err)
	}
	if _, err := s.ResolveTenant(ctx, other, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stranger: %v", err)
	}
	if a, err := s.AuthenticateAgent(ctx, nt.AgentToken); err != nil || a.TenantID != tenant || a.ID != DefaultAgentID {
		t.Fatalf("agent token: %+v %v", a, err)
	}
	ws, err := s.WidgetSettings(ctx, tenant)
	if err != nil || !ws.AllowsOrigin("https://shop.example") || ws.AllowsOrigin("https://evil.example") {
		t.Fatalf("widget settings: %+v %v", ws, err)
	}
	if err := s.SetWidgetOrigins(ctx, tenant, nil); err != nil {
		t.Fatal(err)
	}
	if ws, _ := s.WidgetSettings(ctx, tenant); ws.AllowsOrigin("https://shop.example") {
		t.Fatal("origin still allowed")
	}
	rotated, err := s.CreateAgent(ctx, Agent{TenantID: tenant, ID: DefaultAgentID}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AuthenticateAgent(ctx, nt.AgentToken); !errors.Is(err, ErrNotFound) {
		t.Fatal("old agent token still works")
	}
	if _, err := s.AuthenticateAgent(ctx, rotated); err != nil {
		t.Fatal(err)
	}

	// The member's conversations work without an auth.users row.
	conv, err := s.SaveTurn(ctx, user, tenant, "", "q1", "a1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveTurn(ctx, user, tenant, conv, "q2", "a2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveWidgetTurn(ctx, tenant, other, "https://shop.example", "", "wq", "wa"); err != nil {
		t.Fatal(err)
	}
	u, err := s.Usage(ctx, tenant, time.Now().Add(-time.Hour))
	if err != nil || u.AppMessages != 2 || u.WidgetMessages != 1 || u.Total != 3 {
		t.Fatalf("usage: %+v %v", u, err)
	}
	if u, _ := s.Usage(ctx, tenant, time.Now().Add(time.Hour)); u.Total != 0 {
		t.Fatalf("usage in the future: %+v", u)
	}

	doc, err := s.CreateDocument(ctx, tenant, "คู่มือ.pdf", "application/pdf", 123, func(id string) string { return tenant + "/" + id + ".pdf" })
	if err != nil || doc.Status != "processing" || doc.StoragePath != tenant+"/"+doc.ID+".pdf" {
		t.Fatalf("CreateDocument: %+v %v", doc, err)
	}
	vec := make([]float32, 1536)
	vec[0] = 1 // a zero vector has no cosine distance
	if err := s.FinishDocument(ctx, tenant, doc.ID, []ChunkRow{{Page: 1, Content: "ข้อ 1", Embedding: vec}, {Content: "ข้อ 2", Embedding: vec}}, ""); err != nil {
		t.Fatal(err)
	}
	// Another tenant cannot finish or delete it.
	if err := s.FinishDocument(ctx, "00000000-0000-0000-0000-000000000000", doc.ID, nil, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteDocument(ctx, "00000000-0000-0000-0000-000000000000", doc.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete by another tenant: %v", err)
	}
	docs, err := s.Documents(ctx, tenant)
	if err != nil || len(docs) != 1 || docs[0].Status != "ready" || docs[0].ChunkCount != 2 || docs[0].Name != "คู่มือ.pdf" {
		t.Fatalf("Documents: %+v %v", docs, err)
	}
	if chunks, err := s.SearchChunks(ctx, user, tenant, vec, 10); err != nil || len(chunks) != 2 {
		t.Fatalf("member search: %d %v", len(chunks), err)
	}
	if chunks, err := s.SearchChunks(ctx, other, tenant, vec, 10); err != nil || len(chunks) != 0 {
		t.Fatalf("stranger search: %d %v", len(chunks), err)
	}

	failed, _ := s.CreateDocument(ctx, tenant, "scan.pdf", "application/pdf", 1, func(id string) string { return id })
	if err := s.FinishDocument(ctx, tenant, failed.ID, nil, "no text"); err != nil {
		t.Fatal(err)
	}
	docs, _ = s.Documents(ctx, tenant)
	if docs[0].Status != "failed" || docs[0].Error != "no text" {
		t.Fatalf("failed document: %+v", docs[0])
	}

	deleted, err := s.DeleteDocument(ctx, tenant, doc.ID)
	if err != nil || deleted.StoragePath == "" {
		t.Fatalf("DeleteDocument: %+v %v", deleted, err)
	}
	var left int
	_ = s.pool.QueryRow(ctx, "select count(*) from public.document_chunks where document_id = $1", doc.ID).Scan(&left)
	if left != 0 {
		t.Fatalf("%d chunks left", left)
	}
	// Finishing a deleted document is a no-op.
	if err := s.FinishDocument(ctx, tenant, doc.ID, []ChunkRow{{Content: "x", Embedding: vec}}, ""); err != nil {
		t.Fatal(err)
	}
}
