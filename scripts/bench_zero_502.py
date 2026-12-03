#!/usr/bin/env python3
"""Zero-502 HTTP/1.1 keep-alive load benchmark for DeployPulse blue-green switching."""

import argparse
import concurrent.futures
import http.client
import json
import math
import os
import socket
import sys
import tempfile
import threading
import time
from dataclasses import dataclass
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, Dict, List, Optional, Sequence, Tuple
from urllib.parse import urlparse


@dataclass
class BenchConfig:
    url: str
    host_header: str
    concurrency: int
    duration_seconds: float
    min_requests: int
    slow_ratio: float
    slow_delay_ms: int
    slow_path: str
    timeout_seconds: float
    min_switches: int
    expected_versions: Tuple[str, ...]
    management_url: Optional[str]
    service: str
    switch_versions: Tuple[str, ...]
    switch_interval_seconds: float
    auth_token: str
    evidence_dir: Optional[Path]


class KeepAliveWorker:
    """Maintains a persistent HTTP/1.1 keep-alive connection directly (bypassing env proxies)."""

    def __init__(self, scheme: str, host: str, port: int, timeout: float):
        self.scheme = scheme
        self.host = host
        self.port = port
        self.timeout = timeout
        self.conn: Optional[http.client.HTTPConnection] = None

    def _connect(self) -> http.client.HTTPConnection:
        if self.conn is None:
            if self.scheme == "https":
                self.conn = http.client.HTTPSConnection(self.host, self.port, timeout=self.timeout)
            else:
                self.conn = http.client.HTTPConnection(self.host, self.port, timeout=self.timeout)
        return self.conn

    def close(self) -> None:
        if self.conn is not None:
            try:
                self.conn.close()
            except OSError:
                pass
            self.conn = None

    def request_once(self, path: str, host_header: str) -> Tuple[Optional[int], Dict[str, str], bytes, Optional[str]]:
        headers = {
            "Host": host_header,
            "Connection": "keep-alive",
            "Accept": "application/json",
        }
        try:
            conn = self._connect()
            conn.request("GET", path, headers=headers)
            resp = conn.getresponse()
            body = resp.read()
            resp_headers = {k.lower(): v for k, v in resp.getheaders()}
            if resp_headers.get("connection", "").lower() == "close":
                self.close()
            return resp.status, resp_headers, body, None
        except socket.timeout as exc:
            self.close()
            return None, {}, b"", f"timeout:{exc}"
        except (http.client.HTTPException, OSError) as exc:
            self.close()
            return None, {}, b"", f"conn_error:{exc}"


def _direct_json_request(
    base_url: str,
    method: str,
    path: str,
    payload: Optional[Dict[str, Any]] = None,
    token: str = "",
    timeout: float = 15.0,
) -> Tuple[int, Dict[str, Any]]:
    parsed = urlparse(base_url)
    host = parsed.hostname or "127.0.0.1"
    port = parsed.port or (443 if parsed.scheme == "https" else 80)
    conn_cls = http.client.HTTPSConnection if parsed.scheme == "https" else http.client.HTTPConnection
    conn = conn_cls(host, port, timeout=timeout)
    headers = {"Accept": "application/json"}
    body_bytes: Optional[bytes] = None
    if token:
        headers["Authorization"] = f"Bearer {token}"
    if payload is not None:
        headers["Content-Type"] = "application/json"
        body_bytes = json.dumps(payload).encode("utf-8")
    try:
        conn.request(method, path, body=body_bytes, headers=headers)
        resp = conn.getresponse()
        raw = resp.read()
        data = json.loads(raw.decode("utf-8")) if raw else {}
        return resp.status, data
    finally:
        conn.close()


def _wait_deployment_succeeded(
    management_url: str,
    service: str,
    deploy_id: str,
    token: str,
    deadline: float,
) -> Tuple[bool, str]:
    while time.monotonic() < deadline:
        status_code, body = _direct_json_request(
            management_url, "GET", f"/v1/services/{service}/deployments?limit=10", token=token
        )
        if status_code == 200:
            for item in body.get("items", []):
                if item.get("id") == deploy_id:
                    state = item.get("status", "")
                    if state == "SUCCEEDED":
                        return True, state
                    if state == "FAILED":
                        return False, f"FAILED:{item.get('error_reason', '')}"
        time.sleep(0.5)
    return False, "timeout_waiting_for_succeeded"


def _trigger_switches(cfg: BenchConfig, stop_event: threading.Event, records: List[Dict[str, Any]]) -> None:
    if not cfg.management_url or not cfg.switch_versions:
        return
    for index, version in enumerate(cfg.switch_versions):
        wait_target = time.monotonic() + (cfg.switch_interval_seconds if index > 0 else 2.0)
        while time.monotonic() < wait_target and not stop_event.is_set():
            time.sleep(0.2)
        if stop_event.is_set():
            return
        started_at = time.time()
        code, body = _direct_json_request(
            cfg.management_url,
            "POST",
            f"/v1/services/{cfg.service}/deployments",
            payload={"version": version, "fault_mode": "none"},
            token=cfg.auth_token,
        )
        deploy_id = (body.get("deployment") or {}).get("id", "")
        entry: Dict[str, Any] = {
            "version": version,
            "started_at": started_at,
            "admit_http": code,
            "deploy_id": deploy_id,
            "succeeded": False,
            "detail": "",
        }
        if code == 202 and deploy_id:
            ok, detail = _wait_deployment_succeeded(
                cfg.management_url,
                cfg.service,
                deploy_id,
                cfg.auth_token,
                deadline=time.monotonic() + max(cfg.duration_seconds, 180.0),
            )
            entry["succeeded"] = ok
            entry["detail"] = detail
        else:
            entry["detail"] = json.dumps(body, ensure_ascii=False)
        entry["finished_at"] = time.time()
        records.append(entry)


def run_benchmark(cfg: BenchConfig) -> Dict[str, Any]:
    parsed = urlparse(cfg.url)
    if parsed.scheme not in ("http", "https") or not parsed.hostname:
        raise ValueError(f"invalid benchmark URL: {cfg.url}")
    host = parsed.hostname
    port = parsed.port or (443 if parsed.scheme == "https" else 80)
    base_path = parsed.path or "/api/ping"

    stop_event = threading.Event()
    switch_records: List[Dict[str, Any]] = []
    switch_thread: Optional[threading.Thread] = None
    if cfg.management_url and cfg.switch_versions:
        switch_thread = threading.Thread(
            target=_trigger_switches, args=(cfg, stop_event, switch_records), daemon=True
        )
        switch_thread.start()

    lock = threading.Lock()
    dispatched = 0
    stats = {
        "total_requests": 0,
        "http_200": 0,
        "http_502": 0,
        "non_200": 0,
        "conn_error": 0,
        "timeout": 0,
        "slow_requests": 0,
        "unexpected_versions": 0,
    }
    observed_sequence: List[Tuple[str, str, str]] = []
    observed_versions: Dict[str, int] = {}
    latencies_ms: List[float] = []

    log_file = None
    if cfg.evidence_dir is not None:
        cfg.evidence_dir.mkdir(parents=True, exist_ok=True)
        log_file = (cfg.evidence_dir / "requests.jsonl").open("w", encoding="utf-8")

    started = time.monotonic()
    deadline = started + cfg.duration_seconds

    def worker_loop(worker_id: int) -> None:
        nonlocal dispatched
        client = KeepAliveWorker(parsed.scheme, host, port, cfg.timeout_seconds)
        try:
            while True:
                now_mono = time.monotonic()
                with lock:
                    enough_time = now_mono >= deadline
                    enough_reqs = stats["total_requests"] >= cfg.min_requests
                    switches_done = (
                        switch_thread is None or not switch_thread.is_alive()
                    )
                    if (enough_time and enough_reqs and switches_done) or stop_event.is_set():
                        break
                    seq = dispatched
                    dispatched += 1
                is_slow = (
                    cfg.slow_ratio > 0
                    and math.floor((seq + 1) * cfg.slow_ratio) > math.floor(seq * cfg.slow_ratio)
                )
                req_path = f"{cfg.slow_path}?delay_ms={cfg.slow_delay_ms}" if is_slow else base_path
                t0 = time.monotonic()
                ts = time.time()
                status, headers, body, err = client.request_once(req_path, cfg.host_header)
                elapsed_ms = (time.monotonic() - t0) * 1000.0

                service = ""
                version = ""
                slot = ""
                deploy_id = headers.get("x-deploypulse-deploy-id", "")
                if err is None and body:
                    try:
                        decoded = json.loads(body.decode("utf-8"))
                        if isinstance(decoded, dict):
                            service = str(decoded.get("service", ""))
                            version = str(decoded.get("version", ""))
                            slot = str(decoded.get("slot", ""))
                            if not deploy_id and decoded.get("deploy_id"):
                                deploy_id = str(decoded.get("deploy_id", ""))
                    except (ValueError, UnicodeDecodeError):
                        pass

                record = {
                    "ts": round(ts, 6),
                    "worker": worker_id,
                    "slow": is_slow,
                    "status": status,
                    "latency_ms": round(elapsed_ms, 3),
                    "service": service,
                    "deploy_id": deploy_id,
                    "version": version,
                    "slot": slot,
                    "error": err,
                }

                with lock:
                    stats["total_requests"] += 1
                    if is_slow:
                        stats["slow_requests"] += 1
                    if err is not None:
                        if err.startswith("timeout:"):
                            stats["timeout"] += 1
                        else:
                            stats["conn_error"] += 1
                    elif status == 200:
                        stats["http_200"] += 1
                        latencies_ms.append(elapsed_ms)
                        if version:
                            observed_versions[version] = observed_versions.get(version, 0) + 1
                            if cfg.expected_versions and version not in cfg.expected_versions:
                                stats["unexpected_versions"] += 1
                            tuple_id = (version, slot, deploy_id)
                            if not observed_sequence or observed_sequence[-1] != tuple_id:
                                observed_sequence.append(tuple_id)
                    else:
                        stats["non_200"] += 1
                        if status == 502:
                            stats["http_502"] += 1
                    if log_file is not None:
                        log_file.write(json.dumps(record, ensure_ascii=False) + "\n")
        finally:
            client.close()

    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=cfg.concurrency) as pool:
            futures = [pool.submit(worker_loop, idx) for idx in range(cfg.concurrency)]
            for fut in concurrent.futures.as_completed(futures):
                fut.result()
    finally:
        stop_event.set()
        if switch_thread is not None:
            switch_thread.join(timeout=5.0)
        if log_file is not None:
            log_file.close()

    elapsed_seconds = time.monotonic() - started
    distinct_tuples: List[Tuple[str, str, str]] = []
    for item in observed_sequence:
        if item not in distinct_tuples:
            distinct_tuples.append(item)
    observed_switches = max(0, len(distinct_tuples) - 1)
    actual_slow_ratio = (
        stats["slow_requests"] / stats["total_requests"] if stats["total_requests"] > 0 else 0.0
    )

    latencies_ms.sort()
    p99_ms = None
    if latencies_ms:
        p99_idx = min(len(latencies_ms) - 1, int(len(latencies_ms) * 0.99))
        p99_ms = round(latencies_ms[p99_idx], 3)

    failures: List[str] = []
    if stats["http_502"] != 0:
        failures.append(f"http_502={stats['http_502']} != 0")
    if stats["non_200"] != 0:
        failures.append(f"non_200={stats['non_200']} != 0")
    if stats["conn_error"] != 0:
        failures.append(f"conn_error={stats['conn_error']} != 0")
    if stats["timeout"] != 0:
        failures.append(f"timeout={stats['timeout']} != 0")
    if stats["unexpected_versions"] != 0:
        failures.append(f"unexpected_versions={stats['unexpected_versions']} != 0")
    if stats["total_requests"] < cfg.min_requests:
        failures.append(f"total_requests={stats['total_requests']} < {cfg.min_requests}")
    if elapsed_seconds < cfg.duration_seconds * 0.99:
        failures.append(f"elapsed_seconds={elapsed_seconds:.2f} < {cfg.duration_seconds:.2f}")
    if cfg.slow_ratio > 0 and actual_slow_ratio < 0.10:
        failures.append(f"actual_slow_ratio={actual_slow_ratio:.4f} < 0.10")
    if observed_switches < cfg.min_switches:
        failures.append(f"observed_switches={observed_switches} < {cfg.min_switches}")
    for rec in switch_records:
        if not rec["succeeded"]:
            failures.append(f"switch to {rec['version']} failed: {rec['detail']}")

    summary = {
        "passed": len(failures) == 0,
        "failures": failures,
        "config": {
            "url": cfg.url,
            "host_header": cfg.host_header,
            "concurrency": cfg.concurrency,
            "duration_seconds": cfg.duration_seconds,
            "min_requests": cfg.min_requests,
            "slow_ratio": cfg.slow_ratio,
            "slow_delay_ms": cfg.slow_delay_ms,
            "slow_path": cfg.slow_path,
            "min_switches": cfg.min_switches,
            "expected_versions": list(cfg.expected_versions),
        },
        "metrics": {
            **stats,
            "elapsed_seconds": round(elapsed_seconds, 3),
            "actual_slow_ratio": round(actual_slow_ratio, 4),
            "p99_latency_ms": p99_ms,
            "observed_versions": observed_versions,
            "observed_distinct_identities": [
                {"version": v, "slot": s, "deploy_id": d} for v, s, d in distinct_tuples
            ],
            "observed_switches": observed_switches,
        },
        "switches": switch_records,
    }
    if cfg.evidence_dir is not None:
        (cfg.evidence_dir / "summary.json").write_text(
            json.dumps(summary, indent=2, ensure_ascii=False) + "\n", encoding="utf-8"
        )
    return summary


def _run_self_test() -> int:
    """Offline self-test verifying keep-alive, slow ratio, switching, and failure detection."""
    state = {"version": "v1", "slot": "blue", "deploy_id": "d_11111111111111111111111111111111", "fail": False}

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def do_GET(self):
            if state["fail"]:
                payload = b'{"error":"bad gateway"}'
                self.send_response(502)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)
                return
            if "delay_ms=" in self.path:
                delay_ms = int(self.path.split("delay_ms=")[1].split("&")[0])
                time.sleep(min(delay_ms, 50) / 1000.0)
            payload = json.dumps(
                {"service": "demo", "version": state["version"], "slot": state["slot"]}
            ).encode("utf-8")
            self.send_response(200)
            self.send_header("X-DeployPulse-Deploy-ID", state["deploy_id"])
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

        def log_message(self, *_args):
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        def flip_versions():
            time.sleep(0.15)
            state.update(version="v2", slot="green", deploy_id="d_22222222222222222222222222222222")
            time.sleep(0.15)
            state.update(version="v3", slot="blue", deploy_id="d_33333333333333333333333333333333")

        flipper = threading.Thread(target=flip_versions, daemon=True)
        flipper.start()
        with tempfile.TemporaryDirectory() as tmp:
            cfg = BenchConfig(
                url=f"http://127.0.0.1:{server.server_port}/api/ping",
                host_header="demo",
                concurrency=8,
                duration_seconds=0.5,
                min_requests=80,
                slow_ratio=0.15,
                slow_delay_ms=10,
                slow_path="/api/slow",
                timeout_seconds=3.0,
                min_switches=2,
                expected_versions=("v1", "v2", "v3"),
                management_url=None,
                service="demo",
                switch_versions=(),
                switch_interval_seconds=0.0,
                auth_token="",
                evidence_dir=Path(tmp),
            )
            summary = run_benchmark(cfg)
            flipper.join(timeout=2.0)
            assert summary["passed"], f"self-test passing case failed: {summary}"
            assert (Path(tmp) / "summary.json").is_file()
            assert (Path(tmp) / "requests.jsonl").is_file()

        state["fail"] = True
        fail_cfg = BenchConfig(
            url=f"http://127.0.0.1:{server.server_port}/api/ping",
            host_header="demo",
            concurrency=2,
            duration_seconds=0.1,
            min_requests=4,
            slow_ratio=0.0,
            slow_delay_ms=0,
            slow_path="/api/slow",
            timeout_seconds=2.0,
            min_switches=0,
            expected_versions=(),
            management_url=None,
            service="demo",
            switch_versions=(),
            switch_interval_seconds=0.0,
            auth_token="",
            evidence_dir=None,
        )
        fail_summary = run_benchmark(fail_cfg)
        assert not fail_summary["passed"] and fail_summary["metrics"]["http_502"] > 0
        print("bench_zero_502 self-test passed")
        return 0
    finally:
        server.shutdown()
        thread.join()
        server.server_close()


def _parse_args(argv: Optional[Sequence[str]] = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", default="http://127.0.0.1:8080/api/ping")
    parser.add_argument("--host-header", default="demo")
    parser.add_argument("--concurrency", type=int, default=50)
    parser.add_argument("--duration", type=float, default=65.0)
    parser.add_argument("--min-requests", type=int, default=5000)
    parser.add_argument("--slow-ratio", type=float, default=0.12)
    parser.add_argument("--slow-delay-ms", type=int, default=2000)
    parser.add_argument("--slow-path", default="/api/slow")
    parser.add_argument("--timeout", type=float, default=10.0)
    parser.add_argument("--min-switches", type=int, default=2)
    parser.add_argument("--expected-versions", default="")
    parser.add_argument("--management-url", default=None)
    parser.add_argument("--service", default="demo")
    parser.add_argument("--switch-versions", default="")
    parser.add_argument("--switch-interval", type=float, default=20.0)
    parser.add_argument("--token-env", default="")
    parser.add_argument("--evidence-dir", type=Path, default=None)
    parser.add_argument("--self-test", action="store_true")
    return parser.parse_args(argv)


def main(argv: Optional[Sequence[str]] = None) -> int:
    args = _parse_args(argv)
    if args.self_test:
        return _run_self_test()
    expected = tuple(v.strip() for v in args.expected_versions.split(",") if v.strip())
    switches = tuple(v.strip() for v in args.switch_versions.split(",") if v.strip())
    token = os.environ.get(args.token_env, "") if args.token_env else ""
    cfg = BenchConfig(
        url=args.url,
        host_header=args.host_header,
        concurrency=args.concurrency,
        duration_seconds=args.duration,
        min_requests=args.min_requests,
        slow_ratio=args.slow_ratio,
        slow_delay_ms=args.slow_delay_ms,
        slow_path=args.slow_path,
        timeout_seconds=args.timeout,
        min_switches=args.min_switches,
        expected_versions=expected,
        management_url=args.management_url,
        service=args.service,
        switch_versions=switches,
        switch_interval_seconds=args.switch_interval,
        auth_token=token,
        evidence_dir=args.evidence_dir,
    )
    summary = run_benchmark(cfg)
    print(json.dumps(summary, indent=2, ensure_ascii=False))
    return 0 if summary["passed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
