#!/usr/bin/env python3
"""Validate stage-two contract artifacts, never claim runtime acceptance."""
import copy
import ipaddress
import json
import operator
import pathlib
import re
import subprocess
import sys

import jsonschema
from openapi_spec_validator import validate

ROOT = pathlib.Path(__file__).resolve().parents[1]
MAX_DURATION = (1 << 63) - 1
DURATION_FIELDS = {
    "dedup_window",
    "max_request_duration",
    "app_shutdown_timeout",
    "drain_timeout",
    "docker_stop_timeout",
    "observe_duration",
    "scrape_interval",
    "eval_interval",
    "alert_for",
    "group_wait",
    "delivery_margin",
    "cooldown",
    "interval",
    "single_timeout",
    "precheck_timeout",
}


def read(relative):
    return json.loads((ROOT / relative).read_text())


def normalize(value, errors, prefix=""):
    if isinstance(value, dict):
        return {key: normalize(item, errors, prefix + "." + key) for key, item in value.items()}
    if isinstance(value, list):
        return [normalize(item, errors, prefix) for item in value]
    field = prefix.rsplit(".", 1)[-1]
    if field in DURATION_FIELDS and isinstance(value, str) and re.fullmatch(r"[0-9]+(?:ms|s|m|h)", value):
        match = re.fullmatch(r"([0-9]+)(ms|s|m|h)", value)
        result = int(match[1]) * {"ms": 10**6, "s": 10**9, "m": 60 * 10**9, "h": 3600 * 10**9}[match[2]]
        if result > MAX_DURATION:
            errors.append("duration_overflow" + prefix)
        if result <= 0:
            errors.append("positive_duration" + prefix)
        return result
    return value


def resolve(expr, cfg):
    if not isinstance(expr, dict):
        return expr
    if "ref" in expr:
        value = cfg
        for part in expr["ref"].split("."):
            value = value[part]
        return value
    if "sum" in expr:
        return sum(resolve(item, cfg) for item in expr["sum"])
    if "mul" in expr:
        result = 1
        for item in expr["mul"]:
            result *= resolve(item, cfg)
        return result
    raise ValueError("unknown semantic expression")


def config_errors(config):
    """Offline checks only; filesystem/secrets/SDK requirements stay explicit."""
    errors = []
    schema_errors = list(jsonschema.Draft202012Validator(read("contracts/config.schema.json")).iter_errors(config))
    if schema_errors:
        return ["schema: " + error.message for error in schema_errors]
    normalized = normalize(copy.deepcopy(config), errors)
    ops = {"lt": operator.lt, "lte": operator.le, "gt": operator.gt, "gte": operator.ge, "eq": operator.eq}
    for rule in read("contracts/config-rules.json")["rules"]:
        targets = normalized["services"] if rule["scope"] == "service" else [normalized]
        for target in targets:
            if not ops[rule["op"]](resolve(rule["left"], target), resolve(rule["right"], target)):
                errors.append(rule["id"])
    names = [service["name"] for service in config["services"]]
    repositories = [service["repository"] for service in config["services"]]
    if len(names) != len(set(names)):
        errors.append("unique_service")
    if len(repositories) != len(set(repositories)):
        errors.append("unique_repository")
    try:
        host, port = config["management"]["listen"].rsplit(":", 1)
        management = ipaddress.ip_address(host.strip("[]"))
        if not (1 <= int(port) <= 65535):
            errors.append("management_port")
        if not management.is_loopback and not config["management"]["token_env"]:
            errors.append("management_token")
        host, port = config["webhooks"]["listen"].rsplit(":", 1)
        webhook = ipaddress.ip_address(host.strip("[]"))
        if not (webhook.is_private and not webhook.is_unspecified and not webhook.is_loopback and 1 <= int(port) <= 65535):
            errors.append("private_webhook")
        for cidr in config["webhooks"]["allowed_cidrs"]:
            network = ipaddress.ip_network(cidr, strict=True)
            if not network.is_private or network.prefixlen == 0 or network.is_loopback:
                errors.append("private_webhook")
    except ValueError:
        errors.append("listener_or_cidr")
    return errors


def main():
    for path in sorted((ROOT / "contracts").glob("*.json")):
        json.loads(path.read_text())
    for path in sorted((ROOT / "contracts").glob("*.schema.json")):
        jsonschema.Draft202012Validator.check_schema(json.loads(path.read_text()))
    validate(read("contracts/openapi.json"), base_uri=(ROOT / "contracts/openapi.json").as_uri())
    errors = config_errors(read("config.example.yaml"))
    if errors:
        raise ValueError("configuration example violates " + ", ".join(errors))
    subprocess.run([sys.executable, str(ROOT / "scripts/generate_wire.py"), "--check"], check=True)
    print("OpenAPI, JSON Schemas, generated wire types and offline config rules: PASS")
    print("Filesystem/secrets, production Go drivers, SDK, HTTP and business scenarios: NOT EXECUTED")


if __name__ == "__main__":
    main()
