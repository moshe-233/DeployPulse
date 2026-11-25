#!/usr/bin/env python3
"""Prepare host-owned runtime directories for DeployPulse infrastructure."""

import argparse
import json
import os
import stat
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import Callable, Optional, Sequence


class RuntimePreparationError(RuntimeError):
    """Raised when a runtime path cannot be safely prepared."""


@dataclass
class RuntimeLayout:
    project_root: Path
    generated_dir: Path
    data_dir: Path

    @property
    def nginx_runtime_dir(self) -> Path:
        return self.generated_dir / "nginx"

    @property
    def targets_dir(self) -> Path:
        return self.generated_dir / "targets"

    @property
    def bootstrap_source(self) -> Path:
        return self.project_root / "deploy" / "nginx" / "bootstrap.conf"

    @property
    def sqlite_path(self) -> Path:
        return self.data_dir / "deploypulse.sqlite"


def _mode(path: Path) -> int:
    return stat.S_IMODE(path.stat().st_mode)


def _ensure_directory(path: Path, label: str) -> None:
    if path.exists() or path.is_symlink():
        if path.is_symlink() or not path.is_dir():
            raise RuntimePreparationError(f"{label} must be a directory: {path}")
        if not os.access(path, os.R_OK | os.W_OK | os.X_OK):
            raise RuntimePreparationError(f"{label} is not readable and writable: {path}")
        if _mode(path) & 0o755 != 0o755:
            raise RuntimePreparationError(
                f"{label} must allow host writing and container traversal: {path}"
            )
        return
    try:
        path.mkdir(mode=0o755, parents=True, exist_ok=False)
    except OSError as error:
        raise RuntimePreparationError(
            f"cannot create {label} directory {path}: {error}"
        ) from error
    if _mode(path) != 0o755:
        raise RuntimePreparationError(f"{label} was created with unsafe mode: {path}")


def _ensure_readable_file(path: Path, label: str) -> None:
    if path.is_symlink() or not path.is_file():
        raise RuntimePreparationError(f"{label} must be a regular file: {path}")
    if not os.access(path, os.R_OK | os.W_OK) or _mode(path) & 0o444 != 0o444:
        raise RuntimePreparationError(
            f"{label} must be host-writable and container-readable: {path}"
        )


def validate_secret(path: Path, runtime_uid: Optional[int] = None) -> None:
    if path.is_symlink() or not path.is_file():
        raise RuntimePreparationError(
            f"Grafana admin password secret is missing or unsafe: {path}"
        )
    if _mode(path) != 0o600:
        raise RuntimePreparationError(
            f"Grafana admin password secret must have mode 0600: {path}"
        )
    if runtime_uid is not None and path.stat().st_uid != runtime_uid:
        raise RuntimePreparationError(
            f"Grafana admin password secret owner must match runtime UID {runtime_uid}: {path}"
        )
    if not os.access(path, os.R_OK):
        raise RuntimePreparationError(
            f"Grafana admin password secret is not readable by the setup user: {path}"
        )
    try:
        content = path.read_bytes()
    except OSError as error:
        raise RuntimePreparationError(
            f"cannot read Grafana admin password secret: {path}"
        ) from error
    if not content.strip():
        raise RuntimePreparationError(f"Grafana admin password secret is empty: {path}")


def prepare(layout: RuntimeLayout) -> None:
    """Create missing runtime directories and seed the live config once."""
    _ensure_directory(layout.generated_dir, "generated runtime")
    _ensure_directory(layout.data_dir, "data runtime")
    _ensure_directory(layout.nginx_runtime_dir, "nginx runtime")
    _ensure_directory(layout.targets_dir, "Prometheus targets")
    directories = (layout.data_dir, layout.nginx_runtime_dir, layout.targets_dir)
    if len({path.stat().st_dev for path in directories}) != 1:
        raise RuntimePreparationError(
            "data, nginx runtime, and Prometheus targets must share one filesystem"
        )
    if not layout.bootstrap_source.is_file() or layout.bootstrap_source.is_symlink():
        raise RuntimePreparationError(
            f"bootstrap source is missing or unsafe: {layout.bootstrap_source}"
        )

    live_config = layout.nginx_runtime_dir / "nginx.conf"
    if live_config.exists() or live_config.is_symlink():
        _ensure_readable_file(live_config, "live nginx config")
        return
    try:
        content = layout.bootstrap_source.read_bytes()
        flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL
        descriptor = os.open(str(live_config), flags, 0o644)
        with os.fdopen(descriptor, "wb") as stream:
            stream.write(content)
    except OSError as error:
        raise RuntimePreparationError(
            f"cannot initialize live nginx config {live_config}: {error}"
        ) from error
    _ensure_readable_file(live_config, "live nginx config")


def verify_network(
    network_name: str = "deploypulse-net",
    subnet: str = "172.30.0.0/24",
    gateway: str = "172.30.0.1",
    apply: bool = False,
    runner: Callable[..., subprocess.CompletedProcess] = subprocess.run,
) -> None:
    """Verify the external Compose network, creating it only with --apply."""
    inspect_command = ["docker", "network", "inspect", network_name]
    inspect = runner(
        inspect_command,
        check=False,
        capture_output=True,
        text=True,
    )
    if inspect.returncode != 0:
        missing = f"Error response from daemon: network {network_name} not found"
        if inspect.stderr.strip() != missing:
            raise RuntimePreparationError(
                f"cannot inspect network {network_name}: {inspect.stderr.strip()}"
            )
        if not apply:
            raise RuntimePreparationError(
                f"network {network_name} is missing; rerun with --apply to create it"
            )
        created = runner(
            [
                "docker",
                "network",
                "create",
                "--driver",
                "bridge",
                "--subnet",
                subnet,
                "--gateway",
                gateway,
                network_name,
            ],
            check=False,
            capture_output=True,
            text=True,
        )
        if created.returncode != 0:
            raise RuntimePreparationError(
                f"cannot create network {network_name}: {created.stderr.strip()}"
            )
        inspect = runner(inspect_command, check=False, capture_output=True, text=True)
        if inspect.returncode != 0:
            raise RuntimePreparationError(
                f"cannot inspect created network {network_name}: {inspect.stderr.strip()}"
            )
    try:
        records = json.loads(inspect.stdout)
        network = records[0]
        driver = network["Driver"]
        configured_subnet = network["IPAM"]["Config"][0]["Subnet"]
        configured_gateway = network["IPAM"]["Config"][0]["Gateway"]
    except (KeyError, IndexError, TypeError, ValueError) as error:
        raise RuntimePreparationError(
            f"cannot inspect network {network_name} IPAM configuration"
        ) from error
    if driver != "bridge" or configured_subnet != subnet or configured_gateway != gateway:
        raise RuntimePreparationError(
            f"network {network_name} mismatch: driver={driver}, subnet={configured_subnet}, "
            f"gateway={configured_gateway}, expected driver=bridge, subnet={subnet}, gateway={gateway}"
        )


def _default_layout(project_root: Path) -> RuntimeLayout:
    return RuntimeLayout(
        project_root=project_root,
        generated_dir=project_root / "deploy" / "generated",
        data_dir=project_root / "data",
    )


def _parse_args(argv: Optional[Sequence[str]]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--project-root", type=Path, default=None)
    parser.add_argument("--generated-dir", type=Path, default=None)
    parser.add_argument("--data-dir", type=Path, default=None)
    parser.add_argument("--network-name", default="deploypulse-net")
    parser.add_argument("--network-subnet", default="172.30.0.0/24")
    parser.add_argument("--network-gateway", default="172.30.0.1")
    parser.add_argument(
        "--secret-file",
        type=Path,
        default=None,
        help="Grafana admin password file, defaulting to data/secrets/grafana_admin_password",
    )
    parser.add_argument(
        "--apply",
        action="store_true",
        help="create missing directories and the missing external network",
    )
    return parser.parse_args(argv)


def main(argv: Optional[Sequence[str]] = None) -> int:
    args = _parse_args(argv)
    project_root = (args.project_root or Path(__file__).resolve().parents[2]).resolve()
    layout = _default_layout(project_root)
    if args.generated_dir is not None:
        layout.generated_dir = args.generated_dir
    if args.data_dir is not None:
        layout.data_dir = args.data_dir
    secret_file = args.secret_file or layout.data_dir / "secrets" / "grafana_admin_password"
    try:
        if not args.apply:
            verify_network(
                args.network_name,
                args.network_subnet,
                args.network_gateway,
                apply=False,
            )
            return 0
        raw_uid = os.environ.get("DEPLOYPULSE_GRAFANA_UID") or "1000"
        if not raw_uid.isascii() or not raw_uid.isdecimal() or int(raw_uid) <= 0:
            raise RuntimePreparationError("DEPLOYPULSE_GRAFANA_UID must be a non-root numeric UID")
        validate_secret(secret_file, int(raw_uid))
        prepare(layout)
        verify_network(
            args.network_name,
            args.network_subnet,
            args.network_gateway,
            apply=True,
        )
    except RuntimePreparationError as error:
        print(f"prepare-runtime: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
