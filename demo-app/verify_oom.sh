#!/usr/bin/env bash
set -euo pipefail
umask 077

usage() {
    printf 'Usage: %s [--sigkill] [--image IMAGE | IMAGE]\n' "${0##*/}"
    printf 'Without IMAGE, build from demo-app. Use --sigkill for the exit-137 negative control.\n'
}

image=
mode=oom
while (($#)); do
    case $1 in
        --help|-h) usage; exit 0 ;;
        --sigkill) mode=sigkill; shift ;;
        --image)
            [[ $# -ge 2 && -n $2 && -z $image ]] || { usage >&2; exit 2; }
            image=$2
            shift 2
            ;;
        -*|'') usage >&2; exit 2 ;;
        *)
            [[ -z $image ]] || { usage >&2; exit 2; }
            image=$1
            shift
            ;;
    esac
done
if [[ -n $image && ! $image =~ ^[[:alnum:]][[:alnum:]._/:\@-]*$ ]]; then
    printf 'Invalid Docker image reference: %s\n' "$image" >&2
    exit 2
fi
for tool in docker jq curl python3 timeout stat mktemp date; do
    command -v "$tool" >/dev/null || { printf 'Required command unavailable: %s\n' "$tool" >&2; exit 1; }
done

app_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
evidence=$(mktemp -d "${TMPDIR:-/tmp}/deploypulse-oom.XXXXXXXXXXXX")
run_id=${evidence##*.}
label="deploypulse.probe_run=$run_id"
cid=
events_pid=
sampler_pid=
create_attempted=false
container_owned=false
failure_reason=
printf 'Evidence directory: %s\n' "$evidence"

fail() {
    failure_reason=$*
    printf '%s\n' "$failure_reason" >&2
    exit 1
}

engine() {
    local limit=$1
    shift
    timeout --kill-after=1s "$limit" env -u DOCKER_HOST -u DOCKER_CONTEXT docker --host "$endpoint" "$@"
}

capture() {
    local artifact=$1 status
    shift
    if "$@" >"$evidence/$artifact" 2>"$evidence/$artifact.stderr"; then
        return 0
    else
        status=$?
        printf 'unavailable: command exited %s; see %s.stderr\n' "$status" "$artifact" \
            >"$evidence/$artifact.unavailable"
        return "$status"
    fi
}

stop_observers() {
    local sampler_status events_status
    if [[ -n $sampler_pid ]]; then
        if kill -0 "$sampler_pid" 2>/dev/null; then
            kill -TERM "$sampler_pid" 2>/dev/null || :
        fi
        sampler_status=0
        wait "$sampler_pid" || sampler_status=$?
        sampler_pid=
        printf '%s\n' "$sampler_status" >"$evidence/sampler.exit"
    fi
    if [[ -n $events_pid ]]; then
        if kill -0 "$events_pid" 2>/dev/null; then
            kill -TERM "$events_pid" 2>/dev/null || :
        fi
        events_status=0
        wait "$events_pid" || events_status=$?
        events_pid=
        printf '%s\n' "$events_status" >"$evidence/events.exit"
    fi
}

finish() {
    local status=$? candidate lookup
    trap - EXIT
    trap '' INT TERM
    set +e
    stop_observers
    if [[ -z $cid && $create_attempted == true ]]; then
        for attempt in 1 2 3 4 5; do
            lookup=$(engine 5s container ls -aq --no-trunc \
                --filter "label=$label" \
                --filter "name=^/deploypulse-oom-$run_id$" 2>"$evidence/create-lookup.stderr")
            if [[ -n $lookup ]]; then
                printf '%s\n' "$lookup" >"$evidence/create-lookup.txt"
                mapfile -t candidates < <(printf '%s\n' "$lookup" | sed '/^$/d')
                if ((${#candidates[@]} == 1)) && [[ ${candidates[0]} =~ ^[0-9a-f]{64}$ ]]; then
                    candidate=${candidates[0]}
                    if engine 5s container inspect "$candidate" >"$evidence/create-lookup-inspect.json" 2>"$evidence/create-lookup-inspect.stderr" &&
                        jq -e --arg id "$candidate" --arg run "$run_id" --arg image "$image_id" '
                            .[0] | .Id == $id and
                            .Config.Labels["deploypulse.probe_run"] == $run and
                            .Config.Image == $image
                        ' "$evidence/create-lookup-inspect.json" >/dev/null; then
                        cid=$candidate
                        container_owned=true
                    fi
                fi
                break
            fi
            sleep 0.2
        done
    fi
    if [[ -n $cid && ! -e $evidence/inspect.json ]]; then
        if engine 5s container inspect "$cid" >"$evidence/inspect.json.tmp" 2>"$evidence/inspect.json.stderr" &&
            jq -e --arg id "$cid" '.[0].Id == $id' "$evidence/inspect.json.tmp" >/dev/null; then
            mv "$evidence/inspect.json.tmp" "$evidence/inspect.json"
        else
            rm -f "$evidence/inspect.json.tmp"
            printf 'unavailable: Docker Inspect failed or returned the wrong container\n' >"$evidence/inspect.unavailable"
        fi
    fi
    if [[ -n $cid && ! -e $evidence/container.log ]]; then
        if engine 5s container logs --tail 200 "$cid" >"$evidence/container.log.tmp" 2>"$evidence/container.log.stderr"; then
            mv "$evidence/container.log.tmp" "$evidence/container.log"
        else
            rm -f "$evidence/container.log.tmp"
            printf 'unavailable: Docker logs failed; see container.log\n' >"$evidence/container.log.unavailable"
        fi
    fi
    if jq -n --arg mode "$mode" --arg id "$cid" --arg reason "$failure_reason" \
        --argjson exit "$status" --arg frozen_at "$(date -u +%FT%TZ)" \
        '{mode: $mode, container_id: $id, exit: $exit, reason: $reason, frozen_at: $frozen_at}' \
        >"$evidence/result.json.tmp" &&
        mv "$evidence/result.json.tmp" "$evidence/result.json"; then
        :
    else
        rm -f "$evidence/result.json.tmp"
        printf 'Could not freeze evidence; container retained: %s\n' "$cid" >&2
        exit 1
    fi
    if [[ -n $cid && $container_owned == true &&
        -s $evidence/inspect.json && -e $evidence/container.log &&
        ! -e $evidence/container.log.unavailable &&
        -s $evidence/events.jsonl && -s $evidence/result.json &&
        -s $evidence/cgroup-deltas.json ]]; then
        if ! capture cleanup.txt engine 8s container rm -f "$cid"; then
            printf 'Container cleanup failed for %s; see %s/cleanup.txt.stderr\n' "$cid" "$evidence" >&2
            status=1
        fi
    elif [[ -n $cid ]]; then
        printf 'Evidence incomplete or container ownership unverified; retaining container %s\n' "$cid" >&2
        status=1
    fi
    if ((status == 0)); then
        printf '%s probe passed for %s\n' "$mode" "$cid"
    fi
    exit "$status"
}

event_seen() {
    jq -se --arg id "$cid" --arg action "$1" \
        'any(.[]; .Type == "container" and .Actor.ID == $id and .Action == $action)' \
        "$evidence/events.jsonl" >/dev/null 2>&1
}

await_event() {
    local action=$1 deadline=$((SECONDS + 5))
    until event_seen "$action"; do
        [[ $SECONDS -lt $deadline ]] && kill -0 "$events_pid" 2>/dev/null ||
            fail "Docker event unavailable: $action for $cid"
        sleep 0.05
    done
}

trap finish EXIT
trap 'failure_reason="interrupted"; exit 130' INT
trap 'failure_reason="terminated"; exit 143' TERM
[[ $(stat -fc %T /sys/fs/cgroup) == cgroup2fs ]] || fail 'Host cgroup v2 mount unavailable'
if [[ -n ${DOCKER_HOST:-} && -z ${DOCKER_CONTEXT:-} ]]; then
    endpoint=$DOCKER_HOST
else
    endpoint=$(timeout --kill-after=1s 5s docker context inspect --format '{{.Endpoints.docker.Host}}') ||
        fail 'Could not resolve the current Docker endpoint'
fi
[[ $endpoint == unix:///* && -S ${endpoint#unix://} ]] || fail 'A local Docker Unix socket is required'
capture engine.txt engine 8s info --format '{{.OSType}} {{.CgroupVersion}}' ||
    fail 'Could not inspect the Docker engine'
[[ $(<"$evidence/engine.txt") == 'linux 2' ]] || fail 'Docker Engine must use Linux cgroup v2'

if [[ -z $image ]]; then
    image="deploypulse/demo-app:oom-probe-$run_id"
    capture build.log engine 120s build --tag "$image" "$app_dir" || fail 'Docker build failed'
fi
capture image.json engine 8s image inspect "$image" || fail "Local image unavailable: $image"
image_id=$(jq -er '.[0].Id | select(test("^sha256:[0-9a-f]{64}$"))' "$evidence/image.json") ||
    fail 'Could not resolve the local image ID'

fault_mode=$mode
[[ $mode != sigkill ]] || fault_mode=none
create_attempted=true
capture create.txt engine 8s container create --pull=never --name "deploypulse-oom-$run_id" \
    --label "$label" --memory 32m --memory-swap 32m --publish 127.0.0.1::8080/tcp \
    --env "FAULT_MODE=$fault_mode" "$image_id" || fail 'Docker create failed'
candidate=$(<"$evidence/create.txt")
[[ $candidate =~ ^[0-9a-f]{64}$ ]] || fail 'Docker create did not return a full container ID'
cid=$candidate
container_owned=true
capture inspect-created.json engine 8s container inspect "$cid" || fail 'Created container Inspect failed'
jq -e --arg id "$cid" --arg run "$run_id" '
    .[0] | .Id == $id and .Config.Labels["deploypulse.probe_run"] == $run
    and .HostConfig.Memory == 33554432 and .HostConfig.MemorySwap == 33554432
    and .HostConfig.AutoRemove == false and .State.Status == "created"
' "$evidence/inspect-created.json" >/dev/null || fail 'Created container configuration failed validation'
created=$(jq -er '.[0].Created | select(type == "string" and length > 0)' "$evidence/inspect-created.json") ||
    fail 'Container creation timestamp unavailable'

timeout --kill-after=1s 60s env -u DOCKER_HOST -u DOCKER_CONTEXT docker --host "$endpoint" \
    events --since "$created" --filter "container=$cid" --filter type=container \
    --filter event=create --filter event=oom --filter event=die --format '{{json .}}' \
    >"$evidence/events.jsonl" 2>"$evidence/events.stderr" &
events_pid=$!
await_event create
capture start.txt engine 8s container start "$cid" || fail 'Docker start failed'
capture inspect-running.json engine 8s container inspect "$cid" || fail 'Running container Inspect failed'
pid=$(jq -er --arg id "$cid" '.[0] | select(.Id == $id and .State.Running) | .State.Pid | select(. > 0)' \
    "$evidence/inspect-running.json") || fail 'Host PID unavailable'
port=$(jq -er '
    .[0].NetworkSettings.Ports["8080/tcp"] | select(length == 1) | .[0]
    | select(.HostIp == "127.0.0.1") | .HostPort
    | select(test("^[0-9]{1,5}$") and (tonumber > 0 and tonumber <= 65535))
' "$evidence/inspect-running.json") || fail 'Expected one Docker-assigned IPv4 loopback port'

url="http://127.0.0.1:$port"
deadline=$((SECONDS + 6))
until curl --silent --show-error --fail --noproxy '*' --max-time 1 \
    "$url/healthz" >"$evidence/health.json" 2>"$evidence/health.stderr" &&
    jq -e --arg mode "$fault_mode" '.fault_mode == $mode' "$evidence/health.json" >/dev/null; do
    ((SECONDS < deadline)) || fail 'Loopback health check failed'
    sleep 0.05
done

timeout --kill-after=1s 40s python3 "$app_dir/sample_cgroup.py" "$pid" "$cid" "$evidence" \
    >"$evidence/sampler.stdout" 2>"$evidence/sampler.stderr" &
sampler_pid=$!
deadline=$((SECONDS + 5))
until [[ -s $evidence/cgroup-before.json ]]; do
    [[ $SECONDS -lt $deadline ]] && kill -0 "$sampler_pid" 2>/dev/null ||
        fail 'cgroup baseline unavailable; see sampler.stderr'
    sleep 0.05
done
jq -e '.status == "available"' "$evidence/cgroup-before.json" >/dev/null ||
    fail 'cgroup limits or counters could not be verified; see cgroup-before.json'
kill -0 "$sampler_pid" 2>/dev/null || fail 'cgroup sampler stopped before the trigger'
kill -0 "$events_pid" 2>/dev/null || fail 'Docker event subscription stopped before the trigger'

if [[ $mode == oom ]]; then
    capture trigger.txt curl --silent --show-error --noproxy '*' --max-time 8 "$url/api/ping" || :
else
    capture trigger.txt engine 8s container kill --signal KILL "$cid" || fail 'SIGKILL request failed'
fi
capture wait.txt engine 10s container wait "$cid" || fail 'Docker wait failed'
await_event die
if [[ $mode == oom ]]; then
    await_event oom
fi
stop_observers
if engine 8s container inspect "$cid" >"$evidence/inspect.json.tmp" 2>"$evidence/inspect.json.stderr" &&
    jq -e --arg id "$cid" '.[0].Id == $id' "$evidence/inspect.json.tmp" >/dev/null; then
    mv "$evidence/inspect.json.tmp" "$evidence/inspect.json"
else
    rm -f "$evidence/inspect.json.tmp"
    fail 'Final container Inspect failed'
fi
if engine 8s container logs --tail 200 "$cid" >"$evidence/container.log.tmp" 2>"$evidence/container.log.stderr"; then
    mv "$evidence/container.log.tmp" "$evidence/container.log"
else
    rm -f "$evidence/container.log.tmp"
    printf 'unavailable: Docker logs failed; see container.log.unavailable\n' \
        >"$evidence/container.log.unavailable"
    fail 'Container logs capture failed'
fi

[[ $(<"$evidence/wait.txt") == 137 ]] || fail 'Expected Docker wait exit code 137'
oom_killed=false
[[ $mode != oom ]] || oom_killed=true
jq -e --arg id "$cid" --argjson oom "$oom_killed" '
    .[0] | .Id == $id and .State.Status == "exited" and .State.ExitCode == 137
    and .State.OOMKilled == $oom
' "$evidence/inspect.json" >/dev/null || fail "Expected Inspect exit code 137 and OOMKilled=$oom_killed"
jq -se --arg id "$cid" --argjson oom "$oom_killed" '
    [.[] | select(.Type == "container" and .Actor.ID == $id)]
    | any(.[]; .Action == "die" and .Actor.Attributes.exitCode == "137")
    and (any(.[]; .Action == "oom") == $oom)
' "$evidence/events.jsonl" >/dev/null || fail 'Docker oom/die events failed validation'
jq -e --argjson oom "$oom_killed" '
    [.["memory.events"], .["memory.events.local"]]
    | all(.[]; .observed_peak.status == "available" and
        (if $oom then .observed_peak.oom_kill_delta > 0 else .observed_peak.oom_kill_delta == 0 end))
' "$evidence/cgroup-deltas.json" >/dev/null || fail 'cgroup oom_kill deltas failed validation'
printf '%s\n' "$mode validation passed; terminal cgroup values may be unavailable after cgroup cleanup" \
    >"$evidence/cgroup-validation.txt"
