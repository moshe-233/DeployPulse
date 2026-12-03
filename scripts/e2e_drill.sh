#!/usr/bin/env bash
set -euo pipefail

# DeployPulse End-to-End Verification Drill (S1~S13 + Real Compose Stack)
# Exercises real Docker Engine SDK, Nginx atomic switching, Prometheus file_sd,
# Alertmanager callbacks, Grafana real data queries, real kernel OOM, circuit
# breaker, and daemon kill-9 crash recovery.

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
RUN_ID="drill-$(date -u +%Y%m%dT%H%M%SZ)-$$"
EVIDENCE_DIR="${DEPLOYPULSE_EVIDENCE_DIR:-$ROOT_DIR/.scratch/$RUN_ID}"
RUNTIME_ROOT="$EVIDENCE_DIR/runtime"
GENERATED_DIR="$RUNTIME_ROOT/generated"
DATA_DIR="$RUNTIME_ROOT/data"
SECRET_FILE="$DATA_DIR/secrets/grafana_admin_password"
CONFIG_FILE="$RUNTIME_ROOT/config.yaml"
DAEMON_LOG="$EVIDENCE_DIR/deploypulsed.log"
SERVICE="demo"
MGMT_URL="http://127.0.0.1:9080"
WEBHOOK_URL="http://172.30.0.1:9081"
TRAFFIC_URL="http://127.0.0.1:8080/api/ping"
TRAFFIC_PROBE_URL="http://127.0.0.1:8080/healthz"
PROM_URL="http://127.0.0.1:9090"
GRAFANA_URL="http://127.0.0.1:3000"
DAEMON_PID=""
COMPOSE_STARTED=0

usage() {
  cat <<'EOF'
Usage: scripts/e2e_drill.sh [--evidence-dir <dir>]
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --evidence-dir)
      EVIDENCE_DIR="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

EVIDENCE_DIR="$(python3 -c 'import os,sys; print(os.path.abspath(sys.argv[1]))' "$EVIDENCE_DIR")"
RUNTIME_ROOT="$EVIDENCE_DIR/runtime"
GENERATED_DIR="$RUNTIME_ROOT/generated"
DATA_DIR="$RUNTIME_ROOT/data"
SECRET_FILE="$DATA_DIR/secrets/grafana_admin_password"
CONFIG_FILE="$RUNTIME_ROOT/config.yaml"
DAEMON_LOG="$EVIDENCE_DIR/deploypulsed.log"

mkdir -p "$EVIDENCE_DIR" "$DATA_DIR/secrets" "$GENERATED_DIR/nginx" "$GENERATED_DIR/targets"

# Ensure local HTTP probes bypass any ambient proxy settings.
unset http_proxy HTTP_PROXY https_proxy HTTPS_PROXY all_proxy ALL_PROXY

log() {
  printf '[%s] %s\n' "$(date -u +%H:%M:%SZ)" "$*"
}

stop_daemon() {
  if [[ -n "$DAEMON_PID" ]] && kill -0 "$DAEMON_PID" 2>/dev/null; then
    kill -TERM "$DAEMON_PID" 2>/dev/null || true
    for _ in $(seq 1 30); do
      if ! kill -0 "$DAEMON_PID" 2>/dev/null; then
        break
      fi
      sleep 0.2
    done
    kill -KILL "$DAEMON_PID" 2>/dev/null || true
    wait "$DAEMON_PID" 2>/dev/null || true
  fi
  DAEMON_PID=""
}

cleanup() {
  local exit_code=$?
  log "Cleaning up drill resources (exit=$exit_code)..."
  stop_daemon
  # Remove only containers owned by this service managed by DeployPulse.
  while IFS= read -r cid; do
    [[ -n "$cid" ]] || continue
    docker kill -s TERM "$cid" >/dev/null 2>&1 || true
    docker wait "$cid" >/dev/null 2>&1 || true
    docker rm -f "$cid" >/dev/null 2>&1 || true
  done < <(docker ps -aq --filter "label=deploypulse.service=$SERVICE" 2>/dev/null || true)

  if [[ "$COMPOSE_STARTED" -eq 1 ]]; then
    DEPLOYPULSE_NGINX_RUNTIME_DIR="$GENERATED_DIR/nginx" \
    DEPLOYPULSE_TARGETS_DIR="$GENERATED_DIR/targets" \
    DEPLOYPULSE_GRAFANA_ADMIN_PASSWORD_FILE="$SECRET_FILE" \
    DEPLOYPULSE_GRAFANA_UID="$(id -u)" \
    DEPLOYPULSE_GRAFANA_GID="$(id -g)" \
      docker compose -f "$ROOT_DIR/deploy/docker-compose.yml" down >/dev/null 2>&1 || true
  fi
  log "Cleanup complete. Evidence preserved in: $EVIDENCE_DIR"
}
trap cleanup EXIT

start_daemon() {
  DEPLOYPULSE_GIT_SECRET="drill-secret-not-for-prod" \
    "$ROOT_DIR/bin/deploypulsed" --config "$CONFIG_FILE" >>"$DAEMON_LOG" 2>&1 &
  DAEMON_PID=$!
  for _ in $(seq 1 60); do
    if curl -fsS --noproxy '*' "$MGMT_URL/v1/services/$SERVICE" >/dev/null 2>&1; then
      return 0
    fi
    if ! kill -0 "$DAEMON_PID" 2>/dev/null; then
      echo "deploypulsed exited unexpectedly; see $DAEMON_LOG" >&2
      tail -n 50 "$DAEMON_LOG" >&2 || true
      return 1
    fi
    sleep 0.25
  done
  echo "Timed out waiting for deploypulsed readiness" >&2
  return 1
}

wait_deploy_terminal() {
  local deploy_id="$1"
  local timeout_s="${2:-180}"
  local deadline=$(( $(date +%s) + timeout_s ))
  while (( $(date +%s) < deadline )); do
    local state
    state="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json history "$SERVICE" --limit 20 | python3 -c "import json,sys; items=json.load(sys.stdin)['items']; print(next((i['status'] for i in items if i['id']==sys.argv[1]), ''))" "$deploy_id")"
    if [[ "$state" == "SUCCEEDED" || "$state" == "FAILED" ]]; then
      echo "$state"
      return 0
    fi
    sleep 0.5
  done
  echo "TIMEOUT"
  return 1
}

wait_service_unlocked() {
  local timeout_s="${1:-180}"
  local deadline=$(( $(date +%s) + timeout_s ))
  while (( $(date +%s) < deadline )); do
    local locked
    locked="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json status "$SERVICE" | python3 -c "import json,sys; print('1' if json.load(sys.stdin).get('lock') else '0')")"
    if [[ "$locked" == "0" ]]; then
      return 0
    fi
    sleep 0.5
  done
  return 1
}

log "=== 1. Build binaries & prepare isolated runtime ==="
make -C "$ROOT_DIR" build
printf 'drill-grafana-pass-2026\n' > "$SECRET_FILE"
chmod 0600 "$SECRET_FILE"

DEPLOYPULSE_GRAFANA_UID="$(id -u)" \
  python3 "$ROOT_DIR/deploy/nginx/prepare-runtime.py" \
    --project-root "$ROOT_DIR" \
    --generated-dir "$GENERATED_DIR" \
    --data-dir "$DATA_DIR" \
    --secret-file "$SECRET_FILE" \
    --apply

# Inequality A: 5s < 10s < 15s < 20s
# Inequality B: observe(60s) > scrape(5s) + alert_for(15s) + group_wait(5s) + safety_margin(5+5+15=25s) = 50s
cat > "$CONFIG_FILE" <<EOF
{
  "version": 1,
  "management": {
    "listen": "127.0.0.1:9080",
    "token_env": ""
  },
  "webhooks": {
    "listen": "172.30.0.1:9081",
    "allowed_cidrs": ["172.30.0.0/24"],
    "git_secret_env": "DEPLOYPULSE_GIT_SECRET",
    "dedup_window": "300s",
    "max_body_bytes": 1048576
  },
  "docker": {
    "host": "unix:///var/run/docker.sock",
    "network": "deploypulse-net"
  },
  "storage": {
    "path": "$DATA_DIR/deploypulse.sqlite",
    "busy_timeout_ms": 5000,
    "max_read_connections": 4
  },
  "nginx": {
    "container": "deploypulse-nginx",
    "host_config_dir": "$GENERATED_DIR/nginx",
    "container_config_dir": "/etc/nginx/generated",
    "traffic_url": "$TRAFFIC_PROBE_URL",
    "targets_dir": "$GENERATED_DIR/targets"
  },
  "timing": {
    "max_request_duration": "5s",
    "app_shutdown_timeout": "10s",
    "drain_timeout": "15s",
    "docker_stop_timeout": "20s",
    "observe_duration": "60s",
    "scrape_interval": "5s",
    "eval_interval": "5s",
    "alert_for": "15s",
    "group_wait": "5s",
    "delivery_margin": "15s",
    "cooldown": "30s",
    "failure_threshold": 3
  },
  "sampling": {
    "interval": "1s",
    "capacity": 60,
    "max_bytes": 2097152
  },
  "services": [
    {
      "name": "demo",
      "repository": "moshe-233/DeployPulse",
      "context_dir": "$ROOT_DIR/demo-app",
      "dockerfile": "Dockerfile",
      "branches": ["refs/heads/main"],
      "image_prefix": "deploypulse/demo",
      "memory_bytes": 33554432,
      "memory_swap_bytes": 33554432,
      "container_port": 8080,
      "fault_modes": ["none", "probe_fail", "slow", "error_5xx", "oom"],
      "probe": {
        "kind": "http",
        "path": "/healthz",
        "single_timeout": "1s",
        "interval": "1s",
        "success_threshold": 3,
        "precheck_timeout": "10s"
      }
    }
  ]
}
EOF

log "=== 2. Start Compose 4-component stack & deploypulsed ==="
DEPLOYPULSE_NGINX_RUNTIME_DIR="$GENERATED_DIR/nginx" \
DEPLOYPULSE_TARGETS_DIR="$GENERATED_DIR/targets" \
DEPLOYPULSE_GRAFANA_ADMIN_PASSWORD_FILE="$SECRET_FILE" \
DEPLOYPULSE_GRAFANA_UID="$(id -u)" \
DEPLOYPULSE_GRAFANA_GID="$(id -g)" \
  docker compose -f "$ROOT_DIR/deploy/docker-compose.yml" up -d
COMPOSE_STARTED=1

for url in "http://127.0.0.1:8080/readyz" "$PROM_URL/-/ready" "http://127.0.0.1:9093/-/ready" "$GRAFANA_URL/api/health"; do
  for _ in $(seq 1 60); do
    if curl -fsS --noproxy '*' "$url" >/dev/null 2>&1; then
      break
    fi
    sleep 0.5
  done
  curl -fsS --noproxy '*' "$url" >/dev/null
done

start_daemon

log "=== 3. S1: Baseline v1 + Zero-502 Benchmark across v1 -> v2 -> v3 ==="
D1="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json deploy "$SERVICE" --version v1 | python3 -c "import json,sys; print(json.load(sys.stdin)['deployment']['id'])")"
[[ "$(wait_deploy_terminal "$D1" 150)" == "SUCCEEDED" ]]

BENCH_START=$(( ($(date +%s) / 5) * 5 ))
python3 "$ROOT_DIR/scripts/bench_zero_502.py" \
  --url "$TRAFFIC_URL" \
  --host-header "$SERVICE" \
  --concurrency 50 \
  --duration 65 \
  --min-requests 5000 \
  --slow-ratio 0.12 \
  --slow-delay-ms 2000 \
  --slow-path /api/slow \
  --min-switches 2 \
  --expected-versions "v1,v2,v3" \
  --management-url "$MGMT_URL" \
  --service "$SERVICE" \
  --switch-versions "v2,v3" \
  --switch-interval 5 \
  --evidence-dir "$EVIDENCE_DIR/s1-bench"
BENCH_END=$(( ($(date +%s) / 5) * 5 ))

log "=== 4. Grafana Real Runtime Verification ==="
if (( BENCH_END <= BENCH_START )); then
  BENCH_END=$(( BENCH_START + 10 ))
fi
python3 "$ROOT_DIR/deploy/grafana/verify-runtime.py" \
  --grafana-url "$GRAFANA_URL" \
  --prometheus-url "$PROM_URL" \
  --password-file "$SECRET_FILE" \
  --start "$BENCH_START" \
  --end "$BENCH_END" \
  --step 5 \
  --evidence-dir "$EVIDENCE_DIR/grafana"

log "=== 5. S2: Probe Fail Interception (3 consecutive attempts, zero failures counted) ==="
for i in 1 2 3; do
  DP="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json deploy "$SERVICE" --version "v-probe-$i" --fault-mode probe_fail | python3 -c "import json,sys; print(json.load(sys.stdin)['deployment']['id'])")"
  [[ "$(wait_deploy_terminal "$DP" 60)" == "FAILED" ]]
done
"$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json status "$SERVICE" > "$EVIDENCE_DIR/s2-status.json"
python3 -c "import json,sys; d=json.load(open(sys.argv[1]))['service']; assert d['consecutive_failures']==0 and d['circuit_state']=='CLOSED', d" "$EVIDENCE_DIR/s2-status.json"

wait_deploy_state() {
  local deploy_id="$1"
  local target_state="$2"
  local timeout_s="${3:-90}"
  local deadline=$(( $(date +%s) + timeout_s ))
  while (( $(date +%s) < deadline )); do
    local state
    state="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json history "$SERVICE" --limit 20 | python3 -c "import json,sys; items=json.load(sys.stdin)['items']; print(next((i['status'] for i in items if i['id']==sys.argv[1]), ''))" "$deploy_id")"
    if [[ "$state" == "$target_state" ]]; then
      return 0
    fi
    if [[ "$state" == "SUCCEEDED" || "$state" == "FAILED" ]]; then
      echo "deployment $deploy_id reached terminal state $state while waiting for $target_state" >&2
      return 1
    fi
    sleep 0.5
  done
  echo "timeout waiting for deployment $deploy_id to reach $target_state" >&2
  return 1
}

log "=== 6. S3: P99 Slow Alert Auto-Rollback ==="
DSLOW="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json deploy "$SERVICE" --version v-slow --fault-mode slow | python3 -c "import json,sys; print(json.load(sys.stdin)['deployment']['id'])")"
wait_deploy_state "$DSLOW" "OBSERVING" 60
slow_pids=()
for _ in $(seq 1 35); do
  curl -sS --noproxy '*' -H "Host: $SERVICE" --max-time 5 "$TRAFFIC_URL" >/dev/null 2>&1 &
  slow_pids+=("$!")
  sleep 0.8
done
wait "${slow_pids[@]}" || true
[[ "$(wait_deploy_terminal "$DSLOW" 120)" == "FAILED" ]]
wait_service_unlocked 120
"$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json report "$DSLOW" > "$EVIDENCE_DIR/s3-report.json"
"$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json status "$SERVICE" > "$EVIDENCE_DIR/s3-status.json"

log "=== 7. Wait cooldown & S4: 5xx Alert Auto-Rollback ==="
sleep 32
D5XX="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json deploy "$SERVICE" --version v-5xx --fault-mode error_5xx | python3 -c "import json,sys; print(json.load(sys.stdin)['deployment']['id'])")"
wait_deploy_state "$D5XX" "OBSERVING" 60
for _ in $(seq 1 55); do
  curl -sS --noproxy '*' -H "Host: $SERVICE" --max-time 3 "$TRAFFIC_URL" >/dev/null 2>&1 || true
  sleep 0.5
done
[[ "$(wait_deploy_terminal "$D5XX" 120)" == "FAILED" ]]
wait_service_unlocked 120
"$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json report "$D5XX" > "$EVIDENCE_DIR/s4-report.json"

log "=== 8. S5a + S9b/e: Real OOM -> Circuit OPEN -> 423 Reject -> Unlock ==="
sleep 32
DOOM="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json deploy "$SERVICE" --version v-oom --fault-mode oom | python3 -c "import json,sys; print(json.load(sys.stdin)['deployment']['id'])")"
wait_deploy_state "$DOOM" "OBSERVING" 60
# Ensure a couple of sampler ticks before triggering OOM allocation.
sleep 3
curl -sS --noproxy '*' -H "Host: $SERVICE" --max-time 5 "$TRAFFIC_URL" >/dev/null 2>&1 || true
[[ "$(wait_deploy_terminal "$DOOM" 120)" == "FAILED" ]]
wait_service_unlocked 120
"$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json report "$DOOM" > "$EVIDENCE_DIR/s5a-oom-report.json"
"$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json status "$SERVICE" > "$EVIDENCE_DIR/s9b-open-status.json"
python3 -c "import json,sys; r=json.load(open(sys.argv[1])); assert r['trigger_source']=='docker_oom' and r['inspect']['value']['oom_killed'] is True and r['inspect']['value']['exit_code']==137, r" "$EVIDENCE_DIR/s5a-oom-report.json"
python3 -c "import json,sys; s=json.load(open(sys.argv[1]))['service']; assert s['circuit_state']=='OPEN' and s['consecutive_failures']>=3, s" "$EVIDENCE_DIR/s9b-open-status.json"

# Verify HTTP 423 rejection while OPEN.
OPEN_CODE="$(curl -s -o "$EVIDENCE_DIR/s9b-423.json" -w '%{http_code}' --noproxy '*' -X POST "$MGMT_URL/v1/services/$SERVICE/deployments" -H 'Content-Type: application/json' -d '{"version":"v-blocked"}')"
[[ "$OPEN_CODE" == "423" ]]

# Unlock circuit.
"$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json unlock "$SERVICE" > "$EVIDENCE_DIR/s9e-unlock.json"
python3 -c "import json,sys; s=json.load(open(sys.argv[1])); assert s['circuit_state']=='CLOSED' and s['consecutive_failures']==0, s" "$EVIDENCE_DIR/s9e-unlock.json"

log "=== 9. S9d: Manual Rollback to Previous Stable ==="
DRB="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json rollback "$SERVICE" | python3 -c "import json,sys; print(json.load(sys.stdin)['deployment']['id'])")"
[[ "$(wait_deploy_terminal "$DRB" 150)" == "SUCCEEDED" ]]

log "=== 10. S10d: Control Plane kill -9 Crash Recovery during OBSERVING ==="
DCRASH="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json deploy "$SERVICE" --version v-crash | python3 -c "import json,sys; print(json.load(sys.stdin)['deployment']['id'])")"
for _ in $(seq 1 90); do
  ST="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json history "$SERVICE" --limit 5 | python3 -c "import json,sys; items=json.load(sys.stdin)['items']; print(next((i['status'] for i in items if i['id']==sys.argv[1]), ''))" "$DCRASH")"
  if [[ "$ST" == "OBSERVING" ]]; then
    break
  fi
  sleep 0.5
done
kill -KILL "$DAEMON_PID"
wait "$DAEMON_PID" 2>/dev/null || true
DAEMON_PID=""
start_daemon
[[ "$(wait_deploy_terminal "$DCRASH" 150)" == "SUCCEEDED" ]]

log "=== 11. S11a: Concurrent 10x Admission Lock Conflict (9x 409) ==="
mkdir -p "$EVIDENCE_DIR/s11a"
conc_pids=()
for i in $(seq 1 10); do
  curl -s -o "$EVIDENCE_DIR/s11a/resp-$i.json" -w '%{http_code}\n' --noproxy '*' \
    -X POST "$MGMT_URL/v1/services/$SERVICE/deployments" \
    -H 'Content-Type: application/json' \
    -d "{\"version\":\"v-conc-$i\"}" > "$EVIDENCE_DIR/s11a/code-$i.txt" &
  conc_pids+=("$!")
done
wait "${conc_pids[@]}"
python3 -c "import glob; codes=[open(p).read().strip() for p in sorted(glob.glob('$EVIDENCE_DIR/s11a/code-*.txt'))]; assert codes.count('202')==1 and codes.count('409')==9, codes"
wait_service_unlocked 150

log "=== 12. Snapshot Control-Plane /metrics & Final Summary ==="
open_metrics_pid=""
if [[ -f "$EVIDENCE_DIR/runtime/data/deploypulse.pid" ]]; then
  open_metrics_pid="$(cat "$EVIDENCE_DIR/runtime/data/deploypulse.pid")"
fi
if [[ -n "$DAEMON_PID" ]]; then
  # Host-side probe must be rejected: /metrics enforces the configured private CIDR set.
  host_code="$(curl -s -o "$EVIDENCE_DIR/control-plane-metrics-host-denied.json" -w '%{http_code}' --noproxy '*' "$WEBHOOK_URL/metrics" || true)"
  cat > "$EVIDENCE_DIR/control-plane-metrics-source.json" <<EOF
{
  "host_origin": "127.0.0.1",
  "host_origin_http_status": $host_code,
  "expected_host_origin_status": 403,
  "proof": "GET /metrics is restricted to webhooks.allowed_cidrs; a host-origin request without that source address is rejected before any route work runs."
}
EOF
  [[ "$host_code" == "403" ]]
  # Schedule a boundary request so the in-memory rejection counter has durable evidence.
  curl -sS --noproxy '*' -o /dev/null -w '%{http_code}\n' -X POST "$MGMT_URL/v1/services/not-a-configured-service/deployments" -H 'Content-Type: application/json' -d '{"version":"v-boundary"}' > "$EVIDENCE_DIR/rejection-probe-code.txt" || true
  # Real source lives on the Compose network; fetch it from inside that network.
  docker run --rm --network deploypulse-net busybox:1.37.0 sh -c "wget -qO- --timeout=8 http://172.30.0.1:9081/metrics" > "$EVIDENCE_DIR/control-plane-metrics.prom"
else
  echo "daemon not running at snapshot time" > "$EVIDENCE_DIR/control-plane-metrics.prom"
fi
grep -q 'deploypulse_' "$EVIDENCE_DIR/control-plane-metrics.prom"
"$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json history "$SERVICE" --limit 50 > "$EVIDENCE_DIR/final-history.json" || true
cat > "$EVIDENCE_DIR/drill-summary.json" <<EOF
{
  "run_id": "$RUN_ID",
  "status": "PASS",
  "scenarios_executed": ["S1", "S2", "S3", "S4", "S5a", "S9b", "S9d", "S9e", "S10d", "S11a", "Grafana"],
  "metrics_snapshot_source": "container/deploypulse-net to 172.30.0.1:9081 (host-origin 403 CIDR denial recorded separately)"
}
EOF
log "ALL E2E DRILL SCENARIOS PASSED! Evidence: $EVIDENCE_DIR"
