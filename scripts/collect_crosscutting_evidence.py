#!/usr/bin/env python3
"""Collect structured cross-cutting evidence (C01-C08) from a live drill runtime."""

import argparse
import json
import sqlite3
import subprocess
import sys
from pathlib import Path


EXPECTED_TABLES = {"services", "deployments", "service_locks", "incident_reports"}
REQUIRED_METRICS = [
    "deploypulse_up",
    "deploypulse_circuit_open",
    "deploypulse_consecutive_failures",
    "deploypulse_deployments_total",
    "deploypulse_rollbacks_total",
    "deploypulse_incidents_total",
    "deploypulse_rejections_total",
    "deploypulse_host_cpu_usage_seconds_total",
    "deploypulse_host_memory_bytes",
    "deploypulse_host_swap_bytes",
    "deploypulse_host_disk_available_bytes",
    "deploypulse_host_fd_count",
    "deploypulse_container_cpu_usage_seconds_total",
    "deploypulse_container_memory_bytes",
    "deploypulse_container_tcp_established",
    "deploypulse_collection_available",
]


def inspect_sqlite(db_path: Path) -> dict:
    conn = sqlite3.connect(str(db_path))
    try:
        version = conn.execute("SELECT sqlite_version()").fetchone()[0]
        journal_mode = conn.execute("PRAGMA journal_mode").fetchone()[0]
        tables = sorted(
            row[0]
            for row in conn.execute(
                "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'"
            ).fetchall()
        )
        counts = {
            table: conn.execute(f"SELECT COUNT(*) FROM {table}").fetchone()[0]
            for table in tables
            if table in EXPECTED_TABLES
        }
        return {
            "path": str(db_path),
            "python_sqlite_version": version,
            "journal_mode": journal_mode,
            "tables": tables,
            "core_tables_exact_match": set(tables) == EXPECTED_TABLES,
            "row_counts": counts,
        }
    finally:
        conn.close()


def check_thin_client(root_dir: Path) -> dict:
    proc = subprocess.run(
        ["go", "list", "-deps", "./cmd/deploypulse"],
        cwd=str(root_dir),
        capture_output=True,
        text=True,
        check=True,
    )
    deps = [line.strip() for line in proc.stdout.splitlines() if line.strip()]
    forbidden = [
        dep
        for dep in deps
        if any(
            tok in dep
            for tok in ("moby", "sqlite", "internal/store", "internal/docker", "internal/deploy")
        )
    ]
    return {
        "total_transitive_deps": len(deps),
        "forbidden_deps": forbidden,
        "ok": len(forbidden) == 0,
    }


def check_metrics_file(metrics_path: Path) -> dict:
    text = metrics_path.read_text(encoding="utf-8") if metrics_path.exists() else ""
    present = [m for m in REQUIRED_METRICS if m in text]
    missing = [m for m in REQUIRED_METRICS if m not in text]
    return {
        "path": str(metrics_path),
        "bytes": len(text.encode("utf-8")),
        "present_count": len(present),
        "missing": missing,
        "ok": len(missing) == 0,
    }


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root-dir", type=Path, required=True)
    parser.add_argument("--sqlite-path", type=Path, required=True)
    parser.add_argument("--metrics-path", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()

    sql_info = inspect_sqlite(args.sqlite_path)
    thin_info = check_thin_client(args.root_dir)
    metrics_info = check_metrics_file(args.metrics_path)

    summary = {
        "C01_core_tables": {
            "tables": sql_info["tables"],
            "exact_4_tables": sql_info["core_tables_exact_match"],
            "row_counts": sql_info["row_counts"],
        },
        "C02_sqlite_wal": {
            "journal_mode": sql_info["journal_mode"],
            "wal_enabled": sql_info["journal_mode"].lower() == "wal",
            "python_sqlite_version": sql_info["python_sqlite_version"],
        },
        "C05_control_plane_metrics": metrics_info,
        "C07_thin_client": thin_info,
    }

    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(summary, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")

    ok = (
        sql_info["core_tables_exact_match"]
        and sql_info["journal_mode"].lower() == "wal"
        and thin_info["ok"]
        and metrics_info["ok"]
    )
    if not ok:
        print(json.dumps(summary, indent=2), file=sys.stderr)
        return 1
    print(f"crosscutting evidence OK -> {args.output}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
