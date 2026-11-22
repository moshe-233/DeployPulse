"""Execute the SQL contract on real SQLite; this is not the Go store adapter."""
import concurrent.futures
import pathlib
import sqlite3
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]
DDL = ROOT / "internal/store/migrations/0001_initial.sql"
SHA = "sha256:" + "a" * 64


def connect(path):
    db = sqlite3.connect(path, timeout=5, isolation_level=None)
    db.execute("PRAGMA journal_mode=WAL")
    db.execute("PRAGMA foreign_keys=ON")
    db.execute("PRAGMA busy_timeout=5000")
    db.execute("PRAGMA synchronous=NORMAL")
    return db


def deployment(db, ident="d1", trigger="cli", rollback_of=None):
    db.execute("""INSERT INTO deployments
        (id,service_name,trigger_type,version,target_slot,status,rollback_of,created_at,updated_at)
        VALUES (?,'demo',?,'v1','green','PENDING',?,1000,1000)""",
        (ident, trigger, rollback_of))


class StorageContract(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="deploypulse-ddl-")
        self.path = pathlib.Path(self.tmp.name) / "contract.sqlite"
        self.db = connect(self.path)
        self.db.executescript(DDL.read_text())
        self.db.execute("INSERT INTO services(name,updated_at) VALUES ('demo',1000)")

    def tearDown(self):
        self.db.close()
        self.tmp.cleanup()

    def test_exact_four_tables_and_each_connection_pragmas(self):
        self.assertGreaterEqual(sqlite3.sqlite_version_info, (3, 51, 3))
        self.assertEqual({r[0] for r in self.db.execute(
            "SELECT name FROM sqlite_master WHERE type='table'")},
            {"services", "deployments", "service_locks", "incident_reports"})
        with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
            def read(_):
                db = connect(self.path)
                try:
                    return tuple(db.execute("PRAGMA " + key).fetchone()[0]
                                 for key in ("journal_mode", "foreign_keys", "busy_timeout", "synchronous"))
                finally:
                    db.close()
            for values in pool.map(read, range(4)):
                self.assertEqual(values, ("wal", 1, 5000, 1))

    def test_49_state_pairs_and_terminal_immutability(self):
        states = ["PENDING", "BUILDING", "PRECHECKING", "SWITCHING", "OBSERVING", "SUCCEEDED", "FAILED"]
        legal = {("PENDING", "BUILDING"), ("PENDING", "FAILED"),
                 ("BUILDING", "PRECHECKING"), ("BUILDING", "FAILED"),
                 ("PRECHECKING", "SWITCHING"), ("PRECHECKING", "FAILED"),
                 ("SWITCHING", "OBSERVING"), ("SWITCHING", "FAILED"),
                 ("OBSERVING", "SUCCEEDED"), ("OBSERVING", "FAILED")}
        for source in states:
            for target in states:
                with self.subTest(source=source, target=target):
                    self.db.execute("BEGIN")
                    self.db.execute("""INSERT INTO deployments
                        (id,service_name,trigger_type,version,image_tag,image_sha256,target_slot,status,
                         container_id,switched_at,observation_deadline,finished_at,created_at,updated_at)
                        VALUES ('matrix','demo','cli','v1','demo:v1',?,'green',?,'container',2000,62000,?,1000,2000)""",
                        (SHA, source, 63000 if source in ("SUCCEEDED", "FAILED") else None))
                    sql = "UPDATE deployments SET status=?,finished_at=? WHERE id='matrix' AND status=?"
                    args = (target, 63000 if target in ("SUCCEEDED", "FAILED") else None, source)
                    if (source, target) in legal:
                        self.assertEqual(self.db.execute(sql, args).rowcount, 1)
                    else:
                        with self.assertRaises(sqlite3.IntegrityError):
                            self.db.execute(sql, args)
                    self.db.execute("ROLLBACK")

    def test_invalid_enum_digest_and_incomplete_stable_tuple_rejected(self):
        deployment(self.db)
        for sql in ["UPDATE deployments SET trigger_type='unknown' WHERE id='d1'",
                    "UPDATE deployments SET image_sha256='sha256:bad' WHERE id='d1'",
                    "UPDATE deployments SET target_slot='red' WHERE id='d1'",
                    "UPDATE deployments SET observation_deadline=999,switched_at=1000 WHERE id='d1'",
                    "UPDATE services SET stable_version='v1' WHERE name='demo'",
                    "UPDATE services SET consecutive_failures=-1 WHERE name='demo'",
                    "UPDATE services SET circuit_state='OPEN' WHERE name='demo'"]:
            with self.subTest(sql=sql), self.assertRaises(sqlite3.IntegrityError):
                self.db.execute(sql)

    def test_composite_foreign_keys_reject_cross_service_ownership(self):
        deployment(self.db)
        self.db.execute("INSERT INTO services(name,updated_at) VALUES ('other',1000)")
        with self.assertRaises(sqlite3.IntegrityError):
            self.db.execute("""INSERT INTO service_locks VALUES ('other','d1',42,'instance',1000,2000)""")

    def test_concurrent_admission_rolls_back_losing_deployment(self):
        def admit(number):
            db = connect(self.path)
            try:
                db.execute("BEGIN IMMEDIATE")
                deployment(db, "race" + str(number))
                db.execute("INSERT INTO service_locks VALUES ('demo',?,42,'instance',1000,2000)",
                           ("race" + str(number),))
                db.execute("COMMIT")
                return "admitted"
            except sqlite3.IntegrityError:
                db.execute("ROLLBACK")
                return "conflict"
            finally:
                db.close()
        with concurrent.futures.ThreadPoolExecutor(max_workers=10) as pool:
            results = list(pool.map(admit, range(10)))
        self.assertEqual(results.count("admitted"), 1)
        self.assertEqual(results.count("conflict"), 9)
        self.assertEqual(self.db.execute("SELECT count(*) FROM deployments").fetchone()[0], 1)

    def test_unique_incident_key_and_report_path(self):
        deployment(self.db)
        def incident(ident, key, source="docker_die", path="reports/r1"):
            self.db.execute("INSERT INTO incident_reports VALUES (?,'demo','d1',?,'crash',?,?,1000)",
                            (ident, source, path, key))
        incident("r1", "incident:v1:demo:d1:v1:green:observation")
        with self.assertRaises(sqlite3.IntegrityError):
            incident("r2", "incident:v1:demo:d1:v1:green:observation", "alertmanager")
        with self.assertRaises(sqlite3.IntegrityError):
            incident("r3", "other", "unknown")
        for path in ("../escape", "/etc/report", "reports/r4.json", "reports/r4.md"):
            with self.subTest(path=path), self.assertRaises(sqlite3.IntegrityError):
                incident("r4", "other", path=path)

    def test_t10_transaction_failure_preserves_old_lock_and_state(self):
        deployment(self.db)
        for state in ("BUILDING", "PRECHECKING", "SWITCHING"):
            self.db.execute("UPDATE deployments SET status=? WHERE id='d1'", (state,))
        self.db.execute("""UPDATE deployments SET status='OBSERVING',image_tag='demo:v1',image_sha256=?,
            container_id='container',switched_at=2000,observation_deadline=62000 WHERE id='d1'""", (SHA,))
        self.db.execute("INSERT INTO service_locks VALUES ('demo','d1',42,'old',1000,62000)")
        self.db.execute("BEGIN IMMEDIATE")
        self.assertEqual(self.db.execute("""UPDATE deployments SET status='FAILED',finished_at=3000
            WHERE id='d1' AND status='OBSERVING'""").rowcount, 1)
        deployment(self.db, "rollback", "auto_rollback", "d1")
        self.db.execute("UPDATE service_locks SET deploy_id='rollback' WHERE service_name='demo' AND deploy_id='d1'")
        self.db.execute("UPDATE services SET consecutive_failures=1 WHERE name='demo'")
        self.db.execute("ROLLBACK")
        self.assertEqual(self.db.execute("SELECT status FROM deployments WHERE id='d1'").fetchone()[0], "OBSERVING")
        self.assertEqual(self.db.execute("SELECT deploy_id FROM service_locks").fetchone()[0], "d1")
        self.assertEqual(self.db.execute("SELECT count(*) FROM deployments").fetchone()[0], 1)
        self.assertEqual(self.db.execute("SELECT consecutive_failures FROM services").fetchone()[0], 0)
        self.assertEqual(self.db.execute("""UPDATE deployments SET status='FAILED',finished_at=3000
            WHERE id='d1' AND status='BUILDING'""").rowcount, 0)

    def test_s6_persists_switch_anchor_without_an_observation_window(self):
        deployment(self.db)
        for state in ("BUILDING", "PRECHECKING", "SWITCHING"):
            self.db.execute("UPDATE deployments SET status=? WHERE id='d1'", (state,))
        self.db.execute("""UPDATE deployments SET status='FAILED',
            error_reason='drain_timeout_in_flight',switched_at=2000,finished_at=17000
            WHERE id='d1' AND status='SWITCHING'""")
        self.assertEqual(self.db.execute("SELECT switched_at,observation_deadline FROM deployments").fetchone(), (2000, None))
        deployment(self.db, "not-s6")
        # SQL CHECK treats NULL as accepted; the S6 exception must explicitly
        # require its reason rather than let a NULL reason bypass the guard.
        with self.assertRaises(sqlite3.IntegrityError):
            self.db.execute("""UPDATE deployments SET status='FAILED',switched_at=2000,finished_at=17000
                WHERE id='not-s6' AND status='PENDING'""")


if __name__ == "__main__":
    unittest.main()
