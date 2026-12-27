package storage

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"

	sqlmigrations "github.com/aranlucas/agents/migrations/sqlite"
	"google.golang.org/adk/v2/session/database"
)

type migration struct {
	version string
	source  string
}

// migrations are the embedded *.sql files in filename order. A file's version
// is its name without the extension; append new files, never edit applied ones.
var migrations = func() []migration {
	names, err := fs.Glob(sqlmigrations.FS, "*.sql")
	if err != nil || len(names) == 0 {
		panic(fmt.Sprintf("no embedded migrations: %v", err))
	}
	slices.Sort(names)
	result := make([]migration, 0, len(names))
	for _, name := range names {
		source, err := fs.ReadFile(sqlmigrations.FS, name)
		if err != nil {
			panic(fmt.Sprintf("read migration %s: %v", name, err))
		}
		result = append(result, migration{version: strings.TrimSuffix(path.Base(name), ".sql"), source: string(source)})
	}
	return result
}()

// LatestMigrationVersion is the newest embedded schema version.
var LatestMigrationVersion = migrations[len(migrations)-1].version

// adkSessionTables are owned by ADK's session service, not by migrations.
var adkSessionTables = []string{"sessions", "events", "app_states", "user_states"}

// Migrate applies the embedded migrations and ADK's session schema. It is
// idempotent and runs at every gateway start.
func (d *DB) Migrate(ctx context.Context) error {
	for _, item := range migrations {
		if err := d.runMigration(ctx, item.version, item.source); err != nil {
			return err
		}
	}
	service, err := d.adkSessionService()
	if err != nil {
		return err
	}
	if err := database.AutoMigrate(service); err != nil {
		return fmt.Errorf("migrate session tables: %w", err)
	}
	return nil
}

func (d *DB) runMigration(ctx context.Context, version, source string) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("apply migration %s: begin transaction: %w", version, err)
	}
	defer func() { _ = tx.Rollback() }()
	// The driver runs the whole script, including CREATE TRIGGER bodies. The
	// marker joins the same transaction, so a failure leaves neither half.
	if _, err := tx.ExecContext(ctx, source); err != nil {
		return fmt.Errorf("apply migration %s: %w", version, err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (?, ?)", version, time.Now().UTC().UnixMilli()); err != nil {
		return fmt.Errorf("apply migration %s: record version: %w", version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("apply migration %s: commit: %w", version, err)
	}
	return nil
}

// Health is the readiness check: it verifies every migration marker and the
// ADK session tables. It reads SQLite metadata only, never tenant data.
func (d *DB) Health(ctx context.Context) error {
	versions := make([]any, 0, len(migrations))
	for _, item := range migrations {
		versions = append(versions, item.version)
	}
	tables := make([]any, 0, len(adkSessionTables))
	for _, table := range adkSessionTables {
		tables = append(tables, table)
	}
	results, err := d.Run(ctx,
		Statement{SQL: "SELECT COUNT(*) AS present FROM schema_migrations WHERE version IN (" + placeholders(len(versions)) + ")", Params: versions},
		Statement{SQL: "SELECT COUNT(*) AS present FROM sqlite_schema WHERE type = 'table' AND name IN (" + placeholders(len(tables)) + ")", Params: tables},
	)
	if err != nil || len(results) != 2 {
		return ErrSchemaNotReady
	}
	for index, want := range []int{len(versions), len(tables)} {
		if len(results[index].Rows) != 1 {
			return ErrSchemaNotReady
		}
		var row struct {
			Present int `json:"present"`
		}
		if json.Unmarshal(results[index].Rows[0], &row) != nil || row.Present != want {
			return ErrSchemaNotReady
		}
	}
	return nil
}

func placeholders(count int) string {
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}
