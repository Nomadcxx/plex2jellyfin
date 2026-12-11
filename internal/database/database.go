package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Nomadcxx/plex2jellyfin/internal/paths"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const sqliteBusyTimeout = 30 * time.Second

// MediaDB is the main database handle for Plex2Jellyfin media tracking
type MediaDB struct {
	db   *sql.DB
	path string
	mu   sync.RWMutex
}

// Open opens or creates the database at the default location
func Open() (*MediaDB, error) {
	dbPath, err := paths.DatabasePath()
	if err != nil {
		return nil, fmt.Errorf("failed to get database path: %w", err)
	}
	return OpenPath(dbPath)
}

// OpenPath opens or creates the database at a specific path
func OpenPath(path string) (*MediaDB, error) {
	// Ensure directory exists
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("failed to create database directory: %w", err)
	}

	// Use a per-connection busy timeout so CLI and background writes can coexist.
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	if err := enableWAL(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("enable database WAL: %w", err)
	}

	mdb := &MediaDB{
		db:   db,
		path: path,
	}

	// Apply migrations
	if err := mdb.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to migrate database: %w", err)
	}
	if err := mdb.RecoverStaleMediaFileMoves(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to recover media file moves: %w", err)
	}

	// Root daemon (SUDO_USER set) creates DB/WAL as root; hand ownership back
	// so the interactive user can run `plex2jellyfin scan` without sudo.
	_ = chownDBArtifacts(path)

	return mdb, nil
}

func chownDBArtifacts(path string) error {
	return paths.ChownToActualUser(path, path+"-wal", path+"-shm", filepath.Dir(path))
}

func sqliteDSN(path string) string {
	values := url.Values{}
	values.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", sqliteBusyTimeout.Milliseconds()))
	return path + "?" + values.Encode()
}

func enableWAL(db *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), sqliteBusyTimeout)
	defer cancel()
	for {
		// WAL persists for the database. Changing the mode on first open can
		// return SQLITE_BUSY immediately if another connection is opening it.
		var mode string
		err := db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode)
		if err == nil {
			if mode != "wal" {
				return fmt.Errorf("SQLite returned journal mode %q", mode)
			}
			return nil
		}
		var sqliteErr *sqlite.Error
		if !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != sqlite3.SQLITE_BUSY {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// Close closes the database connection
func (m *MediaDB) Close() error {
	return m.db.Close()
}

// Path returns the filesystem path to the database file
func (m *MediaDB) Path() string {
	return m.path
}

// migrate applies any pending schema migrations
func (m *MediaDB) migrate() error {
	return applyMigrations(m.db)
}

// DB returns the underlying sql.DB for advanced operations
func (m *MediaDB) DB() *sql.DB {
	return m.db
}

// SQL returns the underlying *sql.DB. Preferred over DB() for new code that
// wires the raw handle into maintenance / DDL helpers.
func (m *MediaDB) SQL() *sql.DB {
	return m.db
}
