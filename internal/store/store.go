// Package store implements the SQLite persistence layer for swarxd using
// pure-Go modernc.org/sqlite (CGO_ENABLED=0) in WAL mode with foreign keys and
// busy timeout enforced on every connection.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Store wraps the SQLite database connection pool and enforces schema
// migrations and transactional invariants.
type Store struct {
	db   *sql.DB
	path string
}

// Open opens (or creates) a SQLite database at path, configures WAL mode,
// foreign keys, and busy_timeout, and runs all pending schema migrations.
// Pass ":memory:" for an ephemeral in-memory database.
func Open(ctx context.Context, path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "database path must not be empty")
	}

	inMemory := path == ":memory:" || strings.Contains(path, "mode=memory")
	var dsn string
	if inMemory {
		dsn = "file::memory:?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	} else {
		cleanPath := filepath.Clean(path)
		if err := os.MkdirAll(filepath.Dir(cleanPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db directory: %w", err)
		}
		u := url.URL{
			Scheme: "file",
			Path:   filepath.ToSlash(cleanPath),
		}
		q := url.Values{}
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "foreign_keys(1)")
		q.Add("_pragma", "busy_timeout(5000)")
		q.Add("_pragma", "synchronous(NORMAL)")
		u.RawQuery = q.Encode()
		dsn = u.String()
		path = cleanPath
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}

	if inMemory {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	} else {
		db.SetMaxOpenConns(16)
		db.SetMaxIdleConns(4)
	}

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite %q: %w", path, err)
	}

	// Explicitly enforce required PRAGMAs on initial connection as well.
	pragmas := []string{
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	}
	if !inMemory {
		pragmas = append([]string{"PRAGMA journal_mode=WAL;"}, pragmas...)
	}
	for _, p := range pragmas {
		if _, err := db.ExecContext(ctx, p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("apply %s: %w", p, err)
		}
	}

	s := &Store{db: db, path: path}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate sqlite %q: %w", path, err)
	}
	return s, nil
}

// Close closes the underlying SQLite connection pool.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB exposes the underlying *sql.DB for diagnostics and testing.
func (s *Store) DB() *sql.DB { return s.db }

// Path returns the configured database path.
func (s *Store) Path() string { return s.path }

func (s *Store) ModelCatalog(ctx context.Context, cwd, agent string) (protocol.ModelCatalog, bool, error) {
	var entry protocol.ModelCatalog
	var data []byte
	err := s.db.QueryRowContext(ctx, "SELECT catalog_json FROM model_catalogs WHERE cwd = ? AND agent = ?", cwd, agent).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return entry, false, nil
	}
	if err != nil {
		return entry, false, err
	}
	err = json.Unmarshal(data, &entry)
	return entry, err == nil, err
}

func (s *Store) SaveModelCatalog(ctx context.Context, cwd string, entry protocol.ModelCatalog) error {
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO model_catalogs(cwd, agent, catalog_json) VALUES (?, ?, ?) ON CONFLICT(cwd, agent) DO UPDATE SET catalog_json = excluded.catalog_json", cwd, entry.Agent, string(data))
	return err
}

type scanner interface {
	Scan(dest ...any) error
}

type rowQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func scanExisting[T any](row *sql.Row, scan func(scanner) (T, error), entity, id string) (T, error) {
	item, err := scan(row)
	return item, mapNotFound(err, entity, id)
}

func queryRows[T any](ctx context.Context, db rowQuerier, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func execExisting(ctx context.Context, conn *sql.Conn, entity, id, query string, args ...any) error {
	result, err := conn.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return protocol.Errorf(protocol.ErrNotFound, "%s %q not found", entity, id)
	}
	return nil
}

func (s *Store) execExistingWrite(ctx context.Context, entity, id, query string, args ...any) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		return execExisting(ctx, conn, entity, id, query, args...)
	})
}

func (s *Store) execWrite(ctx context.Context, query string, args ...any) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, query, args...)
		return err
	})
}

// withWriteTx executes fn inside a BEGIN IMMEDIATE transaction with brief
// bounded retry on SQLITE_BUSY / SQLITE_LOCKED so concurrent writers never
// fail spuriously under heavy contention.
func (s *Store) withWriteTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	const maxAttempts = 20
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err := s.runImmediateTx(ctx, fn)
		if err == nil {
			return nil
		}
		if !isSQLiteBusy(err) || attempt == maxAttempts-1 {
			return err
		}
		delay := time.Duration(5*(attempt+1)) * time.Millisecond
		if delay > 100*time.Millisecond {
			delay = 100 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return nil
}

func (s *Store) runImmediateTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	return withConnWriteTx(ctx, conn, fn)
}

func withConnWriteTx(ctx context.Context, conn *sql.Conn, fn func(conn *sql.Conn) error) error {
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_locked")
}

func isSQLiteConstraint(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "constraint failed") || strings.Contains(msg, "unique constraint")
}

func generateID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UTC().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Parse(time.RFC3339, raw)
	}
	return t, nil
}

func parseOptionalTime(raw string) (*time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	t, err := parseTime(raw)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func defaultEnum[T interface {
	~string
	Valid() bool
}](field *T, def T, name string) error {
	if *field == "" {
		*field = def
	}
	if !(*field).Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid %s %q", name, *field)
	}
	return nil
}

func requireNonEmpty(val, msg string) error {
	if strings.TrimSpace(val) == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, msg)
	}
	return nil
}

func mapNotFound(err error, entity, id string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.Errorf(protocol.ErrNotFound, "%s %q not found", entity, id)
	}
	return err
}

func nullIfEmpty(value string) sql.NullString {
	return sql.NullString{String: value, Valid: value != ""}
}
