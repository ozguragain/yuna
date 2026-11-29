// Command schemadump mirrors the ai schema into a JSON file the engine reads.
//
// It is an operator tool, not a service: it connects as ai_readonly, reads the
// catalog and writes one file. The engine never dials Postgres.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ozguragain/yuna/orchestrator/internal/config"
)

func main() {
	path := flag.String("out", "", "output path (default: SCHEMADUMP_PATH)")
	flag.Parse()

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if *path == "" {
		*path = cfg.Dump.Path
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := run(ctx, cfg, *path); err != nil {
		log.Fatalf("schemadump: %v", err)
	}
	log.Printf("schemadump: wrote %s", *path)
}

func run(ctx context.Context, cfg config.Config, path string) error {
	poolConfig, err := pgxpool.ParseConfig(cfg.Postgres.DSN())
	if err != nil {
		return fmt.Errorf("dsn: %w", err)
	}
	// One connection: the CLI shares the role's CONNECTION LIMIT with the server,
	// and the catalog reads are strictly sequential.
	poolConfig.MaxConns = 1

	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer pool.Close()

	catalog, err := readCatalog(ctx, pool, cfg.Postgres.Database, sourceSchema)
	if err != nil {
		return err
	}
	body, err := render(catalog, time.Now().UTC())
	if err != nil {
		return err
	}
	return writeAtomic(path, body)
}

func writeAtomic(path string, body []byte) error {
	tmp, err := os.CreateTemp(fileDir(path), ".schema_dump-*.json")
	if err != nil {
		return fmt.Errorf("temp file: %w", err)
	}
	defer os.Remove(tmp.Name())

	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return fmt.Errorf("write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return fmt.Errorf("chmod: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

func fileDir(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			return path[:i+1]
		}
	}
	return "."
}
