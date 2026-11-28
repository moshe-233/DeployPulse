package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/0001_initial.sql
var initialMigration string

//go:embed migrations/0002_fault_mode.sql
var faultModeMigration string

const (
	sqliteDriverName     = "sqlite"
	minimumSQLiteVersion = "3.51.3"
)

// OpenOptions controls the SQLite pools created by Open.
type OpenOptions struct {
	Path               string
	BusyTimeout        time.Duration
	MaxReadConnections int
}

// DB owns the one-connection write pool and the read pool used by the store.
// The fields are package-private so transaction implementations can choose the
// pool that matches their operation without exposing database/sql to callers.
type DB struct {
	writeDB *sql.DB
	readDB  *sql.DB

	closeOnce sync.Once
	closeErr  error
}

// Open creates the SQLite pools, applies the frozen schema when opening a new
// database, and verifies the connection-level baseline on every initial
// physical connection.
func Open(ctx context.Context, opts OpenOptions) (*DB, error) {
	if err := validateOpenOptions(ctx, opts); err != nil {
		return nil, err
	}

	dsn := sqliteDSN(opts)
	writeDB, err := sql.Open(sqliteDriverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("open SQLite write pool: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)

	readDB, err := sql.Open(sqliteDriverName, dsn)
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("open SQLite read pool: %w", err)
	}
	readDB.SetMaxOpenConns(opts.MaxReadConnections)
	readDB.SetMaxIdleConns(opts.MaxReadConnections)

	db := &DB{writeDB: writeDB, readDB: readDB}
	if err := db.start(ctx); err != nil {
		closeErr := db.Close()
		if closeErr != nil {
			return nil, fmt.Errorf("%w; closing SQLite pools: %v", err, closeErr)
		}
		return nil, err
	}
	return db, nil
}

func validateOpenOptions(ctx context.Context, opts OpenOptions) error {
	if ctx == nil {
		return fmt.Errorf("open SQLite: nil context")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("open SQLite: %w", err)
	}
	if opts.Path == "" {
		return fmt.Errorf("open SQLite: path is required")
	}
	if !filepath.IsAbs(opts.Path) {
		return fmt.Errorf("open SQLite: path must be absolute")
	}
	if opts.BusyTimeout < 5*time.Second {
		return fmt.Errorf("open SQLite: busy timeout %s is below 5s", opts.BusyTimeout)
	}
	if opts.MaxReadConnections < 1 {
		return fmt.Errorf("open SQLite: max read connections must be positive")
	}
	return nil
}

func sqliteDSN(opts OpenOptions) string {
	params := url.Values{}
	params.Set("_txlock", "immediate")
	params.Add("_pragma", "journal_mode(WAL)")
	params.Add("_pragma", "foreign_keys(ON)")
	params.Add("_pragma", "busy_timeout("+strconv.FormatInt(opts.BusyTimeout.Milliseconds(), 10)+")")
	params.Add("_pragma", "synchronous(NORMAL)")
	return (&url.URL{Scheme: "file", Path: opts.Path, RawQuery: params.Encode()}).String()
}

func (db *DB) start(ctx context.Context) error {
	if err := db.verifyPool(ctx, db.writeDB, 1); err != nil {
		return err
	}

	var version int
	if err := db.writeDB.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read SQLite schema version: %w", err)
	}
	switch version {
	case 0:
		if _, err := db.writeDB.ExecContext(ctx, initialMigration); err != nil {
			return fmt.Errorf("apply SQLite migration 0001: %w", err)
		}
		if _, err := db.writeDB.ExecContext(ctx, faultModeMigration); err != nil {
			return fmt.Errorf("apply SQLite migration 0002: %w", err)
		}
	case 1:
		if _, err := db.writeDB.ExecContext(ctx, faultModeMigration); err != nil {
			return fmt.Errorf("apply SQLite migration 0002: %w", err)
		}
	case 2:
	default:
		return fmt.Errorf("unsupported SQLite schema version %d", version)
	}

	if err := db.verifyPool(ctx, db.writeDB, 1); err != nil {
		return err
	}
	if err := db.verifyPool(ctx, db.readDB, db.readDBMaxOpenConnections()); err != nil {
		return err
	}
	return nil
}

func (db *DB) verifyPool(ctx context.Context, pool *sql.DB, connections int) error {
	acquired := make([]*sql.Conn, 0, connections)
	for i := 0; i < connections; i++ {
		conn, err := pool.Conn(ctx)
		if err != nil {
			_ = closeConnections(acquired)
			return fmt.Errorf("acquire SQLite connection %d: %w", i+1, err)
		}
		acquired = append(acquired, conn)
	}

	for i, conn := range acquired {
		if err := verifyConnection(ctx, conn); err != nil {
			_ = closeConnections(acquired)
			return fmt.Errorf("verify SQLite connection %d: %w", i+1, err)
		}
	}

	if err := closeConnections(acquired); err != nil {
		return fmt.Errorf("release SQLite connection: %w", err)
	}
	return nil
}

func closeConnections(connections []*sql.Conn) error {
	var firstErr error
	for _, conn := range connections {
		if err := conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (db *DB) readDBMaxOpenConnections() int {
	return db.readDB.Stats().MaxOpenConnections
}

func verifyConnection(ctx context.Context, conn *sql.Conn) error {
	var version string
	if err := conn.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err != nil {
		return fmt.Errorf("read SQLite runtime version: %w", err)
	}
	if compareSQLiteVersion(version, minimumSQLiteVersion) < 0 {
		return fmt.Errorf("SQLite runtime version %s is below %s", version, minimumSQLiteVersion)
	}

	journalMode, err := pragmaString(ctx, conn, "journal_mode")
	if err != nil {
		return err
	}
	foreignKeys, err := pragmaInt(ctx, conn, "foreign_keys")
	if err != nil {
		return err
	}
	busyTimeout, err := pragmaInt(ctx, conn, "busy_timeout")
	if err != nil {
		return err
	}
	synchronous, err := pragmaInt(ctx, conn, "synchronous")
	if err != nil {
		return err
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("SQLite journal_mode is %q, want wal", journalMode)
	}
	if foreignKeys != 1 {
		return fmt.Errorf("SQLite foreign_keys is %d, want 1", foreignKeys)
	}
	if busyTimeout < 5000 {
		return fmt.Errorf("SQLite busy_timeout is %d, want at least 5000", busyTimeout)
	}
	if synchronous != 1 {
		return fmt.Errorf("SQLite synchronous is %d, want 1", synchronous)
	}
	return nil
}

func pragmaString(ctx context.Context, conn *sql.Conn, name string) (string, error) {
	var value string
	if err := conn.QueryRowContext(ctx, "PRAGMA "+name).Scan(&value); err != nil {
		return "", fmt.Errorf("read SQLite %s: %w", name, err)
	}
	return value, nil
}

func pragmaInt(ctx context.Context, conn *sql.Conn, name string) (int, error) {
	var value int
	if err := conn.QueryRowContext(ctx, "PRAGMA "+name).Scan(&value); err != nil {
		return 0, fmt.Errorf("read SQLite %s: %w", name, err)
	}
	return value, nil
}

func compareSQLiteVersion(got, want string) int {
	gotParts := sqliteVersionParts(got)
	wantParts := sqliteVersionParts(want)
	for i := 0; i < 3; i++ {
		if gotParts[i] < wantParts[i] {
			return -1
		}
		if gotParts[i] > wantParts[i] {
			return 1
		}
	}
	return 0
}

func sqliteVersionParts(version string) [3]int {
	var parts [3]int
	for i, part := range strings.Split(version, ".") {
		if i == len(parts) {
			break
		}
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 {
			return [3]int{}
		}
		parts[i] = value
	}
	return parts
}

// Close closes both pools once and retains the first close error.
func (db *DB) Close() error {
	if db == nil {
		return nil
	}
	db.closeOnce.Do(func() {
		if db.writeDB != nil {
			db.closeErr = db.writeDB.Close()
		}
		if db.readDB != nil {
			err := db.readDB.Close()
			if db.closeErr == nil {
				db.closeErr = err
			}
		}
	})
	return db.closeErr
}
