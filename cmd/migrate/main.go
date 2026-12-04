// Command migrate applies SQL migration files to the database in DATABASE_URL,
// each in one transaction, for when the Supabase CLI is not at hand:
//
//	go run ./cmd/migrate supabase/migrations/20261204000001_widget.sql
//
// It does not track which files were applied; run each one once.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"cloud-orchestrator/internal/config"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) < 2 {
		return errors.New("usage: go run ./cmd/migrate FILE.sql...")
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
	for _, path := range os.Args[1:] {
		sql, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// The simple protocol runs a file of several statements at once.
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, string(sql), pgx.QueryExecModeSimpleProtocol)
			return err
		})
		if err != nil {
			return fmt.Errorf("%s: %w (nothing of this file was applied)", path, err)
		}
		fmt.Println("applied", path)
	}
	return nil
}
