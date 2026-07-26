package storage

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"os"
	"sort"
	"strconv"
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

type migrationFile struct {
	version int
	name    string
	body    []byte
}

// migrationVersion parses the numeric filename prefix (e.g. "003_x.sql" → 3).
// Versions come from the filename, never from sort position, so adding or
// removing files can never renumber (and re-run) already-applied migrations.
func migrationVersion(name string) (int, error) {
	digits := 0
	for digits < len(name) && name[digits] >= '0' && name[digits] <= '9' {
		digits++
	}
	v, err := strconv.Atoi(name[:max(digits, 0)])
	if digits == 0 || err != nil || v <= 0 {
		return 0, fmt.Errorf("migration %s lacks a positive numeric version prefix", name)
	}
	return v, nil
}

func (db *DB) migrate() error {
	if _, err := db.sql.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return err
	}
	files, err := loadEmbeddedMigrations()
	if err != nil {
		// Fallback: load from disk relative to working dir (dev).
		files, err = loadDiskMigrations()
		if err != nil {
			return err
		}
	}
	seen := make(map[int]string, len(files))
	for _, f := range files {
		if prev, dup := seen[f.version]; dup {
			return fmt.Errorf("migrations %s and %s share version %d", prev, f.name, f.version)
		}
		seen[f.version] = f.name
	}
	sort.Slice(files, func(i, j int) bool { return files[i].version < files[j].version })
	for _, f := range files {
		if err := db.applyMigration(f); err != nil {
			return err
		}
	}
	return nil
}

func loadEmbeddedMigrations() ([]migrationFile, error) {
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	var files []migrationFile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		version, err := migrationVersion(e.Name())
		if err != nil {
			return nil, err
		}
		body, err := migrationFS.ReadFile("migrations/" + e.Name())
		if err != nil {
			return nil, err
		}
		files = append(files, migrationFile{version: version, name: e.Name(), body: body})
	}
	return files, nil
}

func loadDiskMigrations() ([]migrationFile, error) {
	const dir = "internal/storage/migrations"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("no embedded migrations and cannot read %s: %w", dir, err)
	}
	var files []migrationFile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		version, err := migrationVersion(e.Name())
		if err != nil {
			return nil, err
		}
		body, err := os.ReadFile(dir + "/" + e.Name())
		if err != nil {
			return nil, err
		}
		files = append(files, migrationFile{version: version, name: e.Name(), body: body})
	}
	return files, nil
}

func (db *DB) applyMigration(f migrationFile) error {
	var exists int
	if err := db.sql.QueryRow(`SELECT COUNT(1) FROM schema_migrations WHERE version=?`, f.version).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return nil
	}
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(string(f.body)); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("migration %s: %w", f.name, err)
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`,
		f.version, time.Now().UTC().Format(time.RFC3339)); err != nil {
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
