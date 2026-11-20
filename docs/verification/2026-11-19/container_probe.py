"""Disposable environment host check; this is not the DeployPulse engine."""
import datetime
import json
import pathlib
import subprocess
import time
import uuid

BASE = pathlib.Path(__file__).parent
DOCKER = ["docker", "--host", "unix:///var/run/docker.sock"]
result = {"checked_at": datetime.datetime.now(datetime.timezone(datetime.timedelta(hours=8))).isoformat(), "commands": []}
owned = []


def docker(*args, timeout=30):
    p = subprocess.run(DOCKER + list(args), capture_output=True, text=True, timeout=timeout)
    result["commands"].append({"args": list(args), "exit_code": p.returncode, "stdout": p.stdout, "stderr": p.stderr})
    if p.returncode:
        raise RuntimeError(p.stderr)
    return p.stdout.strip()


try:
    name = "deploypulse-p0-" + uuid.uuid4().hex[:10]
    output = docker("run", "--rm", "--name", name + "-smoke", "--network", "none", "--memory", "32m", "--memory-swap", "32m", "--pids-limit", "32", "--cpus", "0.5", "--cap-drop", "ALL", "--read-only", "busybox:1.37.0", "sh", "-c", "echo DEPLOYPULSE_P0_OK; cat /sys/fs/cgroup/memory.max; cat /sys/fs/cgroup/memory.swap.max")
    result["smoke_pass"] = output.splitlines() == ["DEPLOYPULSE_P0_OK", "33554432", "0"]
    assert result["smoke_pass"], output
    cid = docker("create", "--name", name + "-oom", "--label", "deploypulse.purpose=p0-preflight", "--network", "none", "--memory", "32m", "--memory-swap", "32m", "--pids-limit", "32", "--cpus", "0.5", "--cap-drop", "ALL", "--read-only", "busybox:1.37.0", "sh", "-c", "sleep 3; exec awk 'BEGIN { s=sprintf(\"%65536s\", \"\"); for(i=0;i<4096;i++) a[i]=s i; print \"unexpected survival\"; exit 1 }'")
    owned.append(cid)
    docker("start", cid)
    info = json.loads(docker("inspect", cid))[0]
    pid = info["State"]["Pid"]
    result["limits"] = {k: info["HostConfig"][k] for k in ["Memory", "MemorySwap", "PidsLimit", "NanoCpus"]}
    result["proc_access"] = {}
    for part in ["status", "fd", "net/tcp", "cgroup"]:
        path = pathlib.Path(f"/proc/{pid}/{part}")
        try:
            value = str(len(list(path.iterdir()))) if part == "fd" else path.read_text()
            result["proc_access"][part] = {"readable": True}
            if part == "cgroup":
                result["proc_access"][part]["value"] = value
        except OSError as e:
            result["proc_access"][part] = {"readable": False, "error": str(e)}
    cg = None
    try:
        rel = pathlib.Path(f"/proc/{pid}/cgroup").read_text().strip().split("0::", 1)[1]
        cg = pathlib.Path("/sys/fs/cgroup") / rel.lstrip("/")
        result["cgroup_path"] = str(cg)
        result["cgroup_before"] = {k: (cg / k).read_text().strip() for k in ["memory.max", "memory.swap.max", "memory.current", "memory.events", "memory.events.local"]}
    except OSError as e:
        result["host_proc_observation_blocked"] = str(e)
        result["container_cgroup_before"] = docker("exec", cid, "sh", "-c", "for f in memory.max memory.swap.max memory.current memory.events memory.events.local; do echo $f; cat /sys/fs/cgroup/$f; done")
    result["memory_samples"] = []
    deadline = time.monotonic() + 20
    while cg is not None and time.monotonic() < deadline:
        try:
            result["memory_samples"].append({"at": time.time(), "current": int((cg / "memory.current").read_text()), "events": (cg / "memory.events").read_text().strip()})
        except FileNotFoundError:
            break
        time.sleep(0.05)
    docker("wait", cid, timeout=25)
    final = json.loads(docker("inspect", cid))[0]
    result["final_state"] = final["State"]
    result["oom_limit_pass"] = final["State"]["OOMKilled"] and final["State"]["ExitCode"] == 137
    assert result["oom_limit_pass"], final["State"]
finally:
    for cid in owned:
        docker("rm", "-f", cid)
    remaining = docker("ps", "-aq", "--filter", "label=deploypulse.purpose=p0-preflight")
    result["cleanup_pass"] = not remaining
    (BASE / "container-probe.json").write_text(json.dumps(result, ensure_ascii=False, indent=2) + "\n")
    print(json.dumps({k: result[k] for k in ["smoke_pass", "oom_limit_pass", "cleanup_pass", "limits", "proc_access", "cgroup_path", "final_state"] if k in result}, ensure_ascii=False, indent=2))
