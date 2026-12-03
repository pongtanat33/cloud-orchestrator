// Command newagent registers a Local Go Agent for a tenant and prints its
// bearer token once. Only a hash of the token is stored.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"cloud-orchestrator/internal/config"
	"cloud-orchestrator/internal/store"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "newagent:", err)
		os.Exit(1)
	}
}

func run() error {
	tenant := flag.String("tenant", "", "tenant UUID")
	id := flag.String("id", "", "agent id, the same as agent.id in the agent's config.yaml")
	rotate := flag.Bool("rotate", false, "replace the token of an existing agent")
	flag.Parse()
	ignored, err := config.LoadDotEnv(".env")
	if err != nil {
		return err
	}
	if len(ignored) > 0 {
		fmt.Fprintf(os.Stderr, "warning: .env is ignored for %s: already set in this shell to another value. Unset them or open a new terminal.\n", strings.Join(ignored, ", "))
	}
	url := os.Getenv("DATABASE_URL")
	if *tenant == "" || *id == "" || url == "" {
		return errors.New("-tenant, -id and the environment variable DATABASE_URL are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := store.Open(ctx, url)
	if err != nil {
		return err
	}
	defer db.Close()
	token, err := db.CreateAgent(ctx, store.Agent{TenantID: *tenant, ID: *id}, *rotate)
	if errors.Is(err, store.ErrAgentExists) {
		return errors.New("this agent already exists; use -rotate to replace its token")
	}
	if err != nil {
		return err
	}
	fmt.Println(token)
	return nil
}
