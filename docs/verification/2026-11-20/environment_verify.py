import datetime, hashlib, json, os
from pathlib import Path
import subprocess
root=Path('/home/mio/dev/repos/playground/CICD/DeployPulse')
out=root/'docs/verification/2026-11-20/environment-final.json'
assert not out.exists(), 'Evidence is append-only'
docker=['docker','--host','unix:///var/run/docker.sock']
args=[['go','version'],['git','--version'],['make','--version'],['python3','--version'],['curl','--version'],['jq','--version'],['ss','--version'],['lsof','-v'],['strace','-V'],['tcpdump','--version'],['journalctl','--version'],['uname','-r'],['stat','-fc','%T','/sys/fs/cgroup'],['pacman','-Q','strace','tcpdump'],docker+['version','--format','{{json .Server}}'],docker+['compose','version'],docker+['info','--format','{{json .}}'],docker+['ps','-aq','--filter','label=deploypulse.purpose=p0-preflight']]
r={'checked_at':datetime.datetime.now(datetime.timezone(datetime.timedelta(hours=8))).isoformat(),'uid':os.getuid(),'gid':os.getgid(),'pid_namespace':os.readlink('/proc/self/ns/pid'),'commands':[]}
for a in args:
 p=subprocess.run(a,text=True,capture_output=True,timeout=30)
 r['commands'].append({'argv':a,'exit_code':p.returncode,'stdout':p.stdout,'stderr':p.stderr})
r['tool_commands_pass']=all(x['exit_code']==0 for x in r['commands'])
r['cleanup_pass']=r['commands'][-1]['exit_code']==0 and not r['commands'][-1]['stdout'].strip()
r['probe_checks']=[]
for name,readable in [('host-root-container.json',False),('host-uid-aligned-container.json',True)]:
 p=root/'docs/verification/2026-11-20'/name
 d=json.loads(p.read_text());s=d['observer']['status']['value']
 checks={'smoke':d['smoke_pass'],'oom':d['oom_pass'],'cgroup':d['cgroup_pass'],'cleanup':d['cleanup_pass'],'samples_nonempty':len(d['memory_samples'])>0,'observer_uid_1000':d['observer']['uid']==1000,'observer_no_effective_caps':'CapEff:\t0000000000000000' in s,'proc_matrix':d['proc_before_all_readable']==readable,'oom_event':any(x.get('Action')=='oom' for x in d['docker_events']),'die_event':any(x.get('Action')=='die' for x in d['docker_events']),'source_digest':d['probe_sha256']==hashlib.sha256((p.parent/'host_probe.py').read_bytes()).hexdigest()}
 r['probe_checks'].append({'file':str(p.relative_to(root)),'sha256':hashlib.sha256(p.read_bytes()).hexdigest(),'checks':checks})
r['runtime_baseline']={'host_uid':1000,'effective_capabilities':'none','docker_access':'existing local Unix socket access','root_container_fd':'unavailable(EACCES), per ADR-013','uid_aligned_container_proc':'status/fd/net/tcp/cgroup readable in tested fixture','unverified':'additional capabilities, nsenter, arbitrary root FD, instantaneous PID1 OOM final-frame capture'}
r['p0_gate_pass']=r['tool_commands_pass'] and r['cleanup_pass'] and all(all(p['checks'].values()) for p in r['probe_checks'])
with out.open('x') as f:json.dump(r,f,ensure_ascii=False,indent=2);f.write('\n')
print(json.dumps({'output':str(out),'tool_commands_pass':r['tool_commands_pass'],'cleanup_pass':r['cleanup_pass'],'p0_gate_pass':r['p0_gate_pass'],'installed_tools':[x for x in r['commands'] if x['argv'][0] in ['strace','tcpdump','pacman']]},ensure_ascii=False,indent=2))
raise SystemExit(0 if r['p0_gate_pass'] else 1)
