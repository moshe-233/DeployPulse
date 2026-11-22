package main

// These are isolated dependency probes, not DeployPulse implementations.
import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	"modernc.org/sqlite"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	q := url.Values{"_pragma": {"journal_mode(WAL)", "foreign_keys(ON)", "busy_timeout(5000)", "synchronous(NORMAL)"}, "_txlock": {"immediate"}}
	u := url.URL{Scheme: "file", Path: filepath.Join(t.TempDir(), "probe.sqlite"), RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}
func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func execSQL(t *testing.T, db *sql.DB, s string, args ...any) {
	t.Helper()
	_, err := db.Exec(s, args...)
	check(t, err)
}

func TestSQLitePoolAndReopenedConnections(t *testing.T) {
	db := openDB(t)
	for round := 0; round < 2; round++ {
		held := []*sql.Conn{}
		for i := 0; i < 4; i++ {
			c, err := db.Conn(context.Background())
			check(t, err)
			held = append(held, c)
			var version, journal string
			var fk, busy, syncMode int
			check(t, c.QueryRowContext(context.Background(), "SELECT sqlite_version()").Scan(&version))
			parts := strings.Split(version, ".")
			if len(parts) != 3 {
				t.Fatal(version)
			}
			v := [3]int{}
			for k, s := range parts {
				v[k], err = strconv.Atoi(s)
				check(t, err)
			}
			if v[0] < 3 || (v[0] == 3 && (v[1] < 51 || v[1] == 51 && v[2] < 3)) {
				t.Fatalf("old SQLite %s", version)
			}
			check(t, c.QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&journal))
			check(t, c.QueryRowContext(context.Background(), "PRAGMA foreign_keys").Scan(&fk))
			check(t, c.QueryRowContext(context.Background(), "PRAGMA busy_timeout").Scan(&busy))
			check(t, c.QueryRowContext(context.Background(), "PRAGMA synchronous").Scan(&syncMode))
			if journal != "wal" || fk != 1 || busy < 5000 || syncMode != 1 {
				t.Fatalf("conn %d: %s %d %d %d", i, journal, fk, busy, syncMode)
			}
			t.Logf("round=%d physical_connection=%d sqlite=%s WAL=%s FK=%d busy=%d NORMAL=%d", round, i, version, journal, fk, busy, syncMode)
		}
		// Close all physical connections; the next round verifies DSN setup on NEW ones.
		db.SetMaxIdleConns(0)
		for _, c := range held {
			check(t, c.Close())
		}
		if db.Stats().OpenConnections != 0 {
			t.Fatal("physical connections not closed")
		}
		db.SetMaxIdleConns(4)
	}
}

func candidateDB(t *testing.T) *sql.DB {
	db := openDB(t)
	ddl, err := os.ReadFile("testdata/candidate-ddl.sql")
	check(t, err)
	execSQL(t, db, string(ddl))
	var n int
	check(t, db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&n))
	if n != 4 {
		t.Fatalf("tables=%d", n)
	}
	execSQL(t, db, "INSERT INTO services(name,updated_at) VALUES('svc',0)")
	execSQL(t, db, "INSERT INTO deployments(id,service_name,trigger_type,version,target_slot,status,created_at,updated_at) VALUES('d','svc','cli','v1','blue','PENDING',0,0)")
	return db
}

func TestSQLiteCandidateDDLAndCASContention(t *testing.T) {
	db := candidateDB(t)
	const n = 12
	start := make(chan struct{})
	results := make(chan int64, n)
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r, err := db.Exec("UPDATE deployments SET status='BUILDING' WHERE id='d' AND status='PENDING'")
			if err != nil {
				errs <- err
				return
			}
			v, err := r.RowsAffected()
			if err != nil {
				errs <- err
				return
			}
			results <- v
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	close(results)
	for err := range errs {
		t.Fatal(err)
	}
	var winner, loser int
	for n := range results {
		if n == 1 {
			winner++
		} else if n == 0 {
			loser++
		} else {
			t.Fatal(n)
		}
	}
	if winner != 1 || loser != 11 {
		t.Fatalf("CAS winners=%d losers=%d", winner, loser)
	}
	t.Logf("CAS N=%d winner=%d rejected=%d unhandled_errors=0", n, winner, loser)
	if _, err := db.Exec("INSERT INTO deployments(id,service_name,trigger_type,version,target_slot,status,created_at,updated_at) VALUES('bad','missing','cli','v','blue','PENDING',0,0)"); err == nil {
		t.Fatal("FK violation accepted")
	}
	if _, err := db.Exec("UPDATE deployments SET status='SUCCEEDED' WHERE id='d'"); err == nil {
		t.Fatal("invalid transition accepted")
	}
}

func TestSQLiteServiceLockContention(t *testing.T) {
	db := candidateDB(t)
	const n = 12
	start := make(chan struct{})
	results := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			<-start
			_, err := db.Exec("INSERT INTO service_locks VALUES('svc','d',1,'probe',0,10000)")
			results <- err
		}()
	}
	close(start)
	wins, conflicts := 0, 0
	for i := 0; i < n; i++ {
		err := <-results
		if err == nil {
			wins++
			continue
		}
		var se *sqlite.Error
		if !errors.As(err, &se) || se.Code()&255 != 19 {
			t.Fatalf("unhandled contention error: %v", err)
		}
		conflicts++
	}
	if wins != 1 || conflicts != 11 {
		t.Fatalf("winners=%d conflicts=%d", wins, conflicts)
	}
	t.Logf("lock N=%d winner=%d constraint_conflicts=%d unhandled_busy=0", n, wins, conflicts)
}

func TestSQLiteAtomicRollbackHandover(t *testing.T) {
	db := candidateDB(t)
	digest := "sha256:" + strings.Repeat("a", 64)
	execSQL(t, db, "INSERT INTO deployments(id,service_name,trigger_type,version,image_tag,image_sha256,target_slot,status,created_at,updated_at,switched_at,observation_deadline,container_id) VALUES('bad','svc','cli','v2','probe',?,'green','OBSERVING',0,0,0,60000,'ctr')", digest)
	execSQL(t, db, "INSERT INTO service_locks VALUES('svc','bad',1,'probe',0,10000)")
	for _, commit := range []bool{false, true} {
		tx, err := db.Begin()
		check(t, err)
		started := time.Now()
		// Always roll back an unfinished probe transaction, including assertion failures.
		defer tx.Rollback()
		r, err := tx.Exec("UPDATE deployments SET status='FAILED',finished_at=1,error_reason='probe' WHERE id='bad' AND status='OBSERVING'")
		check(t, err)
		n, err := r.RowsAffected()
		check(t, err)
		if n != 1 {
			t.Fatal("CAS did not claim original")
		}
		_, err = tx.Exec("INSERT INTO deployments(id,service_name,trigger_type,version,target_slot,status,rollback_of,created_at,updated_at) VALUES('rb','svc','auto_rollback','v1','blue','PENDING','bad',1,1)")
		check(t, err)
		r, err = tx.Exec("UPDATE service_locks SET deploy_id='rb' WHERE service_name='svc' AND deploy_id='bad'")
		check(t, err)
		n, err = r.RowsAffected()
		check(t, err)
		if n != 1 {
			t.Fatal("lock CAS failed")
		}
		// A concurrent WAL reader must still see the old committed owner.
		var owner string
		check(t, db.QueryRow("SELECT deploy_id FROM service_locks WHERE service_name='svc'").Scan(&owner))
		if owner != "bad" {
			t.Fatal("uncommitted handover visible")
		}
		if commit {
			check(t, tx.Commit())
		} else {
			check(t, tx.Rollback())
		}
		var status string
		var rbCount int
		check(t, db.QueryRow("SELECT status FROM deployments WHERE id='bad'").Scan(&status))
		check(t, db.QueryRow("SELECT deploy_id FROM service_locks WHERE service_name='svc'").Scan(&owner))
		check(t, db.QueryRow("SELECT count(*) FROM deployments WHERE id='rb'").Scan(&rbCount))
		if commit && (status != "FAILED" || owner != "rb" || rbCount != 1) {
			t.Fatal(status, owner, rbCount)
		}
		if !commit && (status != "OBSERVING" || owner != "bad" || rbCount != 0) {
			t.Fatal(status, owner, rbCount)
		}
		t.Logf("handover committed=%v original=%s owner=%s rollback_rows=%d sample_duration=%s", commit, status, owner, rbCount, time.Since(started))
	}
	var integrity string
	check(t, db.QueryRow("PRAGMA integrity_check").Scan(&integrity))
	if integrity != "ok" {
		t.Fatal(integrity)
	}
}

type yamlShape struct {
	ServiceName string `yaml:"service_name" json:"service_name"`
	Timing      struct {
		Drain string `yaml:"drain_timeout" json:"drain_timeout"`
	} `yaml:"timing" json:"timing"`
}

func strictYAML(s string) (yamlShape, error) {
	var value yamlShape
	d := yaml.NewDecoder(strings.NewReader(s))
	d.KnownFields(true)
	if err := d.Decode(&value); err != nil {
		return value, err
	}
	var extra yaml.Node
	err := d.Decode(&extra)
	if err == nil {
		return value, fmt.Errorf("multiple YAML documents")
	}
	if !errors.Is(err, io.EOF) {
		return value, err
	}
	return value, nil
}
func TestYAMLStrictAndJSONMapping(t *testing.T) {
	for _, text := range []string{"service_name: demo\ntiming:\n  drain_timeout: 15s\n", "{\"service_name\":\"demo\",\"timing\":{\"drain_timeout\":\"15s\"}}"} {
		v, err := strictYAML(text)
		check(t, err)
		if v.ServiceName != "demo" || v.Timing.Drain != "15s" {
			t.Fatalf("mapping %+v", v)
		}
		b, err := json.Marshal(v)
		check(t, err)
		var round yamlShape
		check(t, json.Unmarshal(b, &round))
		if v != round {
			t.Fatal("JSON roundtrip differs")
		}
	}
	for name, text := range map[string]string{
		"unknown":          "service_name: demo\nextra: true\n",
		"duplicate":        "service_name: one\nservice_name: two\n",
		"nested_unknown":   "timing:\n  mystery: 1\n",
		"nested_duplicate": "timing:\n  drain_timeout: 1s\n  drain_timeout: 2s\n",
		"multiple":         "service_name: one\n---\nservice_name: two\n",
		"empty_second":     "service_name: one\n---\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := strictYAML(text); err == nil {
				t.Fatal("invalid input accepted")
			}
		})
	}
	t.Log("KnownFields, duplicate detection, explicit second-document check and underscored YAML/JSON mapping verified; production Config loader not implemented")
}
