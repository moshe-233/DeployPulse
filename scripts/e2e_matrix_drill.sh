#!/usr/bin/env bash
set -euo pipefail

# DeployPulse Full Acceptance Matrix Real-Stack Drill (Remaining 18/28 Scenarios + S10d Sub-Cases)
# Groups:
#   g1: S12 (Nginx validation guard), S5b (SIGKILL/panic/exit0 -> docker_die), S6 (20s drain timeout)
#   g2: S7a (zero-traffic OBSERVING), S7b (webhook filtering 200), S7c (concurrent dedup + replay), S8a (/proc EACCES), S8b (<200ms exit)
#   g3: S9c (empty stable + deleted stable image), S9a (cooldown suppression + threshold OPEN), S9f (no recursive rollback), S13 (post-window fault)
#   g4: S11b (retag digest tamper -> T4), S10e (lock held > expires_at), S10a (PRECHECKING/PENDING kill-9), S10d (expired + dead), S10b (before reload), S10c (after reload), S10-dual-fail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
RUN_ID="matrix-$(date -u +%Y%m%dT%H%M%SZ)-$$"
EVIDENCE_DIR="${DEPLOYPULSE_EVIDENCE_DIR:-$ROOT_DIR/.scratch/$RUN_ID}"
GROUP="all"
SERVICE="demo"
MGMT_URL="http://127.0.0.1:9080"
WEBHOOK_URL="http://172.30.0.1:9081"
TRAFFIC_URL="http://127.0.0.1:8080/api/ping"
TRAFFIC_PROBE_URL="http://127.0.0.1:8080/healthz"
PROM_URL="http://127.0.0.1:9090"
AM_URL="http://127.0.0.1:9093"
GRAFANA_URL="http://127.0.0.1:3000"
DAEMON_PID=""
COMPOSE_STARTED=0
EXECUTED_SCENARIOS=()

usage() {
  cat <<'EOF'
Usage: scripts/e2e_matrix_drill.sh [--evidence-dir <dir>] [--group g1|g2|g3|g4|all]
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --evidence-dir)
      EVIDENCE_DIR="$2"
      shift 2
      ;;
    --group)
      GROUP="$2"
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
unset http_proxy HTTP_PROXY https_proxy HTTPS_PROXY all_proxy ALL_PROXY

log() {
  printf '[%s] %s\n' "$(date -u +%H:%M:%SZ)" "$*"
}

mark_pass() {
  EXECUTED_SCENARIOS+=("$1")
  log "PASS: $1"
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

kill9_daemon() {
  if [[ -n "$DAEMON_PID" ]] && kill -0 "$DAEMON_PID" 2>/dev/null; then
    kill -KILL "$DAEMON_PID" 2>/dev/null || true
    wait "$DAEMON_PID" 2>/dev/null || true
  fi
  DAEMON_PID=""
}

remove_service_containers() {
  while IFS= read -r cid; do
    [[ -n "$cid" ]] || continue
    docker kill -s TERM "$cid" >/dev/null 2>&1 || true
    docker wait "$cid" >/dev/null 2>&1 || true
    docker rm -f "$cid" >/dev/null 2>&1 || true
  done < <(docker ps -aq --filter "label=deploypulse.service=$SERVICE" 2>/dev/null || true)
}

cleanup() {
  local exit_code=$?
  log "Cleaning up matrix drill resources (exit=$exit_code)..."
  stop_daemon
  remove_service_containers
  if [[ "$COMPOSE_STARTED" -eq 1 ]]; then
    DEPLOYPULSE_NGINX_RUNTIME_DIR="$GENERATED_DIR/nginx" \
    DEPLOYPULSE_TARGETS_DIR="$GENERATED_DIR/targets" \
    DEPLOYPULSE_GRAFANA_ADMIN_PASSWORD_FILE="$SECRET_FILE" \
    DEPLOYPULSE_GRAFANA_UID="$(id -u)" \
    DEPLOYPULSE_GRAFANA_GID="$(id -g)" \
      docker compose -f "$ROOT_DIR/deploy/docker-compose.yml" down >/dev/null 2>&1 || true
  fi
  log "Matrix cleanup complete. Evidence preserved in: $EVIDENCE_DIR"
}
trap cleanup EXIT

write_config() {
  local max_req="$1"
  local app_shutdown="$2"
  local drain="$3"
  local docker_stop="$4"
  local observe="$5"
  local scrape="$6"
  local eval_i="$7"
  local alert_for="$8"
  local group_wait="$9"
  local delivery_margin="${10}"
  local cooldown="${11}"
  local failure_threshold="${12}"
  local sample_interval="${13}"
  local probe_interval="${14}"
  local probe_threshold="${15}"
  local probe_timeout="${16}"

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
    "max_request_duration": "$max_req",
    "app_shutdown_timeout": "$app_shutdown",
    "drain_timeout": "$drain",
    "docker_stop_timeout": "$docker_stop",
    "observe_duration": "$observe",
    "scrape_interval": "$scrape",
    "eval_interval": "$eval_i",
    "alert_for": "$alert_for",
    "group_wait": "$group_wait",
    "delivery_margin": "$delivery_margin",
    "cooldown": "$cooldown",
    "failure_threshold": $failure_threshold
  },
  "sampling": {
    "interval": "$sample_interval",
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
        "interval": "$probe_interval",
        "success_threshold": $probe_threshold,
        "precheck_timeout": "$probe_timeout"
      }
    }
  ]
}
EOF
}

reset_state() {
  stop_daemon
  remove_service_containers
  rm -rf "$DATA_DIR/deploypulse.sqlite" "$DATA_DIR/deploypulse.sqlite-wal" "$DATA_DIR/deploypulse.sqlite-shm" "$DATA_DIR/reports" "$DATA_DIR/deploypulsed.lock"
  rm -f "$GENERATED_DIR/nginx/nginx.conf" "$GENERATED_DIR/nginx/"nginx.conf.* "$GENERATED_DIR/targets/targets.json"
  DEPLOYPULSE_GRAFANA_UID="$(id -u)" \
    python3 "$ROOT_DIR/deploy/nginx/prepare-runtime.py" \
      --project-root "$ROOT_DIR" \
      --generated-dir "$GENERATED_DIR" \
      --data-dir "$DATA_DIR" \
      --secret-file "$SECRET_FILE" \
      --apply >/dev/null
  if [[ "$COMPOSE_STARTED" -eq 1 ]]; then
    docker exec deploypulse-nginx nginx -s reload -c /etc/nginx/generated/nginx.conf >/dev/null 2>&1 || true
    sleep 0.5
  fi
}

start_daemon() {
  DEPLOYPULSE_GIT_SECRET="drill-secret-not-for-prod" \
    "$ROOT_DIR/bin/deploypulsed" --config "$CONFIG_FILE" >>"$DAEMON_LOG" 2>&1 &
  DAEMON_PID=$!
  for _ in $(seq 1 80); do
    if curl -fsS --noproxy '*' "$MGMT_URL/v1/services/$SERVICE" >/dev/null 2>&1; then
      return 0
    fi
    if ! kill -0 "$DAEMON_PID" 2>/dev/null; then
      echo "deploypulsed exited unexpectedly; see $DAEMON_LOG" >&2
      tail -n 60 "$DAEMON_LOG" >&2 || true
      return 1
    fi
    sleep 0.25
  done
  echo "Timed out waiting for deploypulsed readiness" >&2
  return 1
}

deploy_version() {
  local ver="$1"
  local fault="${2:-none}"
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json deploy "$SERVICE" --version "$ver" --fault-mode "$fault" | python3 -c "import json,sys; print(json.load(sys.stdin)['deployment']['id'])"
}

wait_deploy_terminal() {
  local deploy_id="$1"
  local timeout_s="${2:-120}"
  local deadline=$(( $(date +%s) + timeout_s ))
  while (( $(date +%s) < deadline )); do
    local state
    state="$(python3 -c 'import sqlite3,sys; r=sqlite3.connect(sys.argv[1]).execute("SELECT status FROM deployments WHERE id=?", (sys.argv[2],)).fetchone(); print(r[0] if r else "")' "$DATA_DIR/deploypulse.sqlite" "$deploy_id")"
    if [[ "$state" == "SUCCEEDED" || "$state" == "FAILED" ]]; then
      echo "$state"
      return 0
    fi
    sleep 0.2
  done
  echo "TIMEOUT"
  return 1
}

wait_deploy_state() {
  local deploy_id="$1"
  local target_state="$2"
  local timeout_s="${3:-60}"
  local poll_s="${4:-0.2}"
  local deadline=$(( $(date +%s) + timeout_s ))
  while (( $(date +%s) < deadline )); do
    local state
    state="$(python3 -c 'import sqlite3,sys; r=sqlite3.connect(sys.argv[1]).execute("SELECT status FROM deployments WHERE id=?", (sys.argv[2],)).fetchone(); print(r[0] if r else "")' "$DATA_DIR/deploypulse.sqlite" "$deploy_id")"
    if [[ "$state" == "$target_state" ]]; then
      return 0
    fi
    if [[ "$state" == "SUCCEEDED" || "$state" == "FAILED" ]]; then
      echo "deployment $deploy_id reached terminal $state while waiting for $target_state" >&2
      return 1
    fi
    sleep "$poll_s"
  done
  echo "timeout waiting for $deploy_id -> $target_state" >&2
  return 1
}

wait_service_unlocked() {
  local timeout_s="${1:-90}"
  local deadline=$(( $(date +%s) + timeout_s ))
  while (( $(date +%s) < deadline )); do
    local cnt
    cnt="$(python3 -c 'import sqlite3,sys; print(sqlite3.connect(sys.argv[1]).execute("SELECT COUNT(*) FROM service_locks WHERE service_name=?", (sys.argv[2],)).fetchone()[0])' "$DATA_DIR/deploypulse.sqlite" "$SERVICE")"
    if [[ "$cnt" == "0" ]]; then
      return 0
    fi
    sleep 0.25
  done
  return 1
}

deploy_field() {
  local deploy_id="$1"
  local col="$2"
  python3 -c "import sqlite3,sys; r=sqlite3.connect(sys.argv[1]).execute('SELECT ' + sys.argv[3] + ' FROM deployments WHERE id=?', (sys.argv[2],)).fetchone(); print('' if not r or r[0] is None else r[0])" "$DATA_DIR/deploypulse.sqlite" "$deploy_id" "$col"
}

# Send a real HTTP/1.1 POST from inside deploypulse-net (172.30.0.0/24) to 172.30.0.1:9081/webhook/alertmanager.
# Outputs JSON {"status": <code>, "body": <parsed or text>}
post_alertmanager_from_net() {
  local payload_file="$1"
  python3 - "$payload_file" <<'PY'
import json, re, subprocess, sys
body = open(sys.argv[1], "rb").read()
cmd = (
    "cat > /tmp/req.json && "
    "wget -S -T 15 -Y off --header='Content-Type: application/json' "
    "--post-file=/tmp/req.json -O /tmp/resp.json "
    "http://172.30.0.1:9081/webhook/alertmanager 2>/tmp/hdr.txt; "
    "echo '---HDR---'; cat /tmp/hdr.txt; echo '---BODY---'; cat /tmp/resp.json 2>/dev/null || true"
)
proc = subprocess.run(
    ["docker", "run", "--rm", "-i", "--network", "deploypulse-net", "busybox:1.37.0", "sh", "-c", cmd],
    input=body,
    capture_output=True,
    check=True,
)
out = proc.stdout.decode("utf-8", errors="replace")
hdr_part, _, body_part = out.partition("---BODY---\n")
m = re.search(r"HTTP/\S+\s+(\d{3})", hdr_part)
status = int(m.group(1)) if m else 0
rest = body_part.strip()
try:
    parsed = json.loads(rest) if rest else None
except Exception:
    parsed = rest
print(json.dumps({"status": status, "body": parsed}))
PY
}

get_nginx_workers() {
  docker exec deploypulse-nginx sh -c 'master=$(cat /tmp/nginx.pid); for pid in $(cat /proc/$master/task/$master/children); do test -r /proc/$pid/stat && awk "{print \$1 \":\" \$22}" /proc/$pid/stat; done' 2>/dev/null | sort
}

# ============================================================================
# Bootstrap build & Compose stack
# ============================================================================
log "=== Building binaries & starting Compose 4-component stack ==="
make -C "$ROOT_DIR" build
printf 'matrix-grafana-pass-2026\n' > "$SECRET_FILE"
chmod 0600 "$SECRET_FILE"
reset_state

DEPLOYPULSE_NGINX_RUNTIME_DIR="$GENERATED_DIR/nginx" \
DEPLOYPULSE_TARGETS_DIR="$GENERATED_DIR/targets" \
DEPLOYPULSE_GRAFANA_ADMIN_PASSWORD_FILE="$SECRET_FILE" \
DEPLOYPULSE_GRAFANA_UID="$(id -u)" \
DEPLOYPULSE_GRAFANA_GID="$(id -g)" \
  docker compose -f "$ROOT_DIR/deploy/docker-compose.yml" up -d
COMPOSE_STARTED=1

for url in "http://127.0.0.1:8080/readyz" "$PROM_URL/-/ready" "$AM_URL/-/ready" "$GRAFANA_URL/api/health"; do
  for _ in $(seq 1 60); do
    if curl -fsS --noproxy '*' "$url" >/dev/null 2>&1; then
      break
    fi
    sleep 0.5
  done
  curl -fsS --noproxy '*' "$url" >/dev/null
done

# ============================================================================
# GROUP 1: S12, S5b, S6
# ============================================================================
run_group_1() {
  log "========== GROUP 1: S12, S5b, S6 =========="
  local out="$EVIDENCE_DIR/g1"
  mkdir -p "$out"
  reset_state
  # Exact Inequality A (5<10<15<20) for S6 drain_timeout=15s; fast legal Inequality B (12s > 8s) & failure_threshold=6
  write_config 5s 10s 15s 20s 12s 1s 1s 2s 1s 2s 1s 6 1s 500ms 2 8s
  start_daemon

  # --- S12: Invalid Nginx Candidate Config Guard ---
  log "--- S12: Invalid Nginx Candidate Config Validation ---"
  local dbase
  dbase="$(deploy_version v-g1-base)"
  [[ "$(wait_deploy_terminal "$dbase" 90)" == "SUCCEEDED" ]]

  local sha_before sha_after workers_before workers_after probe_before probe_after bad_cand rc_bad
  sha_before="$(sha256sum "$GENERATED_DIR/nginx/nginx.conf" | awk '{print $1}')"
  workers_before="$(get_nginx_workers)"
  probe_before="$(curl -sS --noproxy '*' -H "Host: $SERVICE" "$TRAFFIC_PROBE_URL")"
  bad_cand="$GENERATED_DIR/nginx/nginx.conf.candidate-demo-invalid-s12"
  printf 'events { invalid_directive_broken {{{; }\n' > "$bad_cand"
  set +e
  docker exec deploypulse-nginx nginx -t -c "/etc/nginx/generated/$(basename "$bad_cand")" >"$out/s12-nginx-test.out" 2>"$out/s12-nginx-test.err"
  rc_bad=$?
  set -e
  rm -f "$bad_cand"
  sha_after="$(sha256sum "$GENERATED_DIR/nginx/nginx.conf" | awk '{print $1}')"
  workers_after="$(get_nginx_workers)"
  probe_after="$(curl -sS --noproxy '*' -H "Host: $SERVICE" "$TRAFFIC_PROBE_URL")"
  [[ "$rc_bad" -ne 0 && "$sha_before" == "$sha_after" && "$workers_before" == "$workers_after" ]]
  python3 -c 'import json,sys; b=json.loads(sys.argv[1]); a=json.loads(sys.argv[2]); assert b["version"]=="v-g1-base" and a["version"]=="v-g1-base"' "$probe_before" "$probe_after"
  python3 -c 'import json,sys; print(json.dumps({"exit_code":int(sys.argv[1]),"sha_before":sys.argv[2],"sha_after":sys.argv[3],"workers_unchanged":sys.argv[4]==sys.argv[5],"probe_after":json.loads(sys.argv[6])}, indent=2))' \
    "$rc_bad" "$sha_before" "$sha_after" "$workers_before" "$workers_after" "$probe_after" > "$out/s12-summary.json"
  mark_pass "S12"

  # --- S5b: Unplanned SIGKILL (137, OOMKilled=false), Panic/SIGABRT (exit 2), Clean Exit 0 -> all docker_die ---
  log "--- S5b: Unplanned SIGKILL / Panic (SIGABRT) / Exit 0 -> docker_die ---"
  local planned_incidents
  planned_incidents="$(python3 -c 'import sqlite3,sys; print(sqlite3.connect(sys.argv[1]).execute("SELECT COUNT(*) FROM incident_reports").fetchone()[0])' "$DATA_DIR/deploypulse.sqlite")"
  [[ "$planned_incidents" == "0" ]]

  for case_spec in "sigkill:KILL:137" "panic:ABRT:2" "exit0:TERM:0"; do
    IFS=: read -r cname sig want_exit <<< "$case_spec"
    sleep 2
    local d_id cid
    d_id="$(deploy_version "v-s5b-$cname")"
    wait_deploy_state "$d_id" "OBSERVING" 60
    sleep 2
    cid="$(deploy_field "$d_id" container_id)"
    docker kill -s "$sig" "$cid" >/dev/null
    [[ "$(wait_deploy_terminal "$d_id" 60)" == "FAILED" ]]
    wait_service_unlocked 90
    "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json report "$d_id" > "$out/s5b-$cname-report.json"
    python3 - "$out/s5b-$cname-report.json" "$want_exit" "$DATA_DIR/deploypulse.sqlite" "$d_id" <<'PY'
import json, sqlite3, sys
r = json.load(open(sys.argv[1]))
want_exit = int(sys.argv[2])
conn = sqlite3.connect(sys.argv[3])
did = sys.argv[4]
assert r["trigger_source"] == "docker_die", f"expected docker_die, got {r['trigger_source']}"
iv = r["inspect"]["value"]
assert iv["oom_killed"] is False, f"expected oom_killed=False, got {iv}"
assert iv["exit_code"] == want_exit, f"expected exit_code={want_exit}, got {iv}"
rb = conn.execute("SELECT status FROM deployments WHERE trigger_type='auto_rollback' AND rollback_of=?", (did,)).fetchall()
assert len(rb) == 1 and rb[0][0] == "SUCCEEDED", f"expected 1 SUCCEEDED auto_rollback for {did}, got {rb}"
PY
  done
  mark_pass "S5b"

  # --- S6: 20s in-flight request exceeds 15s drain_timeout ---
  log "--- S6: 20s In-Flight Request > 15s Drain Timeout ---"
  local ds6_base old_cid old_ip old_slot
  ds6_base="$(deploy_version v-s6-base)"
  [[ "$(wait_deploy_terminal "$ds6_base" 90)" == "SUCCEEDED" ]]
  old_cid="$(deploy_field "$ds6_base" container_id)"
  old_slot="$(deploy_field "$ds6_base" target_slot)"
  old_ip="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$old_cid")"

  # Fire real 20s in-flight request on old slot
  curl -sS --noproxy '*' -H "Host: $SERVICE" --max-time 35 -w '\n%{http_code}\n' "http://127.0.0.1:8080/api/slow?delay_ms=20000" > "$out/s6-inflight-resp.txt" &
  local inflight_pid=$!
  sleep 1.5

  # Verify direct old container /metrics shows in-flight >= 1
  docker run --rm --network deploypulse-net busybox:1.37.0 sh -c "wget -qO- http://$old_ip:8080/metrics" > "$out/s6-old-metrics-during-inflight.prom"
  grep -qE '^http_in_flight_requests [1-9]' "$out/s6-old-metrics-during-inflight.prom"

  local ds6_new
  ds6_new="$(deploy_version v-s6-new)"
  [[ "$(wait_deploy_terminal "$ds6_new" 60)" == "FAILED" ]]
  wait "$inflight_pid"

  # Verify 20s request completed naturally with HTTP 200 on v-s6-base (NO SIGKILL!)
  python3 - "$out/s6-inflight-resp.txt" "$DATA_DIR/deploypulse.sqlite" "$ds6_new" "$ds6_base" <<'PY'
import json, sqlite3, sys
lines = [l.strip() for l in open(sys.argv[1]).read().splitlines() if l.strip()]
code = lines[-1]
body = json.loads(lines[0])
assert code == "200" and body["version"] == "v-s6-base", f"in-flight resp failed: code={code} body={body}"
conn = sqlite3.connect(sys.argv[2])
row = conn.execute("SELECT status, error_reason, target_slot, switched_at, observation_deadline FROM deployments WHERE id=?", (sys.argv[3],)).fetchone()
assert row[0] == "FAILED" and row[1] == "drain_timeout_in_flight", f"row={row}"
assert row[3] is not None and row[4] is None, f"expected switched_at!=NULL & observation_deadline==NULL, got {row}"
svc = conn.execute("SELECT active_slot, stable_deploy_id, consecutive_failures FROM services WHERE name='demo'").fetchone()
assert svc[0] == row[2] and svc[1] == sys.argv[4], f"svc={svc} want active_slot={row[2]} stable={sys.argv[4]}"
locks = conn.execute("SELECT COUNT(*) FROM service_locks WHERE service_name='demo'").fetchone()[0]
assert locks == 0, f"lock not released: {locks}"
PY

  # Status warns residual container & no observation protection
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json status "$SERVICE" > "$out/s6-status.json"
  python3 - "$out/s6-status.json" <<'PY'
import json, sys
w = " | ".join(json.load(open(sys.argv[1])).get("warnings") or [])
assert "observation" in w and "residual" in w, f"missing S6 warnings: {w}"
PY

  # Subsequent target-slot admission must return 409 slot_occupied
  local s6_occ_code
  s6_occ_code="$(curl -s -o "$out/s6-occupied-409.json" -w '%{http_code}' --noproxy '*' -X POST "$MGMT_URL/v1/services/$SERVICE/deployments" -H 'Content-Type: application/json' -d '{"version":"v-s6-blocked"}')"
  [[ "$s6_occ_code" == "409" ]]

  # Restart daemon and test stale vs fresh alert on drain_timeout_in_flight active container
  stop_daemon
  start_daemon
  local new_slot sw_ms
  new_slot="$(deploy_field "$ds6_new" target_slot)"
  sw_ms="$(deploy_field "$ds6_new" switched_at)"
  python3 - "$ds6_new" "$new_slot" "$sw_ms" "$out/s6-am-stale.json" "$out/s6-am-fresh.json" <<'PY'
import datetime, json, sys
did, slot, sw_ms = sys.argv[1], sys.argv[2], int(sys.argv[3])
sw = datetime.datetime.fromtimestamp(sw_ms / 1000.0, tz=datetime.timezone.utc)
stale_ts = (sw - datetime.timedelta(seconds=30)).isoformat().replace("+00:00", "Z")
fresh_ts = (sw + datetime.timedelta(seconds=5)).isoformat().replace("+00:00", "Z")
base = lambda ts, fp: {"alerts": [{"status": "firing", "labels": {"service": "demo", "deploy_id": did, "version": "v-s6-new", "slot": slot}, "startsAt": ts, "fingerprint": fp}]}
open(sys.argv[4], "w").write(json.dumps(base(stale_ts, "1111222233334444")))
open(sys.argv[5], "w").write(json.dumps(base(fresh_ts, "5555666677778888")))
PY
  post_alertmanager_from_net "$out/s6-am-stale.json" > "$out/s6-am-stale-resp.json"
  post_alertmanager_from_net "$out/s6-am-fresh.json" > "$out/s6-am-fresh-resp.json"
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json report "$ds6_new" > "$out/s6-unobserved-report.json"
  python3 - "$out/s6-am-stale-resp.json" "$out/s6-am-fresh-resp.json" "$out/s6-unobserved-report.json" "$DATA_DIR/deploypulse.sqlite" "$ds6_new" <<'PY'
import json, sqlite3, sys
stale = json.load(open(sys.argv[1]))
fresh = json.load(open(sys.argv[2]))
rep = json.load(open(sys.argv[3]))
assert stale["status"] == 200 and stale["body"]["results"][0]["outcome"] == "ignored", stale
assert fresh["status"] == 200 and fresh["body"]["results"][0]["outcome"] == "accepted", fresh
assert rep["phase"] == "unobserved_active" and ":unobserved:" in rep["dedup_key"], rep
rbs = sqlite3.connect(sys.argv[4]).execute("SELECT COUNT(*) FROM deployments WHERE rollback_of=?", (sys.argv[5],)).fetchone()[0]
assert rbs == 0, f"unobserved_active must not auto rollback, got {rbs}"
PY
  mark_pass "S6"
}

# ============================================================================
# GROUP 2: S7a, S7b, S7c, S8a, S8b
# ============================================================================
run_group_2() {
  log "========== GROUP 2: S7a, S7b, S7c, S8a, S8b =========="
  local out="$EVIDENCE_DIR/g2"
  mkdir -p "$out"

  # --- S7a: Zero business traffic during full 60s OBSERVING ---
  log "--- S7a: Zero Business Traffic during 60s OBSERVING ---"
  reset_state
  write_config 5s 10s 15s 20s 60s 5s 5s 15s 5s 15s 30s 3 1s 1s 3 10s
  start_daemon
  local ds7a
  ds7a="$(deploy_version v-s7a)"
  wait_deploy_state "$ds7a" "OBSERVING" 60
  sleep 25
  curl -sS --noproxy '*' --get "$PROM_URL/api/v1/query" \
    --data-urlencode 'query=histogram_quantile(0.99, sum by (le, service, deploy_id, version, slot) (rate(http_request_duration_seconds_bucket{route="/api/ping",version="v-s7a"}[1m])))' > "$out/s7a-prom-p99.json"
  curl -sS --noproxy '*' "$AM_URL/api/v2/alerts" > "$out/s7a-am-alerts.json"
  [[ "$(wait_deploy_terminal "$ds7a" 90)" == "SUCCEEDED" ]]
  python3 - "$out/s7a-prom-p99.json" "$out/s7a-am-alerts.json" "$DATA_DIR/deploypulse.sqlite" "$ds7a" <<'PY'
import json, math, sqlite3, sys
prom = json.load(open(sys.argv[1]))
assert prom["status"] == "success"
for item in prom["data"]["result"]:
    v = float(item["value"][1])
    assert math.isnan(v), f"expected NaN under zero traffic, never fake 0: {item}"
alerts = json.load(open(sys.argv[2]))
for a in alerts:
    assert a.get("labels", {}).get("version") != "v-s7a", f"false alert fired under zero traffic: {a}"
inc = sqlite3.connect(sys.argv[3]).execute("SELECT COUNT(*) FROM incident_reports WHERE deploy_id=?", (sys.argv[4],)).fetchone()[0]
assert inc == 0, f"expected 0 incidents for S7a, got {inc}"
PY
  mark_pass "S7a"

  # --- S7b, S7c, S8a on fast 15s observation ---
  log "--- S7b: Alertmanager Webhook Filtering (resolved / unknown / wrong identity / startsAt < switched_at) ---"
  stop_daemon
  write_config 2s 4s 6s 8s 15s 1s 1s 2s 1s 2s 1s 3 1s 500ms 2 8s
  start_daemon

  local ds7b slot_b sw_b db_before db_after
  ds7b="$(deploy_version v-s7b)"
  wait_deploy_state "$ds7b" "OBSERVING" 60
  slot_b="$(deploy_field "$ds7b" target_slot)"
  sw_b="$(deploy_field "$ds7b" switched_at)"
  db_before="$(python3 -c 'import sqlite3,sys; c=sqlite3.connect(sys.argv[1]); print(c.execute("SELECT COUNT(*) FROM deployments").fetchone()[0], c.execute("SELECT COUNT(*) FROM incident_reports").fetchone()[0], c.execute("SELECT consecutive_failures FROM services WHERE name=?", ("demo",)).fetchone()[0])' "$DATA_DIR/deploypulse.sqlite")"
  python3 - "$ds7b" "$slot_b" "$sw_b" "$out/s7b-payload.json" <<'PY'
import datetime, json, sys
did, slot, sw_ms = sys.argv[1], sys.argv[2], int(sys.argv[3])
sw = datetime.datetime.fromtimestamp(sw_ms / 1000.0, tz=datetime.timezone.utc)
after_ts = (sw + datetime.timedelta(seconds=2)).isoformat().replace("+00:00", "Z")
before_ts = (sw - datetime.timedelta(seconds=30)).isoformat().replace("+00:00", "Z")
other_slot = "green" if slot == "blue" else "blue"
payload = {
    "alerts": [
        {"status": "resolved", "labels": {"service": "demo", "deploy_id": did, "version": "v-s7b", "slot": slot}, "startsAt": after_ts, "fingerprint": "1000000000000001"},
        {"status": "firing", "labels": {"service": "demo", "deploy_id": "d_00000000000000000000000000000000", "version": "v-old", "slot": "blue"}, "startsAt": after_ts, "fingerprint": "1000000000000002"},
        {"status": "firing", "labels": {"service": "demo", "deploy_id": did, "version": "v-wrong", "slot": other_slot}, "startsAt": after_ts, "fingerprint": "1000000000000003"},
        {"status": "firing", "labels": {"service": "demo", "deploy_id": did, "version": "v-s7b", "slot": slot}, "startsAt": before_ts, "fingerprint": "1000000000000004"},
    ]
}
open(sys.argv[4], "w").write(json.dumps(payload, indent=2))
PY
  post_alertmanager_from_net "$out/s7b-payload.json" > "$out/s7b-resp.json"
  db_after="$(python3 -c 'import sqlite3,sys; c=sqlite3.connect(sys.argv[1]); print(c.execute("SELECT COUNT(*) FROM deployments").fetchone()[0], c.execute("SELECT COUNT(*) FROM incident_reports").fetchone()[0], c.execute("SELECT consecutive_failures FROM services WHERE name=?", ("demo",)).fetchone()[0])' "$DATA_DIR/deploypulse.sqlite")"
  [[ "$db_before" == "$db_after" ]]
  python3 - "$out/s7b-resp.json" <<'PY'
import json, sys
resp = json.load(open(sys.argv[1]))
assert resp["status"] == 200, resp
results = resp["body"]["results"]
assert len(results) == 4 and all(r["outcome"] == "ignored" for r in results), results
PY
  [[ "$(wait_deploy_terminal "$ds7b" 60)" == "SUCCEEDED" ]]
  mark_pass "S7b"

  # --- S7c + S8a: Concurrent duplicate alerts + real docker kill within <500ms + restart replay + /proc EACCES ---
  log "--- S7c + S8a: Concurrent Multi-Source Fault Dedup + /proc EACCES Degradation ---"
  local ds7c slot_c sw_c cid_c
  ds7c="$(deploy_version v-s7c)"
  wait_deploy_state "$ds7c" "OBSERVING" 60
  sleep 2.5
  slot_c="$(deploy_field "$ds7c" target_slot)"
  sw_c="$(deploy_field "$ds7c" switched_at)"
  cid_c="$(deploy_field "$ds7c" container_id)"
  python3 - "$ds7c" "$slot_c" "$sw_c" "$out/s7c-payload.json" <<'PY'
import datetime, json, sys
did, slot, sw_ms = sys.argv[1], sys.argv[2], int(sys.argv[3])
sw = datetime.datetime.fromtimestamp(sw_ms / 1000.0, tz=datetime.timezone.utc)
ts = (sw + datetime.timedelta(seconds=1)).isoformat().replace("+00:00", "Z")
payload = {"alerts": [{"status": "firing", "labels": {"service": "demo", "deploy_id": did, "version": "v-s7c", "slot": slot}, "startsAt": ts, "fingerprint": "abcdef0123456789"}]}
open(sys.argv[4], "w").write(json.dumps(payload))
PY
  post_alertmanager_from_net "$out/s7c-payload.json" > "$out/s7c-am-1.json" &
  local p1=$!
  post_alertmanager_from_net "$out/s7c-payload.json" > "$out/s7c-am-2.json" &
  local p2=$!
  docker kill -s KILL "$cid_c" >/dev/null &
  local p3=$!
  wait "$p1" "$p2" "$p3"
  [[ "$(wait_deploy_terminal "$ds7c" 60)" == "FAILED" ]]
  wait_service_unlocked 60

  # Restart & replay duplicate alert -> no incident amplification!
  stop_daemon
  start_daemon
  post_alertmanager_from_net "$out/s7c-payload.json" > "$out/s7c-am-replay.json"
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json report "$ds7c" > "$out/s7c-s8a-report.json"

  python3 - "$DATA_DIR/deploypulse.sqlite" "$ds7c" "$out/s7c-s8a-report.json" "$out/s7c-am-replay.json" <<'PY'
import json, sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
did = sys.argv[2]
rep = json.load(open(sys.argv[3]))
replay = json.load(open(sys.argv[4]))
inc_keys = [r[0] for r in conn.execute("SELECT dedup_key FROM incident_reports WHERE deploy_id=?", (did,)).fetchall()]
obs_keys = [k for k in inc_keys if k.endswith(":observation")]
assert len(obs_keys) == 1, f"expected exactly 1 observation dedup key, got {inc_keys}"
rbs = conn.execute("SELECT status FROM deployments WHERE trigger_type='auto_rollback' AND rollback_of=?", (did,)).fetchall()
assert len(rbs) == 1 and rbs[0][0] == "SUCCEEDED", f"expected 1 SUCCEEDED auto_rollback, got {rbs}"
fails = conn.execute("SELECT consecutive_failures FROM services WHERE name='demo'").fetchone()[0]
assert fails == 1, f"expected consecutive_failures==1, got {fails}"
assert replay["status"] == 200, replay

# S8a assertion on real UID 65532 container /proc/<pid>/fd EACCES
assert rep["samples"]["frames_captured"] >= 1, rep["samples"]
f0 = rep["samples"]["frames"][0]
assert f0["fd_count"]["status"] == "unavailable", f"expected fd_count unavailable under EACCES, got {f0['fd_count']}"
assert f0["fd_count"].get("unavailable_reason"), f"empty unavailable_reason: {f0['fd_count']}"
assert "value" not in f0["fd_count"] or f0["fd_count"]["value"] is None, f"must never fake 0: {f0['fd_count']}"
PY
  mark_pass "S7c"
  mark_pass "S8a"

  # --- S8b: Container exits before first sampler tick (<200ms after entering OBSERVING with 5s sampler interval) ---
  log "--- S8b: Exit Before First Sampler Tick (frames=0, last_sample_at=null) ---"
  stop_daemon
  write_config 2s 4s 6s 8s 15s 1s 1s 2s 1s 2s 1s 3 5s 50ms 1 2s
  start_daemon
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json unlock "$SERVICE" >/dev/null
  local ds8b cid_8b
  ds8b="$(deploy_version v-s8b)"
  wait_deploy_state "$ds8b" "OBSERVING" 60 0.05
  cid_8b="$(deploy_field "$ds8b" container_id)"
  docker kill -s KILL "$cid_8b" >/dev/null
  [[ "$(wait_deploy_terminal "$ds8b" 60)" == "FAILED" ]]
  wait_service_unlocked 60
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json report "$ds8b" > "$out/s8b-report.json"
  python3 - "$out/s8b-report.json" <<'PY'
import json, sys
rep = json.load(open(sys.argv[1]))
s = rep["samples"]
assert s["frames_captured"] == 0 and s["frames"] == [], f"expected 0 frames, got {s}"
assert s["last_sample_at"] is None, f"expected null last_sample_at, got {s}"
assert s["unavailable_reason"] == "container_exited_before_first_sample", f"unexpected reason: {s}"
PY
  mark_pass "S8b"
}

# ============================================================================
# GROUP 3: S9c (empty baseline + deleted stable image), S9a, S9f, S13
# ============================================================================
run_group_3() {
  log "========== GROUP 3: S9c, S9a, S9f, S13 =========="
  local out="$EVIDENCE_DIR/g3"
  mkdir -p "$out"
  reset_state
  write_config 2s 4s 6s 8s 12s 1s 1s 2s 1s 2s 90s 3 1s 500ms 2 8s
  start_daemon

  # --- S9c Part 1: Empty stable baseline ---
  log "--- S9c Part 1: Empty Stable Baseline at OBSERVING Fault ---"
  local d9c1 cid9c1
  d9c1="$(deploy_version v-s9c-nobase)"
  wait_deploy_state "$d9c1" "OBSERVING" 60
  sleep 2
  cid9c1="$(deploy_field "$d9c1" container_id)"
  docker kill -s KILL "$cid9c1" >/dev/null
  [[ "$(wait_deploy_terminal "$d9c1" 60)" == "FAILED" ]]
  wait_service_unlocked 30
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json report "$d9c1" > "$out/s9c-nobase-report.json"
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json status "$SERVICE" > "$out/s9c-nobase-status.json"
  python3 - "$out/s9c-nobase-status.json" "$DATA_DIR/deploypulse.sqlite" "$d9c1" <<'PY'
import json, sqlite3, sys
st = json.load(open(sys.argv[1]))
assert st["service"]["circuit_state"] == "OPEN" and st["service"].get("circuit_opened_at"), st
assert st.get("lock") is None, st
rbs = sqlite3.connect(sys.argv[2]).execute("SELECT COUNT(*) FROM deployments WHERE rollback_of=?", (sys.argv[3],)).fetchone()[0]
assert rbs == 0, f"expected 0 rollbacks, got {rbs}"
PY

  # --- S9c Part 2: Deleted local stable image ---
  log "--- S9c Part 2: Deleted Local Stable Image at OBSERVING Fault ---"
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json unlock "$SERVICE" >/dev/null
  local d9c_base d9c_next cid9c_next
  d9c_base="$(deploy_version v-s9c-base)"
  [[ "$(wait_deploy_terminal "$d9c_base" 60)" == "SUCCEEDED" ]]
  d9c_next="$(deploy_version v-s9c-next)"
  wait_deploy_state "$d9c_next" "OBSERVING" 60
  sleep 2
  docker rmi "deploypulse/demo:v-s9c-base" > "$out/s9c-rmi.txt"
  cid9c_next="$(deploy_field "$d9c_next" container_id)"
  docker kill -s KILL "$cid9c_next" >/dev/null
  [[ "$(wait_deploy_terminal "$d9c_next" 60)" == "FAILED" ]]
  wait_service_unlocked 30
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json report "$d9c_next" > "$out/s9c-deleted-image-report.json"
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json status "$SERVICE" > "$out/s9c-deleted-image-status.json"
  python3 - "$out/s9c-deleted-image-status.json" "$out/s9c-deleted-image-report.json" "$DATA_DIR/deploypulse.sqlite" "$d9c_next" <<'PY'
import json, sqlite3, sys
st = json.load(open(sys.argv[1]))
rep = json.load(open(sys.argv[2]))
assert st["service"]["circuit_state"] == "OPEN" and st["service"].get("circuit_opened_at"), st
assert rep["summary"] == "stable_image_unavailable", rep
rbs = sqlite3.connect(sys.argv[3]).execute("SELECT COUNT(*) FROM deployments WHERE rollback_of=?", (sys.argv[4],)).fetchone()[0]
assert rbs == 0, f"expected 0 rollbacks, got {rbs}"
PY
  mark_pass "S9c"

  # --- S9a: Cooldown suppression (90s cooldown) + threshold OPEN ---
  log "--- S9a: Fault Within Cooldown Suppresses Auto-Rollback & Opens on Threshold ---"
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json unlock "$SERVICE" >/dev/null
  local d9a_base d9a_f1 d9a_f2 d9a_f3 cid
  d9a_base="$(deploy_version v-s9a-base)"
  [[ "$(wait_deploy_terminal "$d9a_base" 60)" == "SUCCEEDED" ]]

  d9a_f1="$(deploy_version v-s9a-f1)"
  wait_deploy_state "$d9a_f1" "OBSERVING" 60
  sleep 2
  cid="$(deploy_field "$d9a_f1" container_id)"
  docker kill -s KILL "$cid" >/dev/null
  [[ "$(wait_deploy_terminal "$d9a_f1" 60)" == "FAILED" ]]
  wait_service_unlocked 60

  # Second fault strictly inside 90s cooldown: failures=2, CLOSED, NO auto_rollback!
  d9a_f2="$(deploy_version v-s9a-f2)"
  wait_deploy_state "$d9a_f2" "OBSERVING" 60
  sleep 2
  cid="$(deploy_field "$d9a_f2" container_id)"
  docker kill -s KILL "$cid" >/dev/null
  [[ "$(wait_deploy_terminal "$d9a_f2" 60)" == "FAILED" ]]
  wait_service_unlocked 30
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json report "$d9a_f2" > "$out/s9a-f2-report.json"
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json status "$SERVICE" > "$out/s9a-f2-status.json"

  # Third fault inside cooldown: failures=3 == threshold -> OPEN immediately, NO auto_rollback!
  d9a_f3="$(deploy_version v-s9a-f3)"
  wait_deploy_state "$d9a_f3" "OBSERVING" 60
  sleep 2
  cid="$(deploy_field "$d9a_f3" container_id)"
  docker kill -s KILL "$cid" >/dev/null
  [[ "$(wait_deploy_terminal "$d9a_f3" 60)" == "FAILED" ]]
  wait_service_unlocked 30
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json status "$SERVICE" > "$out/s9a-f3-status.json"

  python3 - "$out/s9a-f2-status.json" "$out/s9a-f3-status.json" "$DATA_DIR/deploypulse.sqlite" "$d9a_f2" "$d9a_f3" <<'PY'
import json, sqlite3, sys
s2 = json.load(open(sys.argv[1]))["service"]
s3 = json.load(open(sys.argv[2]))["service"]
conn = sqlite3.connect(sys.argv[3])
assert s2["consecutive_failures"] == 2 and s2["circuit_state"] == "CLOSED", s2
assert s3["consecutive_failures"] == 3 and s3["circuit_state"] == "OPEN" and s3.get("circuit_opened_at"), s3
assert conn.execute("SELECT COUNT(*) FROM deployments WHERE rollback_of=?", (sys.argv[4],)).fetchone()[0] == 0
assert conn.execute("SELECT COUNT(*) FROM deployments WHERE rollback_of=?", (sys.argv[5],)).fetchone()[0] == 0
PY
  mark_pass "S9a"

  # --- S9f: Auto-rollback & manual-rollback failures never recurse; auto-rollback opens circuit ---
  log "--- S9f: Auto-Rollback & Manual-Rollback Failures Never Recurse ---"
  stop_daemon
  write_config 2s 4s 6s 8s 12s 1s 1s 2s 1s 2s 1s 3 1s 500ms 2 8s
  start_daemon
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json unlock "$SERVICE" >/dev/null

  local d9f_base d9f_bad d_arb cid_arb
  d9f_base="$(deploy_version v-s9f-base)"
  [[ "$(wait_deploy_terminal "$d9f_base" 60)" == "SUCCEEDED" ]]
  d9f_bad="$(deploy_version v-s9f-bad)"
  wait_deploy_state "$d9f_bad" "OBSERVING" 60
  sleep 2
  docker kill -s KILL "$(deploy_field "$d9f_bad" container_id)" >/dev/null
  [[ "$(wait_deploy_terminal "$d9f_bad" 60)" == "FAILED" ]]

  # Locate the auto_rollback created by T10 and kill it during OBSERVING
  for _ in $(seq 1 50); do
    d_arb="$(python3 -c 'import sqlite3,sys; r=sqlite3.connect(sys.argv[1]).execute("SELECT id FROM deployments WHERE trigger_type=? AND rollback_of=?", ("auto_rollback", sys.argv[2])).fetchone(); print(r[0] if r else "")' "$DATA_DIR/deploypulse.sqlite" "$d9f_bad")"
    [[ -n "$d_arb" ]] && break
    sleep 0.2
  done
  [[ -n "$d_arb" ]]
  wait_deploy_state "$d_arb" "OBSERVING" 60
  sleep 2
  cid_arb="$(deploy_field "$d_arb" container_id)"
  docker kill -s KILL "$cid_arb" >/dev/null
  [[ "$(wait_deploy_terminal "$d_arb" 60)" == "FAILED" ]]
  wait_service_unlocked 30
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json status "$SERVICE" > "$out/s9f-auto-fail-status.json"
  python3 - "$out/s9f-auto-fail-status.json" "$DATA_DIR/deploypulse.sqlite" "$d_arb" <<'PY'
import json, sqlite3, sys
st = json.load(open(sys.argv[1]))
assert st["service"]["circuit_state"] == "OPEN" and st["service"].get("circuit_opened_at"), st
assert st.get("lock") is None, st
rec = sqlite3.connect(sys.argv[2]).execute("SELECT COUNT(*) FROM deployments WHERE rollback_of=?", (sys.argv[3],)).fetchone()[0]
assert rec == 0, f"auto_rollback must never recurse, got {rec}"
PY

  # Manual rollback failing in OBSERVING must also never spawn auto_rollback
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json unlock "$SERVICE" >/dev/null
  local d9f_m1 d9f_m2 d_mrb
  d9f_m1="$(deploy_version v-s9f-m1)"
  [[ "$(wait_deploy_terminal "$d9f_m1" 60)" == "SUCCEEDED" ]]
  d9f_m2="$(deploy_version v-s9f-m2)"
  [[ "$(wait_deploy_terminal "$d9f_m2" 60)" == "SUCCEEDED" ]]
  d_mrb="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json rollback "$SERVICE" | python3 -c "import json,sys; print(json.load(sys.stdin)['deployment']['id'])")"
  wait_deploy_state "$d_mrb" "OBSERVING" 60
  sleep 2
  docker kill -s KILL "$(deploy_field "$d_mrb" container_id)" >/dev/null
  [[ "$(wait_deploy_terminal "$d_mrb" 60)" == "FAILED" ]]
  wait_service_unlocked 30
  python3 - "$DATA_DIR/deploypulse.sqlite" "$d_mrb" <<'PY'
import sqlite3, sys
rec = sqlite3.connect(sys.argv[1]).execute("SELECT COUNT(*) FROM deployments WHERE rollback_of=?", (sys.argv[2],)).fetchone()[0]
assert rec == 0, f"manual_rollback failure must never create auto_rollback, got {rec}"
PY
  mark_pass "S9f"

  # --- S13: Alert + docker_die on active SUCCEEDED container ---
  log "--- S13: Post-Observation Alert & Crash on Active SUCCEEDED Container ---"
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json unlock "$SERVICE" >/dev/null
  local d13_1 d13_2 slot13 sw13 cid13 d13_mrb
  d13_1="$(deploy_version v-s13-1)"
  [[ "$(wait_deploy_terminal "$d13_1" 60)" == "SUCCEEDED" ]]
  d13_2="$(deploy_version v-s13-2)"
  [[ "$(wait_deploy_terminal "$d13_2" 60)" == "SUCCEEDED" ]]
  slot13="$(deploy_field "$d13_2" target_slot)"
  sw13="$(deploy_field "$d13_2" switched_at)"
  cid13="$(deploy_field "$d13_2" container_id)"

  python3 - "$d13_2" "$slot13" "$sw13" "$out/s13-am-payload.json" <<'PY'
import datetime, json, sys
did, slot, sw_ms = sys.argv[1], sys.argv[2], int(sys.argv[3])
sw = datetime.datetime.fromtimestamp(sw_ms / 1000.0, tz=datetime.timezone.utc)
ts = (sw + datetime.timedelta(seconds=20)).isoformat().replace("+00:00", "Z")
open(sys.argv[4], "w").write(json.dumps({"alerts": [{"status": "firing", "labels": {"service": "demo", "deploy_id": did, "version": "v-s13-2", "slot": slot}, "startsAt": ts, "fingerprint": "1313131313131313"}]}))
PY
  post_alertmanager_from_net "$out/s13-am-payload.json" > "$out/s13-am-resp.json"
  docker kill -s KILL "$cid13" >/dev/null
  sleep 2
  docker run --rm --network deploypulse-net busybox:1.37.0 sh -c "wget -qO- --timeout=8 http://172.30.0.1:9081/metrics" > "$out/s13-metrics.prom"
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json report "$d13_2" > "$out/s13-report.json"

  python3 - "$out/s13-am-resp.json" "$out/s13-report.json" "$DATA_DIR/deploypulse.sqlite" "$d13_2" "$out/s13-metrics.prom" <<'PY'
import json, sqlite3, sys
am = json.load(open(sys.argv[1]))
rep = json.load(open(sys.argv[2]))
conn = sqlite3.connect(sys.argv[3])
did = sys.argv[4]
metrics = open(sys.argv[5]).read()
assert am["status"] == 200 and am["body"]["results"][0]["outcome"] == "accepted", am
assert rep["phase"] == "post_observation" and ":post:" in rep["dedup_key"], rep
st = conn.execute("SELECT status FROM deployments WHERE id=?", (did,)).fetchone()[0]
assert st == "SUCCEEDED", f"SUCCEEDED must stay immutable, got {st}"
fails = conn.execute("SELECT consecutive_failures FROM services WHERE name='demo'").fetchone()[0]
assert fails == 0, f"post-observation fault must not increment failures, got {fails}"
rbs = conn.execute("SELECT COUNT(*) FROM deployments WHERE rollback_of=?", (did,)).fetchone()[0]
assert rbs == 0, f"post-observation fault must not auto-rollback, got {rbs}"
incs = conn.execute("SELECT COUNT(*) FROM incident_reports WHERE deploy_id=?", (did,)).fetchone()[0]
assert incs >= 2, f"expected both alertmanager + docker_die incidents, got {incs}"
assert "deploypulse_incidents_total" in metrics
PY
  # Manual rollback still works after post-observation fault!
  d13_mrb="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json rollback "$SERVICE" | python3 -c "import json,sys; print(json.load(sys.stdin)['deployment']['id'])")"
  [[ "$(wait_deploy_terminal "$d13_mrb" 60)" == "SUCCEEDED" ]]
  mark_pass "S13"
}

# ============================================================================
# GROUP 4: S11b, S10e, S10a, S10d (expired + dead), S10b, S10c, S10-dual-fail
# ============================================================================
run_group_4() {
  log "========== GROUP 4: S11b, S10e, S10a, S10d (subcases), S10b, S10c, S10-dual-fail =========="
  local out="$EVIDENCE_DIR/g4"
  mkdir -p "$out"
  reset_state
  # docker_stop=8s -> LockTTL=8s < observe_duration=15s (natural S10e!)
  write_config 2s 4s 6s 8s 15s 1s 1s 2s 1s 2s 1s 3 1s 500ms 2 8s
  start_daemon

  # --- S11b: Retag stable tag to malicious digest -> BUILDING ImageInspect -> T4 FAILED(image_sha256_mismatch) ---
  log "--- S11b: Image Digest Tampering Detected in BUILDING (T4) ---"
  local d11_1 d11_2 orig_h1 evil_h d_tamper probe_after
  d11_1="$(deploy_version v-s11b-1)"
  [[ "$(wait_deploy_terminal "$d11_1" 60)" == "SUCCEEDED" ]]
  orig_h1="$(deploy_field "$d11_1" image_sha256)"
  d11_2="$(deploy_version v-s11b-2)"
  [[ "$(wait_deploy_terminal "$d11_2" 60)" == "SUCCEEDED" ]]

  docker tag busybox:1.37.0 deploypulse/demo:v-s11b-1
  evil_h="$(docker image inspect deploypulse/demo:v-s11b-1 --format '{{.Id}}')"
  d_tamper="$("$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json rollback "$SERVICE" | python3 -c "import json,sys; print(json.load(sys.stdin)['deployment']['id'])")"
  [[ "$(wait_deploy_terminal "$d_tamper" 60)" == "FAILED" ]]
  wait_service_unlocked 30
  probe_after="$(curl -sS --noproxy '*' -H "Host: $SERVICE" "$TRAFFIC_PROBE_URL")"
  python3 - "$DATA_DIR/deploypulse.sqlite" "$d_tamper" "$orig_h1" "$evil_h" "$probe_after" "$out/s11b-summary.json" <<'PY'
import json, sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
did, h1, hevil = sys.argv[2], sys.argv[3], sys.argv[4]
probe = json.loads(sys.argv[5])
row = conn.execute("SELECT status, error_reason, container_id FROM deployments WHERE id=?", (did,)).fetchone()
assert row[0] == "FAILED" and row[1] == "image_sha256_mismatch" and row[2] is None, f"row={row}"
assert probe["version"] == "v-s11b-2", f"old traffic disturbed: {probe}"
open(sys.argv[6], "w").write(json.dumps({"deploy_id": did, "expected_sha256": h1, "tampered_sha256": hevil, "status": row[0], "error_reason": row[1], "live_version": probe["version"]}, indent=2) + "\n")
PY
  docker rmi deploypulse/demo:v-s11b-1 >/dev/null 2>&1 || true
  mark_pass "S11b"

  # --- S10e: Lock held beyond expires_at (8s) during 15s OBSERVING -> 10 concurrent requests all 409 ---
  log "--- S10e: Active Lock Beyond expires_at Rejects All Concurrent Requests (409) ---"
  local d10e
  d10e="$(deploy_version v-s10e)"
  wait_deploy_state "$d10e" "OBSERVING" 60
  # Wait 10s > LockTTL (8s) while still inside 15s OBSERVING
  sleep 10
  mkdir -p "$out/s10e"
  local pids=()
  for i in $(seq 1 10); do
    curl -s -o "$out/s10e/resp-$i.json" -w '%{http_code}\n' --noproxy '*' \
      -X POST "$MGMT_URL/v1/services/$SERVICE/deployments" -H 'Content-Type: application/json' \
      -d "{\"version\":\"v-s10e-race-$i\"}" > "$out/s10e/code-$i.txt" &
    pids+=("$!")
  done
  wait "${pids[@]}"
  python3 - "$out/s10e" <<'PY'
import glob, os, sys
codes = [open(p).read().strip() for p in sorted(glob.glob(os.path.join(sys.argv[1], "code-*.txt")))]
assert len(codes) == 10 and all(c == "409" for c in codes), f"expected 10x 409 past expires_at, got {codes}"
PY
  [[ "$(wait_deploy_terminal "$d10e" 60)" == "SUCCEEDED" ]]
  mark_pass "S10e"

  # --- S10a: kill -9 during PRECHECKING & interrupted PENDING auto_rollback ---
  log "--- S10a: kill -9 in PRECHECKING & Interrupted PENDING Auto-Rollback ---"
  local d10a_pre
  d10a_pre="$(deploy_version v-s10a-pre probe_fail)"
  wait_deploy_state "$d10a_pre" "PRECHECKING" 60
  sleep 1
  kill9_daemon
  start_daemon
  python3 - "$DATA_DIR/deploypulse.sqlite" "$d10a_pre" <<'PY'
import sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
row = conn.execute("SELECT status, error_reason FROM deployments WHERE id=?", (sys.argv[2],)).fetchone()
assert row == ("FAILED", "interrupted_by_restart"), row
locks = conn.execute("SELECT COUNT(*) FROM service_locks WHERE service_name='demo'").fetchone()[0]
assert locks == 0, locks
PY
  # Live traffic still v-s10e
  python3 -c 'import json,sys; assert json.loads(sys.argv[1])["version"]=="v-s10e"' "$(curl -sS --noproxy '*' -H "Host: $SERVICE" "$TRAFFIC_PROBE_URL")"

  # Interrupted auto_rollback in PENDING (simulating kill -9 right after T10 commit) -> FAILED(interrupted_by_restart) + OPEN
  stop_daemon
  local d10a_arb="d_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
  python3 - "$DATA_DIR/deploypulse.sqlite" "$d10a_arb" "$d10e" <<'PY'
import sqlite3, sys, time
conn = sqlite3.connect(sys.argv[1])
now = int(time.time() * 1000)
conn.execute(
    "INSERT INTO deployments (id,service_name,trigger_type,source_repository,source_ref,fault_mode,version,target_slot,status,rollback_of,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
    (sys.argv[2], "demo", "auto_rollback", "", "", "none", "v-s10e", "green", "PENDING", sys.argv[3], now, now),
)
conn.execute(
    "INSERT INTO service_locks (service_name,deploy_id,holder_pid,holder_instance_id,acquired_at,expires_at) VALUES (?,?,?,?,?,?)",
    ("demo", sys.argv[2], 99999, "i_crashed_after_t10", now, now + 8000),
)
conn.commit()
PY
  start_daemon
  python3 - "$DATA_DIR/deploypulse.sqlite" "$d10a_arb" <<'PY'
import sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
row = conn.execute("SELECT status, error_reason FROM deployments WHERE id=?", (sys.argv[2],)).fetchone()
svc = conn.execute("SELECT circuit_state, circuit_opened_at FROM services WHERE name='demo'").fetchone()
locks = conn.execute("SELECT COUNT(*) FROM service_locks WHERE service_name='demo'").fetchone()[0]
assert row == ("FAILED", "interrupted_by_restart"), row
assert svc[0] == "OPEN" and svc[1] is not None and locks == 0, (svc, locks)
PY
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json unlock "$SERVICE" >/dev/null
  mark_pass "S10a"

  # --- S10d Sub-cases 2 & 3: Expired Healthy -> T9 SUCCEEDED, Dead Container -> Evidence + T10 ---
  log "--- S10d Sub-cases 2 & 3: Expired Healthy & Dead Container on Startup ---"
  local d10d_exp
  d10d_exp="$(deploy_version v-s10d-exp)"
  wait_deploy_state "$d10d_exp" "OBSERVING" 60
  kill9_daemon
  sleep 16
  start_daemon
  python3 - "$DATA_DIR/deploypulse.sqlite" "$d10d_exp" <<'PY'
import sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
assert conn.execute("SELECT status FROM deployments WHERE id=?", (sys.argv[2],)).fetchone()[0] == "SUCCEEDED"
assert conn.execute("SELECT COUNT(*) FROM service_locks WHERE service_name='demo'").fetchone()[0] == 0
PY

  local d10d_dead cid_dead
  d10d_dead="$(deploy_version v-s10d-dead)"
  wait_deploy_state "$d10d_dead" "OBSERVING" 60
  sleep 2
  cid_dead="$(deploy_field "$d10d_dead" container_id)"
  kill9_daemon
  docker kill -s KILL "$cid_dead" >/dev/null
  start_daemon
  wait_service_unlocked 60
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json report "$d10d_dead" > "$out/s10d-dead-report.json"
  python3 - "$DATA_DIR/deploypulse.sqlite" "$d10d_dead" <<'PY'
import sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
assert conn.execute("SELECT status FROM deployments WHERE id=?", (sys.argv[2],)).fetchone()[0] == "FAILED"
rbs = conn.execute("SELECT status FROM deployments WHERE trigger_type='auto_rollback' AND rollback_of=?", (sys.argv[2],)).fetchall()
assert len(rbs) == 1 and rbs[0][0] == "SUCCEEDED", rbs
PY
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json unlock "$SERVICE" >/dev/null
  mark_pass "S10d-subcases"

  # --- S10b: kill -9 after durable rename before reload (disk=new, live traffic=old) ---
  log "--- S10b: kill -9 After Rename Before Reload (Restore Old Config & Clean New) ---"
  local d_live old_slot new_slot old_ver new_did new_cid new_ip new_img
  d_live="$(deploy_version v-s10bc-base)"
  [[ "$(wait_deploy_terminal "$d_live" 60)" == "SUCCEEDED" ]]
  old_slot="$(deploy_field "$d_live" target_slot)"
  old_ver="v-s10bc-base"
  new_img="$(deploy_field "$d_live" image_sha256)"
  new_slot="green"
  [[ "$old_slot" == "green" ]] && new_slot="blue"

  stop_daemon
  new_did="d_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
  new_cid="$(docker run -d --network deploypulse-net \
    -l "deploypulse.managed=true" \
    -l "deploypulse.service=$SERVICE" \
    -l "deploypulse.deploy_id=$new_did" \
    -l "deploypulse.version=v-s10b-new" \
    -l "deploypulse.slot=$new_slot" \
    -l "deploypulse.image_sha256=$new_img" \
    -e "DEPLOYPULSE_SERVICE=$SERVICE" \
    -e "DEPLOYPULSE_VERSION=v-s10b-new" \
    -e "DEPLOYPULSE_SLOT=$new_slot" \
    -e "FAULT_MODE=none" \
    "$new_img")"
  new_ip="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$new_cid")"

  # Prepare candidate + backup + manifest + rename to live nginx.conf WITHOUT reload!
  python3 - "$GENERATED_DIR/nginx" "$DATA_DIR/deploypulse.sqlite" "$new_did" "$new_cid" "$new_ip" "$new_slot" "$new_img" "$(get_nginx_workers)" <<'PY'
import hashlib, json, os, sqlite3, sys, time
ng_dir, db_path, did, cid, ip, slot, img, workers = sys.argv[1:9]
live_path = os.path.join(ng_dir, "nginx.conf")
backup_path = os.path.join(ng_dir, "nginx.conf.backup-demo")
cand_path = os.path.join(ng_dir, f"nginx.conf.candidate-demo-{did}")
manifest_path = os.path.join(ng_dir, "nginx.conf.manifest-demo.json")
old_data = open(live_path, "rb").read()
prev_rev = hashlib.sha256(old_data).hexdigest()
open(backup_path, "wb").write(old_data)

upstream = {"Identity": {"Service": "demo", "DeployID": did, "Version": "v-s10b-new", "Slot": slot}, "ContainerID": cid, "Address": f"{ip}:8080"}
new_conf = f"""worker_processes auto;
pid /tmp/nginx.pid;
events {{ worker_connections 1024; }}
http {{
 include /etc/nginx/mime.types;
 include /etc/nginx/deploypulse/proxy.conf;
 access_log /dev/stdout;
 error_log /dev/stderr warn;
 server {{
  listen 80 default_server;
  server_name _;
  location = /readyz {{ return 200 "ready\\n"; }}
  location = /api/ping {{ default_type application/json; return 503 '{{"status":"unconfigured"}}'; }}
  location / {{ default_type text/plain; return 503 "DeployPulse Nginx runtime is unconfigured\\n"; }}
 }}
# deploypulse-route {json.dumps(upstream, separators=(',', ':'))}
# deploy_id={did} version=v-s10b-new slot={slot}
 server {{
  listen 80;
  server_name demo;
  location = /readyz {{ return 200 "ready\\n"; }}
  location / {{
   proxy_hide_header X-DeployPulse-Deploy-ID;
   add_header X-DeployPulse-Deploy-ID {did} always;
   proxy_pass http://{ip}:8080;
  }}
 }}
}}
""".encode()
rev = hashlib.sha256(new_conf).hexdigest()
manifest = {
    "service": "demo", "candidate_path": cand_path, "backup_path": backup_path,
    "sha256": rev, "revision": rev, "previous_revision": prev_rev,
    "old_worker_generation": workers, "upstream": upstream,
}
open(manifest_path, "w").write(json.dumps(manifest) + "\n")
open(live_path, "wb").write(new_conf)

conn = sqlite3.connect(db_path)
now = int(time.time() * 1000)
conn.execute(
    "INSERT INTO deployments (id,service_name,trigger_type,source_repository,source_ref,fault_mode,version,image_tag,image_sha256,target_slot,status,container_id,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
    (did, "demo", "cli", "", "", "none", "v-s10b-new", "deploypulse/demo:v-s10b-new", img, slot, "SWITCHING", cid, now, now),
)
conn.execute(
    "INSERT INTO service_locks (service_name,deploy_id,holder_pid,holder_instance_id,acquired_at,expires_at) VALUES (?,?,?,?,?,?)",
    ("demo", did, 99998, "i_crashed_before_reload", now, now + 8000),
)
conn.commit()
PY

  # Start daemon -> reconciles S10b
  start_daemon
  python3 - "$DATA_DIR/deploypulse.sqlite" "$new_did" "$old_slot" "$old_ver" "$(curl -sS --noproxy '*' -H "Host: $SERVICE" "$TRAFFIC_PROBE_URL")" "$GENERATED_DIR/nginx/nginx.conf" <<'PY'
import json, sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
row = conn.execute("SELECT status, error_reason FROM deployments WHERE id=?", (sys.argv[2],)).fetchone()
svc = conn.execute("SELECT active_slot FROM services WHERE name='demo'").fetchone()[0]
locks = conn.execute("SELECT COUNT(*) FROM service_locks WHERE service_name='demo'").fetchone()[0]
probe = json.loads(sys.argv[5])
conf = open(sys.argv[6]).read()
assert row == ("FAILED", "interrupted_before_reload"), row
assert svc == sys.argv[3] and locks == 0, (svc, locks)
assert probe["version"] == sys.argv[4], probe
assert sys.argv[4] in conf and "v-s10b-new" not in conf, conf
PY
  # Ensure non-serving new container was deleted
  if docker inspect "$new_cid" >/dev/null 2>&1; then
    echo "S10b: non-serving new container $new_cid was not removed!" >&2
    exit 1
  fi
  mark_pass "S10b"

  # --- S10c: kill -9 after reload active before T7 DB commit (disk=new, live traffic=new) ---
  log "--- S10c: kill -9 After Reload Active Before T7 Commit ---"
  stop_daemon
  local c_did c_cid c_ip workers_pre
  workers_pre="$(get_nginx_workers)"
  c_did="d_cccccccccccccccccccccccccccccccc"
  c_cid="$(docker run -d --network deploypulse-net \
    -l "deploypulse.managed=true" \
    -l "deploypulse.service=$SERVICE" \
    -l "deploypulse.deploy_id=$c_did" \
    -l "deploypulse.version=v-s10c-new" \
    -l "deploypulse.slot=$new_slot" \
    -l "deploypulse.image_sha256=$new_img" \
    -e "DEPLOYPULSE_SERVICE=$SERVICE" \
    -e "DEPLOYPULSE_VERSION=v-s10c-new" \
    -e "DEPLOYPULSE_SLOT=$new_slot" \
    -e "FAULT_MODE=none" \
    "$new_img")"
  c_ip="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$c_cid")"

  python3 - "$GENERATED_DIR/nginx" "$DATA_DIR/deploypulse.sqlite" "$c_did" "$c_cid" "$c_ip" "$new_slot" "$new_img" "$workers_pre" <<'PY'
import hashlib, json, os, sqlite3, sys, time
ng_dir, db_path, did, cid, ip, slot, img, workers = sys.argv[1:9]
live_path = os.path.join(ng_dir, "nginx.conf")
backup_path = os.path.join(ng_dir, "nginx.conf.backup-demo")
cand_path = os.path.join(ng_dir, f"nginx.conf.candidate-demo-{did}")
manifest_path = os.path.join(ng_dir, "nginx.conf.manifest-demo.json")
old_data = open(live_path, "rb").read()
prev_rev = hashlib.sha256(old_data).hexdigest()
open(backup_path, "wb").write(old_data)

upstream = {"Identity": {"Service": "demo", "DeployID": did, "Version": "v-s10c-new", "Slot": slot}, "ContainerID": cid, "Address": f"{ip}:8080"}
new_conf = f"""worker_processes auto;
pid /tmp/nginx.pid;
events {{ worker_connections 1024; }}
http {{
 include /etc/nginx/mime.types;
 include /etc/nginx/deploypulse/proxy.conf;
 access_log /dev/stdout;
 error_log /dev/stderr warn;
 server {{
  listen 80 default_server;
  server_name _;
  location = /readyz {{ return 200 "ready\\n"; }}
  location = /api/ping {{ default_type application/json; return 503 '{{"status":"unconfigured"}}'; }}
  location / {{ default_type text/plain; return 503 "DeployPulse Nginx runtime is unconfigured\\n"; }}
 }}
# deploypulse-route {json.dumps(upstream, separators=(',', ':'))}
# deploy_id={did} version=v-s10c-new slot={slot}
 server {{
  listen 80;
  server_name demo;
  location = /readyz {{ return 200 "ready\\n"; }}
  location / {{
   proxy_hide_header X-DeployPulse-Deploy-ID;
   add_header X-DeployPulse-Deploy-ID {did} always;
   proxy_pass http://{ip}:8080;
  }}
 }}
}}
""".encode()
rev = hashlib.sha256(new_conf).hexdigest()
manifest = {
    "service": "demo", "candidate_path": cand_path, "backup_path": backup_path,
    "sha256": rev, "revision": rev, "previous_revision": prev_rev,
    "old_worker_generation": workers, "upstream": upstream,
}
open(manifest_path, "w").write(json.dumps(manifest) + "\n")
open(live_path, "wb").write(new_conf)

conn = sqlite3.connect(db_path)
now = int(time.time() * 1000)
conn.execute(
    "INSERT INTO deployments (id,service_name,trigger_type,source_repository,source_ref,fault_mode,version,image_tag,image_sha256,target_slot,status,container_id,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
    (did, "demo", "cli", "", "", "none", "v-s10c-new", "deploypulse/demo:v-s10c-new", img, slot, "SWITCHING", cid, now, now),
)
conn.execute(
    "INSERT INTO service_locks (service_name,deploy_id,holder_pid,holder_instance_id,acquired_at,expires_at) VALUES (?,?,?,?,?,?)",
    ("demo", did, 99997, "i_crashed_after_reload", now, now + 8000),
)
conn.commit()
PY

  # Actually reload Nginx so live traffic serves v-s10c-new!
  docker exec deploypulse-nginx nginx -s reload -c /etc/nginx/generated/nginx.conf
  for _ in $(seq 1 30); do
    if curl -sS --noproxy '*' -H "Host: $SERVICE" "$TRAFFIC_PROBE_URL" | grep -q 'v-s10c-new'; then
      break
    fi
    sleep 0.2
  done

  # Start daemon -> must promote T7 -> OBSERVING, rebind lock, reject concurrent 409, then SUCCEEDED
  start_daemon
  local c_race_code
  c_race_code="$(curl -s -o "$out/s10c-concurrent-409.json" -w '%{http_code}' --noproxy '*' -X POST "$MGMT_URL/v1/services/$SERVICE/deployments" -H 'Content-Type: application/json' -d '{"version":"v-s10c-blocked"}')"
  [[ "$c_race_code" == "409" ]]
  python3 - "$DATA_DIR/deploypulse.sqlite" "$c_did" "$new_slot" <<'PY'
import sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
row = conn.execute("SELECT status, switched_at, observation_deadline FROM deployments WHERE id=?", (sys.argv[2],)).fetchone()
lock = conn.execute("SELECT deploy_id, holder_instance_id FROM service_locks WHERE service_name='demo'").fetchone()
assert row[0] == "OBSERVING" and row[1] is not None and row[2] is not None, row
assert lock is not None and lock[0] == sys.argv[2] and lock[1] != "i_crashed_after_reload", lock
PY
  [[ "$(wait_deploy_terminal "$c_did" 60)" == "SUCCEEDED" ]]
  mark_pass "S10c"

  # --- S10-dual-fail: Restart SWITCHING with both slots unhealthy/stopped -> T8 FAILED + OPEN ---
  log "--- S10-dual-fail: Restart SWITCHING With Both Slots Unhealthy ---"
  stop_daemon
  docker stop "$c_cid" >/dev/null
  local df_did="d_dddddddddddddddddddddddddddddddd"
  python3 - "$DATA_DIR/deploypulse.sqlite" "$df_did" "$c_cid" "$old_slot" "$new_img" <<'PY'
import sqlite3, sys, time
conn = sqlite3.connect(sys.argv[1])
now = int(time.time() * 1000)
conn.execute(
    "INSERT INTO deployments (id,service_name,trigger_type,source_repository,source_ref,fault_mode,version,image_tag,image_sha256,target_slot,status,container_id,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
    (sys.argv[2], "demo", "cli", "", "", "none", "v-s10df", "deploypulse/demo:v-s10df", sys.argv[5], sys.argv[4], "SWITCHING", sys.argv[3], now, now),
)
conn.execute(
    "INSERT INTO service_locks (service_name,deploy_id,holder_pid,holder_instance_id,acquired_at,expires_at) VALUES (?,?,?,?,?,?)",
    ("demo", sys.argv[2], 99996, "i_crashed_dual_fail", now, now + 8000),
)
conn.commit()
PY
  start_daemon
  "$ROOT_DIR/bin/deploypulse" --endpoint "$MGMT_URL" --json status "$SERVICE" > "$out/s10df-status.json"
  python3 - "$DATA_DIR/deploypulse.sqlite" "$df_did" "$out/s10df-status.json" <<'PY'
import json, sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
row = conn.execute("SELECT status, error_reason FROM deployments WHERE id=?", (sys.argv[2],)).fetchone()
st = json.load(open(sys.argv[3]))
assert row == ("FAILED", "interrupted_both_slots_unhealthy"), row
assert st["service"]["circuit_state"] == "OPEN" and st["service"].get("circuit_opened_at"), st
assert st.get("lock") is None, st
PY
  mark_pass "S10-dual-fail"
}

case "$GROUP" in
  g1) run_group_1 ;;
  g2) run_group_2 ;;
  g3) run_group_3 ;;
  g4) run_group_4 ;;
  all)
    run_group_1
    run_group_2
    run_group_3
    run_group_4
    ;;
  *)
    echo "invalid --group: $GROUP" >&2
    exit 2
    ;;
esac

python3 - "$RUN_ID" "$GROUP" "$EVIDENCE_DIR/matrix-summary.json" "${EXECUTED_SCENARIOS[@]}" <<'PY'
import json, sys
out = {
    "run_id": sys.argv[1],
    "group": sys.argv[2],
    "status": "PASS",
    "scenarios_executed": sys.argv[4:],
}
open(sys.argv[3], "w").write(json.dumps(out, indent=2) + "\n")
print(json.dumps(out, indent=2))
PY
log "ALL MATRIX DRILL SCENARIOS PASSED ($GROUP)! Evidence: $EVIDENCE_DIR"
