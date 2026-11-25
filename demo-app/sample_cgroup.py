import json
import os
import re
import select
import signal
import sys
import time
from contextlib import ExitStack
from pathlib import Path


EVENTS = ("memory.events", "memory.events.local")
FIELDS = (*EVENTS, "memory.current", "memory.max", "memory.swap.max")


def unavailable(error):
    return {"status": "unavailable", "reason": str(error)}


def write_json(path, value):
    pending = path.with_suffix(".tmp")
    pending.write_text(json.dumps(value, indent=2) + "\n", encoding="utf-8")
    publish(pending, path)


def publish(pending, path):
    with pending.open("rb") as data:
        os.fsync(data.fileno())
    pending.replace(path)
    directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(directory)
    finally:
        os.close(directory)


def cgroup_for(pid, container_id):
    membership = Path(f"/proc/{pid}/cgroup").read_text(encoding="ascii")
    paths = [line[3:] for line in membership.splitlines() if line.startswith("0::/")]
    if len(paths) != 1:
        raise ValueError(f"cannot identify unified cgroup for PID {pid}: {membership!r}")
    relative = Path(paths[0])
    if relative.name not in (container_id, f"docker-{container_id}.scope"):
        raise ValueError(f"PID {pid} cgroup does not match {container_id}: {relative}")
    if ".." in relative.parts:
        raise ValueError(f"invalid cgroup path: {relative}")
    return Path("/sys/fs/cgroup") / relative.relative_to("/"), membership


def read_frame(handles):
    values = {}
    frame = {"at_ns": time.time_ns(), "monotonic_ns": time.monotonic_ns(), "files": values}
    for name, handle in handles.items():
        if isinstance(handle, OSError):
            values[name] = unavailable(handle)
            continue
        try:
            handle.seek(0)
            raw = handle.read().decode("ascii")
            if name in EVENTS:
                counters = dict(line.split() for line in raw.splitlines())
                values[name] = {
                    "status": "available", "raw": raw, "oom_kill": int(counters["oom_kill"]),
                }
            else:
                values[name] = {"status": "available", "value": raw.strip()}
        except (OSError, ValueError, KeyError) as error:
            values[name] = unavailable(f"{name}: {error}")
    return frame


def counter_summary(initial, frames, name):
    readable = [frame for frame in frames if frame["files"][name]["status"] == "available"]
    if initial["status"] == "available" and readable:
        peak = max(frame["files"][name]["oom_kill"] for frame in readable)
        observed = {
            "status": "available", "before": initial["oom_kill"], "peak": peak,
            "oom_kill_delta": peak - initial["oom_kill"], "readable_samples": len(readable),
            "last_readable_at_ns": readable[-1]["at_ns"],
        }
    else:
        observed = unavailable(initial.get("reason", "no readable sample after baseline"))

    if not frames:
        terminal = unavailable(initial.get("reason", "no terminal sample"))
    else:
        last = frames[-1]
        measurement = last["files"][name]
        if measurement["status"] == "unavailable":
            terminal = unavailable(measurement["reason"])
        elif not last["after_docker_wait"]:
            terminal = unavailable("last readable sample preceded Docker wait evidence")
        else:
            terminal = {"status": "available", "oom_kill": measurement["oom_kill"]}
        terminal.update(
            at_ns=last["at_ns"],
            coverage="after_docker_wait" if last["after_docker_wait"] else "before_docker_wait",
        )
    return {"observed_peak": observed, "terminal": terminal}


def sample(pid, container_id, output):
    stopped = False

    def stop(_signal, _frame):
        nonlocal stopped
        stopped = True

    signal.signal(signal.SIGTERM, stop)
    before_path = output / "cgroup-before.json"
    delta_path = output / "cgroup-deltas.json"
    baseline = {"status": "unavailable", "pid": pid, "container_id": container_id}
    try:
        path, membership = cgroup_for(pid, container_id)
    except (OSError, ValueError) as error:
        baseline.update(unavailable(error))
        write_json(before_path, baseline)
        write_json(delta_path, {
            "frame_count": 0, **{name: counter_summary(unavailable(error), [], name) for name in EVENTS},
        })
        return 1

    samples = []
    with ExitStack() as stack:
        handles = {}
        poller = select.poll()
        for name in FIELDS:
            try:
                handle = stack.enter_context((path / name).open("rb", buffering=0))
                handles[name] = handle
                if name in EVENTS:
                    poller.register(handle.fileno(), select.POLLPRI)
            except OSError as error:
                handles[name] = error
        before = read_frame(handles)
        baseline.update(path=str(path), proc_cgroup=membership, frame=before)
        files = before["files"]
        missing = [name for name in FIELDS if files[name]["status"] != "available"]
        if missing:
            baseline.update(unavailable(f"unreadable cgroup fields: {', '.join(missing)}"))
        elif (files["memory.max"]["value"], files["memory.swap.max"]["value"]) != (
            "33554432", "0",
        ):
            baseline["status"] = "mismatch"
            baseline["reason"] = "expected memory.max=33554432 and memory.swap.max=0"
        else:
            baseline["status"] = "available"

        if baseline["status"] == "available":
            deadline = time.monotonic() + 35
            wait_evidence = output / "wait.txt"
            pending = output / "cgroup-samples.jsonl.partial"
            with pending.open("w", encoding="utf-8") as frames:
                write_json(before_path, baseline)
                while True:
                    poller.poll(1)
                    after_docker_wait = wait_evidence.is_file()
                    frame = read_frame(handles)
                    frame["after_docker_wait"] = after_docker_wait
                    frames.write(json.dumps(frame, separators=(",", ":")) + "\n")
                    samples.append(frame)
                    if (
                        stopped or time.monotonic() >= deadline
                        or all(frame["files"][name]["status"] == "unavailable" for name in EVENTS)
                    ):
                        break
            publish(pending, output / "cgroup-samples.jsonl")
        else:
            write_json(before_path, baseline)

    deltas = {name: counter_summary(files[name], samples, name) for name in EVENTS}
    deltas["frame_count"] = len(samples)
    write_json(delta_path, deltas)
    return int(baseline["status"] != "available")


if __name__ == "__main__":
    pid, container_id, output = sys.argv[1:]
    if not re.fullmatch(r"[1-9][0-9]*", pid) or not re.fullmatch(r"[0-9a-f]{64}", container_id):
        raise SystemExit("expected a positive host PID and full Docker container ID")
    raise SystemExit(sample(pid, container_id, Path(output)))
