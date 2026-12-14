// Command migrate applies SQL migration files to the database in DATABASE_URL,
// each in one transaction, for when the Supabase CLI is not at hand:
//
//	go run ./cmd/migrate supabase/migrations/20261204000001_widget.sql
//	go run ./cmd/migrate status
//
// Applied files are recorded by file name in the schema_migrations table, in
// the same transaction as the file itself; a file already recorded is skipped.
// status lists the recorded files and the files in supabase/migrations that
// are not recorded yet.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"cloud-orchestrator/internal/config"
)

const migrationsDir = "supabase/migrations"

const createTrackingTable = `CREATE TABLE IF NOT EXISTS schema_migrations (
	filename   TEXT PRIMARY KEY,
	applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
)`

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) < 2 {
		return errors.New("usage: go run ./cmd/migrate FILE.sql... | status")
	}
	ignored, err := config.LoadDotEnv(".env")
	if err != nil {
		return err
	}
	if len(ignored) > 0 {
		fmt.Fprintf(os.Stderr, "warning: .env is ignored for %s: already set in this shell.\n", strings.Join(ignored, ", "))
	}
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return errors.New("DATABASE_URL is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, createTrackingTable); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	if os.Args[1] == "status" {
		return status(ctx, conn)
	}
	for _, path := range os.Args[1:] {
		if err := apply(ctx, conn, path); err != nil {
			return err
		}
	}
	return nil
}

// apply runs one file and records it, in one transaction, unless its file
// name is already recorded.
func apply(ctx context.Context, conn *pgx.Conn, path string) error {
	name := filepath.Base(path)
	sql, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	skipped := false
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		// Serialize concurrent runs, so two of them cannot both apply a file.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('schema_migrations'))"); err != nil {
			return err
		}
		var done bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE filename = $1)", name).Scan(&done); err != nil {
			return err
		}
		if done {
			skipped = true
			return nil
		}
		// The simple protocol runs a file of several statements at once.
		if _, err := tx.Exec(ctx, string(sql), pgx.QueryExecModeSimpleProtocol); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (filename) VALUES ($1)", name)
		return err
	})
	if err != nil {
		return fmt.Errorf("%s: %w (nothing of this file was applied)", path, err)
	}
	if skipped {
		fmt.Println("already applied:", name)
	} else {
		fmt.Println("applied", path)
	}
	return nil
}

func status(ctx context.Context, conn *pgx.Conn) error {
	rows, err := conn.Query(ctx, "SELECT filename, applied_at FROM schema_migrations ORDER BY filename")
	if err != nil {
		return err
	}
	applied := map[string]bool{}
	fmt.Println("Applied:")
	for rows.Next() {
		var name string
		var at time.Time
		if err := rows.Scan(&name, &at); err != nil {
			return err
		}
		applied[name] = true
		fmt.Printf("  %s  %s\n", at.Local().Format("2006-01-02 15:04:05 MST"), name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(applied) == 0 {
		fmt.Println("  (none)")
	}

	files, err := filepath.Glob(filepath.Join(migrationsDir, "*.sql"))
	if err != nil {
		return err
	}
	sort.Strings(files)
	fmt.Printf("Pending (in %s):\n", migrationsDir)
	pending := 0
	for _, f := range files {
		if name := filepath.Base(f); !applied[name] {
			fmt.Println("  " + name)
			pending++
		}
	}
	if pending == 0 {
		fmt.Println("  (none)")
	}
	return nil
}
