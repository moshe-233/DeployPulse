#!/usr/bin/env python3
"""Compare the provisioned dashboard's business queries with Prometheus."""

import argparse
import base64
import json
import math
import sys
from pathlib import Path
from urllib.parse import urlencode
from urllib.request import ProxyHandler, Request, build_opener

_DIRECT_OPENER = build_opener(ProxyHandler({}))


DATASOURCE_UID = "deploypulse-prometheus"
DASHBOARD_UID = "deploypulse"
IDENTITY_LABELS = ("service", "deploy_id", "version", "slot")
QUERY_PANELS = {"requests": 2, "p99": 3}


def get_json(base, path, authorization=None, body=None):
    headers = {"Accept": "application/json"}
    if authorization:
        headers["Authorization"] = authorization
    data = None
    if body is not None:
        headers["Content-Type"] = "application/json"
        data = json.dumps(body).encode("utf-8")
    request = Request(base.rstrip("/") + path, headers=headers, data=data)
    with _DIRECT_OPENER.open(request, timeout=15) as response:
        return json.load(response)


def finite_sample(value):
    if value is None:
        return None
    sample = float(value)
    return sample if math.isfinite(sample) else None


def add_series(series, labels, times, values):
    label_set = tuple(sorted(labels.items()))
    if label_set in series:
        raise ValueError(f"duplicate series labels: {dict(label_set)}")
    samples = dict(zip(times, map(finite_sample, values), strict=True))
    if len(samples) != len(times):
        raise ValueError(f"duplicate sample timestamps: {dict(label_set)}")
    series[label_set] = samples


def prometheus_series(response):
    if response["status"] != "success" or response["data"]["resultType"] != "matrix":
        raise ValueError("Prometheus did not return a successful matrix query")
    series = {}
    for result in response["data"]["result"]:
        times = [round(timestamp * 1000) for timestamp, _ in result["values"]]
        values = [value for _, value in result["values"]]
        add_series(series, result["metric"], times, values)
    return series


def grafana_series(response):
    result = response["results"]["A"]
    if result.get("error") or result.get("status") != 200:
        raise ValueError(f"Grafana query failed: {result.get('error') or result.get('status')}")
    series = {}
    for frame in result["frames"]:
        values = frame["data"]["values"]
        columns = list(zip(frame["schema"]["fields"], values, strict=True))
        time_columns = [samples for field, samples in columns if field["type"] == "time"]
        if len(time_columns) != 1:
            raise ValueError("Grafana frame must contain one time column")
        for field, samples in columns:
            if field["type"] == "number":
                add_series(series, field.get("labels", {}), time_columns[0], samples)
    return series


def compare_series(direct, grafana):
    if direct.keys() != grafana.keys():
        raise ValueError("Prometheus and Grafana returned different series labels")
    for labels, direct_samples in direct.items():
        grafana_samples = grafana[labels]
        if direct_samples.keys() != grafana_samples.keys():
            raise ValueError(f"Prometheus and Grafana returned different timestamps: {dict(labels)}")
        for timestamp, expected in direct_samples.items():
            actual = grafana_samples[timestamp]
            if expected is None or actual is None:
                same = expected is actual
            else:
                same = math.isclose(expected, actual, rel_tol=1e-9, abs_tol=1e-12)
            if not same:
                raise ValueError(
                    f"different value for {dict(labels)} at {timestamp}: "
                    f"Prometheus={expected}, Grafana={actual}"
                )


def save_json(directory, name, value):
    (directory / f"{name}.json").write_text(
        json.dumps(value, indent=2, ensure_ascii=False) + "\n", encoding="utf-8"
    )


def verify(args):
    password = args.password_file.read_text(encoding="utf-8").rstrip("\n")
    if not password.strip():
        raise ValueError("Grafana password file is empty")
    token = base64.b64encode(f"{args.user}:{password}".encode("utf-8")).decode("ascii")
    authorization = f"Basic {token}"
    datasource = get_json(
        args.grafana_url, f"/api/datasources/uid/{DATASOURCE_UID}", authorization
    )
    dashboard = get_json(
        args.grafana_url, f"/api/dashboards/uid/{DASHBOARD_UID}", authorization
    )
    if (
        datasource["type"] != "prometheus"
        or datasource["url"] != "http://prometheus:9090"
        or not dashboard["meta"]["provisioned"]
    ):
        raise ValueError("Grafana datasource or dashboard provisioning did not match")
    args.evidence_dir.mkdir(parents=True, exist_ok=True)
    save_json(args.evidence_dir, "datasource", datasource)
    save_json(args.evidence_dir, "dashboard", dashboard)

    panels = {panel["id"]: panel for panel in dashboard["dashboard"]["panels"]}
    for name, panel_id in QUERY_PANELS.items():
        target, = panels[panel_id]["targets"]
        datasource_ref = target["datasource"]
        if datasource_ref["uid"] != DATASOURCE_UID:
            raise ValueError(f"{name} panel uses an unexpected datasource UID")
        expression = target["expr"]
        for label in IDENTITY_LABELS:
            expression = expression.replace("${" + label + ":regex}", ".*")
        if "${" in expression:
            raise ValueError(f"{name} panel contains an unresolved variable")
        query = {
            "from": str(args.start * 1000),
            "to": str(args.end * 1000),
            "queries": [{
                "refId": "A",
                "expr": expression,
                "datasource": datasource_ref,
                "format": "time_series",
                "instant": False,
                "range": True,
                "interval": f"{args.step}s",
                "intervalMs": args.step * 1000,
                "maxDataPoints": (args.end - args.start) // args.step + 1,
            }],
        }
        params = urlencode({
            "query": expression,
            "start": args.start,
            "end": args.end,
            "step": args.step,
        })
        save_json(args.evidence_dir, f"{name}-request", query)
        direct_response = get_json(args.prometheus_url, "/api/v1/query_range?" + params)
        save_json(args.evidence_dir, f"{name}-prometheus", direct_response)
        grafana_response = get_json(args.grafana_url, "/api/ds/query", authorization, query)
        save_json(args.evidence_dir, f"{name}-grafana", grafana_response)
        direct = prometheus_series(direct_response)
        frames = grafana_series(grafana_response)
        compare_series(direct, frames)
        for labels in direct:
            if any(not dict(labels).get(label) for label in IDENTITY_LABELS):
                raise ValueError(f"{name} series lacks a deployment identity label: {dict(labels)}")
        samples = [sample for series in direct.values() for sample in series.values()]
        if not any(sample is not None and sample > 0 for sample in samples):
            raise ValueError(f"{name} returned no positive observation in the selected range")
        print(
            f"{name}: {len(direct)} matching series, {len(samples)} matching samples, "
            f"{samples.count(None)} missing values"
        )


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--grafana-url", default="http://127.0.0.1:3000")
    parser.add_argument("--prometheus-url", default="http://127.0.0.1:9090")
    parser.add_argument("--user", default="admin")
    parser.add_argument("--password-file", type=Path, required=True)
    parser.add_argument("--start", type=int, required=True, help="Unix time in seconds")
    parser.add_argument("--end", type=int, required=True, help="Unix time in seconds")
    parser.add_argument("--step", type=int, default=5, help="Query step in seconds")
    parser.add_argument("--evidence-dir", type=Path, required=True)
    args = parser.parse_args(argv)
    if args.step < 5 or args.start >= args.end or args.start % args.step or args.end % args.step:
        parser.error("require start < end and both times aligned to a step of at least 5s")
    try:
        verify(args)
    except (OSError, KeyError, TypeError, ValueError) as error:
        print(f"Grafana runtime verification failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
