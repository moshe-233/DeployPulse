package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSQLiteStartupConfiguresEveryPhysicalConnection(t *testing.T) {
	const maxReadConnections = 3

	db := openTestDB(t, maxReadConnections)
	defer db.Close()

	stats := db.readDB.Stats()
	if stats.OpenConnections != maxReadConnections {
		t.Fatalf("startup verifier opened %d read connections, want %d", stats.OpenConnections, maxReadConnections)
	}

	connections := make([]*sql.Conn, 0, maxReadConnections+1)
	connections = append(connections, mustConn(t, db.writeDB))
	for i := 0; i < maxReadConnections; i++ {
		connections = append(connections, mustConn(t, db.readDB))
	}
	defer func() {
		for _, conn := range connections {
			_ = conn.Close()
		}
	}()

	for _, conn := range connections {
		assertSQLiteBaseline(t, conn)
	}
}

func TestSQLiteStartupReopenedConnectionsRetainPRAGMAs(t *testing.T) {
	db := openTestDB(t, 2)
	defer db.Close()

	conn := mustConn(t, db.readDB)
	assertSQLiteBaseline(t, conn)
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	db.readDB.SetMaxIdleConns(0)
	db.readDB.SetMaxIdleConns(2)
	db.writeDB.SetMaxIdleConns(0)
	db.writeDB.SetMaxIdleConns(1)

	conn = mustConn(t, db.readDB)
	defer conn.Close()
	assertSQLiteBaseline(t, conn)
}

func TestMigrationCreatesFrozenSchema(t *testing.T) {
	db := openTestDB(t, 1)
	defer db.Close()

	var version int
	if err := db.writeDB.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 2 {
		t.Fatalf("PRAGMA user_version = %d, want 2", version)
	}

	assertNames(t, db.writeDB, "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name", []string{
		"deployments", "incident_reports", "service_locks", "services",
	})
	assertNames(t, db.writeDB, "SELECT name FROM sqlite_master WHERE type='index' AND name NOT LIKE 'sqlite_%' ORDER BY name", []string{
		"deployments_one_auto_rollback", "deployments_service_history", "deployments_webhook_window", "incident_reports_deployment",
	})
	assertNames(t, db.writeDB, "SELECT name FROM sqlite_master WHERE type='trigger' ORDER BY name", []string{
		"deployment_terminal_immutable", "deployment_transition_guard",
	})
}

func TestOpenPreservesSymlinkParentPath(t *testing.T) {
	dir := t.TempDir()
	actual := filepath.Join(dir, "actual")
	leaf := filepath.Join(actual, "leaf")
	if err := os.MkdirAll(leaf, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(leaf, link); err != nil {
		t.Fatal(err)
	}

	db, err := Open(context.Background(), OpenOptions{
		Path:               link + "/../state.sqlite",
		BusyTimeout:        5 * time.Second,
		MaxReadConnections: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(actual, "state.sqlite")); err != nil {
		t.Errorf("stat intended database: %v", err)
	}
	cleaned := filepath.Join(dir, "state.sqlite")
	if _, err := os.Lstat(cleaned); err == nil {
		t.Errorf("database created at lexically cleaned path %q", cleaned)
	} else if !os.IsNotExist(err) {
		t.Errorf("stat lexically cleaned path: %v", err)
	}
}

func TestOpenEscapesSQLiteURIPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state #?.sqlite")
	db, err := Open(context.Background(), OpenOptions{
		Path:               path,
		BusyTimeout:        5 * time.Second,
		MaxReadConnections: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stat database with literal URI characters: %v", err)
	}
}

func TestOpenRejectsInvalidOptionsAndCanceledStartup(t *testing.T) {
	tests := []struct {
		name string
		opts OpenOptions
	}{
		{name: "empty path", opts: OpenOptions{BusyTimeout: 5 * time.Second, MaxReadConnections: 1}},
		{name: "relative path", opts: OpenOptions{Path: "deploypulse.db", BusyTimeout: 5 * time.Second, MaxReadConnections: 1}},
		{name: "busy timeout too short", opts: OpenOptions{Path: filepath.Join(t.TempDir(), "db"), BusyTimeout: 4999 * time.Millisecond, MaxReadConnections: 1}},
		{name: "no read connections", opts: OpenOptions{Path: filepath.Join(t.TempDir(), "db"), BusyTimeout: 5 * time.Second}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Open(context.Background(), tt.opts); err == nil {
				t.Fatal("Open succeeded for invalid options")
			}
		})
	}

	path := filepath.Join(t.TempDir(), "canceled.db")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Open(ctx, OpenOptions{Path: path, BusyTimeout: 5 * time.Second, MaxReadConnections: 1}); err == nil {
		t.Fatal("Open succeeded with canceled context")
	}
}

func TestOpenMigratesSchemaVersionOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacyMigration := initialMigration
	seed, err := sql.Open(sqliteDriverName, sqliteDSN(OpenOptions{
		Path: path, BusyTimeout: 5 * time.Second, MaxReadConnections: 1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(legacyMigration); err != nil {
		_ = seed.Close()
		t.Fatal(err)
	}
	if _, err := seed.Exec(`
		INSERT INTO services (name, updated_at) VALUES ('app', 1);
		INSERT INTO deployments (id, service_name, trigger_type, version, target_slot, status, created_at, updated_at)
		VALUES ('legacy', 'app', 'cli', 'v1', 'blue', 'PENDING', 1, 1)`); err != nil {
		_ = seed.Close()
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(context.Background(), OpenOptions{
		Path: path, BusyTimeout: 5 * time.Second, MaxReadConnections: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var version int
	if err := db.readDB.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 2 {
		t.Fatalf("migrated schema version = %d, want 2", version)
	}
	var sourceRepository, sourceRef, faultMode string
	if err := db.readDB.QueryRow(`
		SELECT source_repository, source_ref, fault_mode FROM deployments WHERE id = 'legacy'`,
	).Scan(&sourceRepository, &sourceRef, &faultMode); err != nil {
		t.Fatal(err)
	}
	if sourceRepository != "" || sourceRef != "" || faultMode != "none" {
		t.Fatalf("migration defaults = %q, %q, %q", sourceRepository, sourceRef, faultMode)
	}
	if _, err := db.Deployment(context.Background(), "legacy"); err != nil {
		t.Fatalf("legacy deployment was not preserved across migration: %v", err)
	}
}

func TestOpenRejectsUnsupportedSchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unsupported.db")
	seed, err := sql.Open(sqliteDriverName, sqliteDSN(OpenOptions{
		Path:               path,
		BusyTimeout:        5 * time.Second,
		MaxReadConnections: 1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec("PRAGMA user_version=3"); err != nil {
		_ = seed.Close()
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(context.Background(), OpenOptions{
		Path:               path,
		BusyTimeout:        5 * time.Second,
		MaxReadConnections: 1,
	}); err == nil || !strings.Contains(err.Error(), "unsupported SQLite schema version 3") {
		t.Fatalf("Open unsupported schema version error = %v", err)
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	db := openTestDB(t, 1)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("second Close() = %v, want nil", err)
	}
}

func openTestDB(t *testing.T, maxRead int) *DB {
	t.Helper()
	db, err := Open(context.Background(), OpenOptions{
		Path:               filepath.Join(t.TempDir(), "deploypulse.db"),
		BusyTimeout:        5 * time.Second,
		MaxReadConnections: maxRead,
	})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func mustConn(t *testing.T, pool *sql.DB) *sql.Conn {
	t.Helper()
	conn, err := pool.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func assertSQLiteBaseline(t *testing.T, conn *sql.Conn) {
	t.Helper()
	var version string
	if err := conn.QueryRowContext(context.Background(), "SELECT sqlite_version()").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if compareSQLiteVersion(version, "3.51.3") < 0 {
		t.Fatalf("sqlite_version() = %s, want at least 3.51.3", version)
	}

	journalMode := testPragmaString(t, conn, "journal_mode")
	foreignKeys := testPragmaInt(t, conn, "foreign_keys")
	busyTimeout := testPragmaInt(t, conn, "busy_timeout")
	synchronous := testPragmaInt(t, conn, "synchronous")
	if strings.ToLower(journalMode) != "wal" || foreignKeys != 1 || busyTimeout < 5000 || synchronous != 1 {
		t.Fatalf("SQLite baseline = journal_mode=%q foreign_keys=%d busy_timeout=%d synchronous=%d", journalMode, foreignKeys, busyTimeout, synchronous)
	}
}

func testPragmaString(t *testing.T, conn *sql.Conn, name string) string {
	t.Helper()
	var value string
	if err := conn.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func testPragmaInt(t *testing.T, conn *sql.Conn, name string) int {
	t.Helper()
	var value int
	if err := conn.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func assertNames(t *testing.T, db *sql.DB, query string, want []string) {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		got = append(got, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("names = %v, want %v", got, want)
	}
}
