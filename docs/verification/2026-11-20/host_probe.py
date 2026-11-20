"""One-shot environment host preflight only; Docker CLI here is not production code.

Run as the intended host user. Use --container-user 0:0 to measure root-container
permissions and --container-user 1000:1000 for the UID-aligned comparison.
No installation, global permission changes, persistent service or image build.
"""
import argparse
import datetime
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import time
import uuid

parser = argparse.ArgumentParser()
parser.add_argument('--output', type=Path, required=True)
parser.add_argument('--container-user', default='0:0')
args = parser.parse_args()
if args.output.exists():
    parser.error('refusing to overwrite evidence')
args.output.parent.mkdir(parents=True, exist_ok=True)
D = ['docker', '--host', 'unix:///var/run/docker.sock']
run_id = uuid.uuid4().hex[:12]
result = {
    'schema': 'deploypulse-p0-host-probe-v1',
    'checked_at': datetime.datetime.now(datetime.timezone(datetime.timedelta(hours=8))).isoformat(),
    'run_id': run_id,
    'probe_sha256': hashlib.sha256(Path(__file__).read_bytes()).hexdigest(),
    'container_user': args.container_user,
    'commands': [], 'memory_samples': [],
    'scope': 'P0 host permissions, cgroup and real OOM only; no production SDK or P5 acceptance',
}
owned = []
events = None

def read(path, directory=False):
    try:
        p = Path(path)
        value = sorted(x.name for x in p.iterdir()) if directory else p.read_text()
        return {'status': 'available', 'value': value}
    except OSError as exc:
        return {'status': 'unavailable', 'errno': exc.errno, 'error': str(exc)}

def cmd(argv, timeout=30, check=True):
    try:
        p = subprocess.run(argv, capture_output=True, text=True, timeout=timeout)
        rec = {'argv': argv, 'exit_code': p.returncode, 'stdout': p.stdout, 'stderr': p.stderr}
    except (OSError, subprocess.TimeoutExpired) as exc:
        rec = {'argv': argv, 'status': 'unavailable', 'error': str(exc)}
        result['commands'].append(rec)
        if check:
            raise
        return None
    result['commands'].append(rec)
    if check and p.returncode:
        raise RuntimeError(f'{argv}: {p.stderr}')
    return p.stdout.strip() if p.returncode == 0 else None

def docker(*argv, **kw):
    return cmd(D + list(argv), **kw)

def proc_snapshot(pid):
    return {part: read(f'/proc/{pid}/{part}', part == 'fd') for part in ('status', 'fd', 'net/tcp', 'cgroup')}

def counters(rec):
    if rec.get('status') != 'available':
        return None
    return {k: int(v) for k, v in (line.split() for line in rec['value'].splitlines())}

try:
    result['observer'] = {'uid': os.getuid(), 'gid': os.getgid(), 'groups': os.getgroups(),
                          'pid_namespace': os.readlink('/proc/self/ns/pid'),
                          'status': read('/proc/self/status'),
                          'proc_mounts': [x for x in Path('/proc/mounts').read_text().splitlines() if ' /proc ' in x],
                          'ptrace_scope': read('/proc/sys/kernel/yama/ptrace_scope')}
    versions = [['go', 'version'], ['git', '--version'], ['make', '--version'],
                ['python3', '--version'], ['curl', '--version'], ['jq', '--version'],
                ['ss', '--version'], ['lsof', '-v'], ['strace', '-V'],
                ['tcpdump', '--version'], ['journalctl', '--version'],
                ['uname', '-r'], ['stat', '-fc', '%T', '/sys/fs/cgroup'],
                D + ['version', '--format', '{{json .Server}}'],
                D + ['compose', 'version'],
                D + ['info', '--format', '{{json .}}']]
    result['tool_paths'] = {v[0]: shutil.which(v[0]) for v in versions}
    for version in versions:
        cmd(version, check=False)
    image = 'busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec'
    result['image'] = json.loads(docker('image', 'inspect', image))[0]
    common = ['--label', 'deploypulse.purpose=p0-preflight', '--label', f'deploypulse.probe_run={run_id}',
              '--network', 'none', '--memory', '32m', '--memory-swap', '32m', '--cpus', '0.5',
              '--pids-limit', '32', '--cap-drop', 'ALL', '--read-only', '--user', args.container_user]
    smoke_id = docker('create', '--name', f'deploypulse-p0-{run_id}-smoke', *common, image,
                      'sh', '-c', 'echo DEPLOYPULSE_P0_OK; cat /sys/fs/cgroup/memory.max; cat /sys/fs/cgroup/memory.swap.max')
    owned.append(smoke_id)
    docker('start', smoke_id)
    docker('wait', smoke_id)
    result['smoke_output'] = docker('logs', smoke_id)
    result['smoke_state'] = json.loads(docker('inspect', smoke_id))[0]['State']
    result['smoke_pass'] = result['smoke_output'].splitlines() == ['DEPLOYPULSE_P0_OK', '33554432', '0'] and result['smoke_state']['ExitCode'] == 0
    # Keep the empty shell for 2 seconds after its allocation child is OOM-killed.
    # This makes post-OOM cgroup counters readable before Docker removes the cgroup.
    payload = 'sleep 3; awk \'BEGIN { s=sprintf("%65536s", ""); for(i=0;i<4096;i++) a[i]=s i; print "unexpected survival"; exit 1 }\'; rc=$?; echo "allocation_exit=$rc"; sleep 2; exit "$rc"'
    cid = docker('create', '--name', f'deploypulse-p0-{run_id}-oom', *common, image, 'sh', '-c', payload)
    owned.append(cid)
    # Subscribe before start; --since also closes the process startup race.
    event_args = D + ['events', '--since', str(int(time.time()) - 1), '--filter', f'container={cid}', '--format', '{{json .}}']
    events = subprocess.Popen(event_args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    result['events_command'] = event_args
    docker('start', cid)
    initial = json.loads(docker('inspect', cid))[0]
    result['initial_inspect'] = initial
    pid = initial['State']['Pid']
    result['proc_before'] = proc_snapshot(pid)
    cgroup = None
    if result['proc_before']['cgroup']['status'] == 'available':
        rel = next(line[3:] for line in result['proc_before']['cgroup']['value'].splitlines() if line.startswith('0::'))
        cgroup = Path('/sys/fs/cgroup') / rel.lstrip('/')
        result['cgroup_path'] = str(cgroup)
        result['cgroup_before'] = {part: read(cgroup / part) for part in ('memory.current', 'memory.max', 'memory.swap.max', 'memory.events', 'memory.events.local')}
    before = {part: counters(result.get('cgroup_before', {}).get(part, {})) for part in ('memory.events', 'memory.events.local')}
    deadline = time.monotonic() + 12
    while time.monotonic() < deadline and cgroup is not None:
        frame = {'at_ns': time.time_ns(), 'monotonic_ns': time.monotonic_ns()}
        frame.update({part: read(cgroup / part) for part in ('memory.current', 'memory.events', 'memory.events.local')})
        result['memory_samples'].append(frame)
        if frame['memory.current']['status'] == 'unavailable':
            break
        local = counters(frame['memory.events.local'])
        if local and local.get('oom_kill', 0) > 0 and 'proc_after_oom' not in result:
            result['proc_after_oom'] = proc_snapshot(pid)
            result['inspect_after_oom'] = json.loads(docker('inspect', cid))[0]
        time.sleep(0.01)
    result['wait_exit'] = docker('wait', cid, timeout=20)
    result['final_inspect'] = json.loads(docker('inspect', cid))[0]
    result['logs'] = docker('logs', cid)
    result['proc_after_exit'] = proc_snapshot(pid)
    result['counter_deltas'] = {}
    for part in ('memory.events', 'memory.events.local'):
        rows = [counters(frame[part]) for frame in result['memory_samples'] if counters(frame[part]) is not None]
        if before[part] is None or not rows:
            result['counter_deltas'][part] = {'status': 'unavailable'}
        else:
            peak = {k: max(row.get(k, 0) for row in rows) for k in before[part]}
            result['counter_deltas'][part] = {'status': 'available', 'before': before[part], 'peak': peak, 'delta': {k: peak[k] - before[part][k] for k in peak}}
    state = result['final_inspect']['State']
    result['oom_pass'] = state['OOMKilled'] and state['ExitCode'] == 137
    result['cgroup_pass'] = bool(result['memory_samples']) and all(result['counter_deltas'][part].get('delta', {}).get('oom_kill', 0) >= 1 for part in ('memory.events', 'memory.events.local'))
    result['proc_before_all_readable'] = all(v['status'] == 'available' for v in result['proc_before'].values())
except Exception as exc:
    result['fatal_error'] = f'{type(exc).__name__}: {exc}'
finally:
    if events is not None:
        events.terminate()
        try:
            stdout, stderr = events.communicate(timeout=5)
        except subprocess.TimeoutExpired:
            events.kill()
            stdout, stderr = events.communicate()
        result['docker_events_raw'] = stdout
        result['docker_events_stderr'] = stderr
        result['docker_events'] = [json.loads(line) for line in stdout.splitlines() if line.strip()]
    # Freeze Inspect, Logs and snapshots above before any container deletion.
    result['evidence_frozen_at'] = datetime.datetime.now(datetime.timezone.utc).isoformat()
    result['cleanup'] = []
    for container in owned:
        output = docker('rm', '-f', container, check=False)
        result['cleanup'].append({'id': container, 'removed': output == container})
    remaining = docker('ps', '-aq', '--filter', f'label=deploypulse.probe_run={run_id}', check=False)
    result['cleanup_pass'] = remaining == '' and all(x['removed'] for x in result['cleanup'])
    result['finished_at'] = datetime.datetime.now(datetime.timezone(datetime.timedelta(hours=8))).isoformat()
    with args.output.open('x') as f:
        json.dump(result, f, ensure_ascii=False, indent=2)
        f.write('\n')
    print(json.dumps({'output': str(args.output), **{k: result.get(k) for k in ('container_user', 'smoke_pass', 'oom_pass', 'cgroup_pass', 'proc_before_all_readable', 'cleanup_pass', 'fatal_error')}, 'samples': len(result['memory_samples']), 'proc_before': {k: {'status':v['status'], 'errno':v.get('errno')} for k,v in result.get('proc_before',{}).items()}, 'counter_deltas': result.get('counter_deltas')}, ensure_ascii=False, indent=2))
raise SystemExit(0 if result.get('smoke_pass') and result.get('oom_pass') and result.get('cgroup_pass') and result.get('cleanup_pass') and 'fatal_error' not in result else 1)
