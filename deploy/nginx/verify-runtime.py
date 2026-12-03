#!/usr/bin/env python3
"""Validate a generated DeployPulse Nginx config and optionally probe it."""

import argparse
import json
import re
import subprocess
import sys
import time
from dataclasses import dataclass
from pathlib import Path
from typing import Optional
from urllib.error import HTTPError, URLError
from urllib.request import ProxyHandler, Request, build_opener

_DIRECT_OPENER = build_opener(ProxyHandler({}))


REQUEST_BUDGET_SECONDS = 20
REQUIRED_PROXY_TIMEOUT_SECONDS = 60
_DIRECTIVE_RE = re.compile(
    r"(?:^|[;{}])\s*(proxy_(?:read|send)_timeout)\s+([^;]+)(?=;)"
)


class ConfigValidationError(ValueError):
    """Raised when a generated Nginx config violates the runtime contract."""


@dataclass(frozen=True)
class ConfigReport:
    proxy_read_timeout_seconds: float
    proxy_send_timeout_seconds: float


@dataclass(frozen=True)
class ProbeResult:
    status: Optional[int]
    body: str
    elapsed_seconds: float
    json_body: Optional[dict]
    error: Optional[str] = None

    @classmethod
    def from_response(
        cls, status: Optional[int], body: bytes, elapsed_seconds: float
    ) -> "ProbeResult":
        decoded = body.decode("utf-8", errors="replace")
        parsed = None
        try:
            value = json.loads(decoded)
            if isinstance(value, dict):
                parsed = value
        except (TypeError, ValueError):
            pass
        return cls(status, decoded, elapsed_seconds, parsed)


def _parse_timeout(value: str, directive: str) -> float:
    match = re.fullmatch(r"([0-9]+(?:\.[0-9]+)?)(ms|s|m|h)", value.strip())
    if not match:
        raise ConfigValidationError(f"{directive} has invalid timeout: {value}")
    amount = float(match.group(1))
    multiplier = {"ms": 0.001, "s": 1, "m": 60, "h": 3600}[match.group(2)]
    return amount * multiplier


def verify_config(text: str) -> ConfigReport:
    """Check the contract-relevant directives in a complete candidate config."""
    active_text = re.sub(r"(?m)#.*$", "", text)
    if re.search(r"\bworker_shutdown_timeout\b", active_text):
        raise ConfigValidationError("worker_shutdown_timeout is forbidden")

    values = {}
    for directive, raw_value in _DIRECTIVE_RE.findall(active_text):
        value = _parse_timeout(raw_value, directive)
        values[directive] = min(value, values.get(directive, value))
    missing = sorted({"proxy_read_timeout", "proxy_send_timeout"} - values.keys())
    if missing:
        raise ConfigValidationError(f"missing timeout directive(s): {', '.join(missing)}")
    for directive, value in values.items():
        if value < REQUIRED_PROXY_TIMEOUT_SECONDS:
            raise ConfigValidationError(
                f"{directive}={value:g}s is shorter than the "
                f"{REQUIRED_PROXY_TIMEOUT_SECONDS}s selected timeout"
            )
    return ConfigReport(values["proxy_read_timeout"], values["proxy_send_timeout"])


def parse_unconfigured_response(status: int, body: str) -> dict:
    if status != 503:
        raise ValueError(f"expected HTTP 503, got {status}")
    try:
        parsed = json.loads(body)
    except (TypeError, ValueError) as error:
        raise ValueError("unconfigured response is not valid JSON") from error
    if parsed != {"status": "unconfigured"}:
        raise ValueError("unconfigured response has unexpected JSON body")
    return parsed


def probe_http(url: str, timeout: float = 5.0) -> ProbeResult:
    started = time.monotonic()
    request = Request(url, method="GET")
    try:
        with _DIRECT_OPENER.open(request, timeout=timeout) as response:
            result = ProbeResult.from_response(
                response.status, response.read(), time.monotonic() - started
            )
    except HTTPError as error:
        try:
            body = error.read()
        finally:
            error.close()
        result = ProbeResult.from_response(error.code, body, time.monotonic() - started)
    except (OSError, URLError, ValueError) as error:
        result = ProbeResult(
            None, "", time.monotonic() - started, None, error=str(error)
        )
    return result


def run_nginx_dump(binary: str, config: Path) -> subprocess.CompletedProcess:
    return subprocess.run(
        [binary, "-T", "-c", str(config)],
        check=False,
        capture_output=True,
        text=True,
    )


def _parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", required=True, type=Path)
    parser.add_argument("--nginx-binary", default=None)
    parser.add_argument("--probe-url", default=None)
    parser.add_argument("--static-only", action="store_true")
    return parser


def main(argv=None) -> int:
    args = _parser().parse_args(argv)
    try:
        if args.nginx_binary and not args.static_only:
            result = run_nginx_dump(args.nginx_binary, args.config)
            if result.stderr:
                print(result.stderr, end="", file=sys.stderr)
            if result.returncode:
                return result.returncode
            config = result.stdout
        else:
            config = args.config.read_text(encoding="utf-8")
        report = verify_config(config)
    except (OSError, ConfigValidationError) as error:
        print(f"config verification failed: {error}", file=sys.stderr)
        return 2
    print(
        "static checks passed "
        f"(proxy_read_timeout={report.proxy_read_timeout_seconds:g}s, "
        f"proxy_send_timeout={report.proxy_send_timeout_seconds:g}s)"
    )

    if args.probe_url:
        result = probe_http(args.probe_url)
        print(
            f"probe status={result.status!r} elapsed_seconds={result.elapsed_seconds:.6f} "
            f"body={result.body!r}"
        )
        if result.error:
            print(f"probe failed: {result.error}", file=sys.stderr)
            return 3
        try:
            parse_unconfigured_response(result.status, result.body)
        except ValueError as error:
            print(f"probe verification failed: {error}", file=sys.stderr)
            return 3
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
