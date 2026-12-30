package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tokemon/tokemon/internal/catalog"
)

// OpenReadOnly opens an existing SQLite store for query-only readers. The pool
// uses mode=ro with query_only, and migration, backup, repricing and the writer
// lock are all skipped, so a reader neither changes stored events nor blocks on
// a hub that already holds the lock. Its queries only ever complete against an
// already-migrated schema; an older store fails loudly instead of being
// upgraded in place. Reading a WAL database can still create empty -wal/-shm
// sidecars, which carry no pending pages.
func OpenReadOnly(path string, modelCatalog *catalog.Catalog, location *time.Location) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("database path is required")
	}
	if location == nil {
		location = time.UTC
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return nil, fmt.Errorf("open database read-only: %w", err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("open database read-only: %s is a directory", absolute)
	}
	db, err := sql.Open("sqlite", sqliteFileDSN(absolute, true))
	if err != nil {
		return nil, fmt.Errorf("open database read-only: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	if err := db.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open database read-only: %w", err)
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Store{
		db:       db,
		readDB:   db,
		catalog:  modelCatalog,
		location: location,
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
	}, nil
}
