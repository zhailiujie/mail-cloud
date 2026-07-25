package storage

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// DB wraps SQLite with a serial write path.
type DB struct {
	sql *sql.DB
	mu  sync.Mutex // serializes writes
}

// Open opens SQLite at path with WAL and busy timeout.
func Open(path string) (*DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)", path)
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(1) // SQLite single writer; keep simple for light weight
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)

	db := &DB{sql: sqlDB}
	if err := db.execPragmas(); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if err := db.migrate(); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if err := db.ensureDefaultSettings(); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return db, nil
}

func (db *DB) execPragmas() error {
	pragmas := []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA foreign_keys=ON",
		"PRAGMA temp_store=MEMORY",
	}
	for _, p := range pragmas {
		if _, err := db.sql.Exec(p); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	return nil
}

func (db *DB) migrate() error {
	if _, err := db.sql.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return err
	}

	// Prefer embedded SQL from this package; fall back to reading ../migrations if present at build time via embed.
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		// Fallback: load from disk relative to working dir (dev).
		return db.migrateFromDisk()
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for i, name := range names {
		version := i + 1
		var exists int
		err := db.sql.QueryRow(`SELECT COUNT(1) FROM schema_migrations WHERE version=?`, version).Scan(&exists)
		if err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		body, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := db.sql.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(body)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`,
			version, time.Now().UTC().Format(time.RFC3339)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) migrateFromDisk() error {
	// Dev fallback when embed path differs.
	data, err := os.ReadFile("internal/storage/migrations/001_init.sql")
	if err != nil {
		return fmt.Errorf("no embedded migrations and cannot read internal/storage/migrations/001_init.sql: %w", err)
	}
	var exists int
	_ = db.sql.QueryRow(`SELECT COUNT(1) FROM schema_migrations WHERE version=1`).Scan(&exists)
	if exists > 0 {
		return nil
	}
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(string(data)); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES(1, ?)`,
		time.Now().UTC().Format(time.RFC3339)); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (db *DB) ensureDefaultSettings() error {
	defaults := map[string]string{
		"retention_days":             "7",
		"body_max_bytes":             "102400",
		"fetch_workers":              "3",
		"background_poll_enabled":    "true",
		"background_poll_interval_m": "10",
		"fetch_timeout_sec":          "90",
		"initial_sync_max_messages":  "100",
		"max_messages_per_fetch":     "50",
		"global_proxy_profile_id":    "0",
	}
	return db.WithWrite(func(tx *sql.Tx) error {
		for k, v := range defaults {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO settings(key, value) VALUES(?, ?)`, k, v); err != nil {
				return err
			}
		}
		return nil
	})
}

// Close closes the database.
func (db *DB) Close() error {
	if db == nil || db.sql == nil {
		return nil
	}
	_, _ = db.sql.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return db.sql.Close()
}

// WithWrite runs fn under the write mutex.
func (db *DB) WithWrite(fn func(tx *sql.Tx) error) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Ping checks connectivity.
func (db *DB) Ping(ctx context.Context) error {
	return db.sql.PingContext(ctx)
}

// Now returns UTC RFC3339 timestamp.
func Now() string { return time.Now().UTC().Format(time.RFC3339) }
