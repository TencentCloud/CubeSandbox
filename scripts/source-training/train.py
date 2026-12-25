#!/usr/bin/env python3
"""Train a fresh fixed-source COW list; no old artifact or SDK dependency.

Default is a read-only plan. --execute requires an empty, dedicated deployment.
It creates20sandboxes, removes only those sandboxes, and never registers output.
"""
from pathlib import Path
import argparse,fcntl,hashlib,json,os,re,signal,stat,subprocess,sys,tempfile,time,traceback
from contextlib import ExitStack, contextmanager, nullcontext
from fractions import Fraction
from urllib.error import HTTPError
from urllib.parse import urlsplit, urlunsplit
from urllib.request import urlopen
from training_decode import (CREATE_RETURN_WINDOW, PROFILE_PAGE_SIZE, create_return_cutoffs,
                             reconstruct, validate_host_page_size)
from compare_pagemap import profile as pagemap_profile, read_samples
from training_probes import probe_layout, probe_definitions
SERVICES=['cube-sandbox-cubelet','cube-sandbox-cubemaster','cube-sandbox-cube-api','cube-sandbox-cube-proxy']
K=Path('/sys/kernel/tracing/kprobe_events')
PAGEMAP_LOCK = Path('/run/cube-source-training-pagemap.lock')
SHIM_LOG = Path('/data/log/CubeShim/cube-shim-req.log')

def valid_source_id(source_id, kind=None):
 """Match path-safe catalog IDs accepted by the node and control plane."""
 if not isinstance(source_id,str) or not re.fullmatch(r'(tpl|snap)-[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*',source_id):
  return False
 return kind is None or (kind,source_id.partition('-')[0]) in (('template','tpl'),('snapshot','snap'))

def fixed_source_info(source_id,kind,master_ip,master_port):
 """Return the READY source recorded by CubeMaster."""
 if kind not in ('template','snapshot') or not valid_source_id(source_id,kind):
  raise ValueError('invalid training source kind or ID')
 command=['cubemastercli','--address',master_ip,'--port',str(master_port),
          kind,'info','--'+kind+'-id',source_id,'--include-request','--json']
 result=subprocess.run(command,capture_output=True,text=True,timeout=30)
 if result.returncode:raise RuntimeError('could not query fixed source configuration')
 response=json.loads(result.stdout)
 if (not isinstance(response,dict) or not isinstance(response.get('ret'),dict)
     or response['ret'].get('ret_code')!=200):
  raise ValueError('fixed source query failed')
 source=response if kind=='template' else response.get('snapshot')
 if (not isinstance(source,dict) or source.get(kind+'_id')!=source_id
     or str(source.get('status','')).upper()!='READY'):
  raise ValueError('fixed source identity or readiness differs')
 return source

def source_vcpu_count(source_id,kind,master_ip,master_port):
 """Read the fixed source's CPU configuration, never infer it from live TIDs."""
 source=fixed_source_info(source_id,kind,master_ip,master_port)
 request=source.get('create_request')
 if not isinstance(request,dict):raise ValueError('fixed source has no stored create request')
 annotations=request.get('annotations') or {}
 if not isinstance(annotations,dict):raise ValueError('invalid source annotations')
 if 'cube.vmmres' in annotations:
  raw=annotations['cube.vmmres']
  if not isinstance(raw,str):raise ValueError('invalid canonical source CPU configuration')
  resource=json.loads(raw)
  count=resource.get('cpu') if isinstance(resource,dict) else None
  if type(count) is not int or count<=0:raise ValueError('invalid canonical source vCPU count')
  return count
 containers=request.get('containers')
 if not isinstance(containers,list) or not containers:raise ValueError('source CPU resources missing')
 # Use exact rational arithmetic: e.g. 0.1 + 0.9001 must round up to two.
 scales={'':1,'n':Fraction(1,10**9),'u':Fraction(1,10**6),
         'm':Fraction(1,1000),'k':1000,'M':10**6,'G':10**9,
         'T':10**12,'P':10**15,'E':10**18}
 scales.update({unit+'i':1024**power for power,unit in enumerate('KMGTPE',1)})
 total=Fraction(0)
 for container in containers:
  resources=container.get('resources') if isinstance(container,dict) else None
  value=resources.get('cpu') if isinstance(resources,dict) else None
  if not isinstance(value,str) or len(value)>128:raise ValueError('source CPU quantity missing')
  match=re.fullmatch(r'([+-]?(?:\d+(?:\.\d*)?|\.\d+))([eE][+-]?\d+|[numkMGTPE]|[KMGTPE]i)?',value)
  if not match:raise ValueError('invalid source CPU quantity')
  number,suffix=match.groups();suffix=suffix or ''
  if re.fullmatch(r'[eE][+-]?\d+',suffix):
   exponent=int(suffix[1:])
   if not -30<=exponent<=30:raise ValueError('unsupported source CPU exponent')
   quantity=Fraction(number)*Fraction(10)**exponent
  else:quantity=Fraction(number)*scales[suffix]
  if quantity<0:raise ValueError('source CPU quantity must not be negative')
  total+=quantity
 if total<=0:raise ValueError('source CPU quantity must be positive')
 return (total.numerator+total.denominator-1)//total.denominator

def deployment_health(args):
 """Check local services by role and the actual remote control-plane endpoints."""
 role=getattr(args,'deployment_role','control')
 if role not in ('control','compute'):raise ValueError('invalid training deployment role')
 names=SERVICES if role=='control' else SERVICES[:1]
 health=dict(healthy=False,deployment_role=role,service_names=list(names),services=[],
             control_plane={})
 try:
  result=subprocess.run(['systemctl','is-active',*names],capture_output=True,text=True,timeout=30)
  health['services']=result.stdout.splitlines()
  local_ok=result.returncode==0 and health['services']==['active']*len(names)
 except (OSError,subprocess.SubprocessError) as error:
  health['service_error_type']=type(error).__name__;local_ok=False
 host=args.master_ip
 if ':' in host and not host.startswith('['):host='['+host+']'
 endpoints={'master':f'http://{host}:{args.master_port}/notify/health',
            'cube_api':(os.environ.get('E2B_API_URL') or os.environ.get('CUBE_API_URL') or '').rstrip('/')+'/health'}
 for name,endpoint in endpoints.items():
  item=dict(healthy=False)
  try:
   parts=urlsplit(endpoint)
   if (parts.scheme not in ('http','https') or not parts.netloc
       or parts.username is not None or parts.password is not None
       or parts.query or parts.fragment):
    raise ValueError('health endpoint is not configured')
   endpoint=urlunsplit(parts)
   with urlopen(endpoint,timeout=5) as response:
    payload=response.read(65537)
    if len(payload)>65536:raise ValueError('oversized health response')
    document=json.loads(payload)
    item['http_status']=response.status
    valid=(isinstance(document,dict) and
           (document.get('ret',{}).get('ret_code')==200 if name=='master'
            else document.get('status')=='ok'))
    item['healthy']=response.status==200 and valid
  except HTTPError as error:
   item.update(http_status=error.code,error_type=type(error).__name__)
   error.close()
  except (OSError,ValueError,AttributeError) as error:
   # Exception text can contain credentials from an endpoint. Persist only its type.
   item['error_type']=type(error).__name__
  health['control_plane'][name]=item
 health['healthy']=local_ok and all(item['healthy'] for item in health['control_plane'].values())
 return health

def save(path,value):
 path=Path(path);temporary=path.with_name(path.name+'.tmp');temporary.write_text(json.dumps(value,indent=2)+'\n');os.replace(temporary,path)

@contextmanager
def control_publication():
 # Do not deliver cancellation after replacing the file but before recording
 # its new identity. No benchmark child is spawned while signals are blocked.
 previous=signal.pthread_sigmask(signal.SIG_BLOCK,{signal.SIGTERM,signal.SIGINT})
 try:yield
 finally:signal.pthread_sigmask(signal.SIG_SETMASK,previous)

@contextmanager
def disabled_source_profile(path):
 """Restore the original inode even if capture evidence cannot be written."""
 try:
  source_stat=path.lstat()
 except FileNotFoundError:
  yield None
  return
 if not stat.S_ISREG(source_stat.st_mode):
  raise ValueError('profile must be a regular non-symlink file')
 with tempfile.TemporaryDirectory(prefix='.source-training-',dir=path.parent) as directory:
  backup=Path(directory)/'original'
  disabled=Path(directory)/'disabled'
  os.link(path,backup,follow_symlinks=False)
  if not os.path.samestat(backup.lstat(),source_stat):
   raise RuntimeError('source profile changed before disabling it')
  original=backup.read_bytes()
  profile=json.loads(original)
  profile['enabled']=False
  payload=(json.dumps(profile)+'\n').encode()
  disabled.write_bytes(payload)
  os.chmod(disabled,stat.S_IMODE(source_stat.st_mode))
  disabled_stat=disabled.stat()
  changed=False
  try:
   with control_publication():
    if not os.path.samestat(path.lstat(),source_stat) or path.read_bytes()!=original:
     raise RuntimeError('source profile changed before disabling it')
    os.replace(disabled,path)
    changed=True
   yield original
  finally:
   if changed:
    with control_publication():
     if not os.path.samestat(path.lstat(),disabled_stat) or path.read_bytes()!=payload:
      raise RuntimeError('source profile changed externally; refuse overwriting it')
     os.replace(backup,path)

def sha(path):
 with open(path,'rb') as f:return hash_fd(f)
def hash_fd(file):
 file.seek(0);h=hashlib.sha256()
 for block in iter(lambda:file.read(8388608),b''):h.update(block)
 return h.hexdigest()
def identity(file):
 s=os.fstat(file.fileno())
 if not stat.S_ISREG(s.st_mode) or not s.st_size:raise ValueError('source must be a nonempty regular file')
 return dict(dev=s.st_dev,ino=s.st_ino,len=s.st_size,mtime_sec=s.st_mtime_ns//1000000000,mtime_nsec=s.st_mtime_ns%1000000000,ctime_sec=s.st_ctime_ns//1000000000,ctime_nsec=s.st_ctime_ns%1000000000)
def runtime_executable(pid,expected_sha256,proc_root=Path('/proc')):
 # Hash the live /proc link, not its target pathname: after an upgrade Linux
 # can keep executing an unlinked old inode with a " (deleted)" target label.
 exe=Path(proc_root)/str(pid)/'exe'
 target=os.readlink(exe)
 with open(exe,'rb') as file:
  before=identity(file);digest=hash_fd(file)
  if identity(file)!=before:raise RuntimeError('running runtime changed while hashing')
  current=exe.stat()
  if (current.st_dev,current.st_ino)!=(before['dev'],before['ino']) or os.readlink(exe)!=target:raise RuntimeError('running runtime changed during inspection')
 if digest!=expected_sha256:raise RuntimeError('running runtime identity mismatch for PID '+str(pid))
 return dict(proc_exe=str(exe),resolved_exe_path=target,sha256=digest,deleted=target.endswith(' (deleted)'))
def vms():
 found=[]
 for p in Path('/proc').glob('[0-9]*'):
  try:
   # Linux keeps the executable link for a live process after replacement,
   # appending this marker even though the original pathname no longer exists.
   name=Path(os.readlink(p/'exe')).name
   if name in ('containerd-shim-cube-rs', 'containerd-shim-cube-rs (deleted)'):
    found.append(int(p.name))
  except (FileNotFoundError,ProcessLookupError):pass
  # Permission/read errors must not turn an uninspectable deployment into an
  # apparently empty one. Only a process disappearing during enumeration is safe.
 return found

def sandbox_ids(master_ip, master_port):
 command = ['cubemastercli', '--address', master_ip, '--port', str(master_port),
            'list', '--all', '--size', '1000', '--quiet']
 return subprocess.check_output(command, text=True, timeout=30).splitlines()

def sandbox_pid(sandbox_id):
 output = subprocess.check_output(['cubecli', 'cubebox', 'inspect', sandbox_id],
                                  text=True, timeout=30)
 pid = json.loads(output)['endpoint']['Pid']
 if type(pid) is not int or pid <= 0:
  raise RuntimeError('invalid sandbox shim PID')
 return pid

def process_start_ticks(pid, proc_root=Path('/proc')):
 # Field 22 follows the parenthesized comm, which may contain spaces or ')'.
 try:
  fields = (proc_root / str(pid) / 'stat').read_text().rsplit(')', 1)[1].split()
 except (FileNotFoundError, ProcessLookupError):
  return None
 return int(fields[19])

def live_origin_pids(live_pids, origin, proc_root=Path('/proc')):
 # A retired origin PID can be reused by a training VM or an unrelated shim.
 return {process['pid'] for process in origin.values()
         if process['pid'] in live_pids
         and process_start_ticks(process['pid'], proc_root) == process['start_ticks']}

def matches_origin(ids, pids, origin):
 """Only the known origin may remain; it can also retire during training."""
 return set(ids) <= origin.keys() and set(pids) == live_origin_pids(pids, origin)

def active_snapshot_origin(args, live_pids, proc_root=Path('/proc')):
 """Bind the pre-existing process to the READY snapshot's cataloged origin."""
 if args.kind != 'snapshot' or len(live_pids) != 1:
  return {}
 source = fixed_source_info(args.source_id, args.kind, args.master_ip, args.master_port)
 sid = source.get('origin_sandbox_id')
 if not isinstance(sid, str) or not re.fullmatch('[a-zA-Z0-9][a-zA-Z0-9_-]*', sid):
  return {}
 if sandbox_ids(args.master_ip, args.master_port) != [sid]:
  return {}
 pid = live_pids[0]
 start = process_start_ticks(pid, proc_root)
 if start is None:
  return {}
 try:
  inspected_pid = sandbox_pid(sid)
  tids = sorted(int(task.name) for task in (proc_root / str(pid) / 'task').iterdir())
 except (subprocess.CalledProcessError, FileNotFoundError, ProcessLookupError):
  return {}
 if inspected_pid == pid and tids and process_start_ticks(pid, proc_root) == start:
  return {sid: {'pid': pid, 'start_ticks': start, 'tids': tids}}
 return {}

def read_probe_counters(text,names,allow_zero=()):
 counters={}
 for line in text.splitlines():
  fields=line.split()
  if not fields:continue
  name=fields[0].split('/')[-1].split(':')[-1]
  if name in names:
   if name in counters:raise RuntimeError('ambiguous kprobe counter names')
   counters[name]=dict(hits=int(fields[1]),miss=int(fields[2]))
 if set(counters)!=set(names) or any(x['miss'] or (not x['hits'] and name not in allow_zero) for name,x in counters.items()):raise RuntimeError('kprobe misses or missing events')
 return counters

def validate_benchmark(doc,source_id):
 if doc['config']['template']!=source_id or doc['config']['total']!=20 or doc['config']['concurrency']!=1 or doc['config']['warmup']!=0 or doc['summary']['successful']!=20 or doc['summary']['errors'] or len(doc['raw'])!=20 or any(x.get('error') for x in doc['raw']):raise RuntimeError('incomplete/mismatched20Sandbox training')

def owned_ids(path, *, cleanup=False):
 path=Path(path)
 if not path.exists():return []
 contents=path.read_bytes()
 header=b'# cube-bench guarded-v1\n'
 guarded=contents.startswith(header)
 if guarded:contents=contents[len(header):]
 records=contents.split(b'\n')
 tail=records.pop()
 if tail and not cleanup:raise ValueError('incomplete owned sandbox journal')
 values=[]
 for row in records:
  if not re.fullmatch(rb'[a-zA-Z0-9][a-zA-Z0-9_-]*',row):
   if cleanup:break
   raise ValueError('invalid owned sandbox journal')
  values.append(row.decode('ascii'))
 if cleanup and not guarded and values:
  # Older writers could join a torn ID to the next one. A complete line
  # from that format is authoritative only if this benchmark returned it.
  try:
   config=json.loads((path.parent/'capture-config.json').read_bytes())
   report=json.loads((path.parent/'benchmark.json').read_bytes())
   if (report['config']['template']!=config['source_id'] or report['config']['mode']!='create-only'
       or (report['config']['total'],report['config']['warmup'],report['config']['concurrency'])!=(20,0,1)):
    return []
   returned={row['sandbox_id'] for row in report['raw'] if isinstance(row,dict) and isinstance(row.get('sandbox_id'),str)}
  except (FileNotFoundError,ValueError,KeyError,TypeError):return []
  values=[sid for sid in values if sid in returned]
 return list(dict.fromkeys(values))

def run_child(command,children,stop_children,stdout,stderr,timeout):
 child=subprocess.Popen(command,stdout=stdout,stderr=stderr,start_new_session=True);children.append(child)
 try:return child.wait(timeout=timeout)
 except subprocess.TimeoutExpired:
  stop_children();raise RuntimeError('training command timeout')

def collect_index(owned,fingerprint,runtime_sha256,vcpu_count=2,proc_root=Path('/proc'),origin=None):
 if type(vcpu_count) is not int or vcpu_count<=0:raise ValueError('invalid configured vCPU count')
 live=vms()
 protected=live_origin_pids(live,origin or {},proc_root)
 live=[pid for pid in live if pid not in protected]
 if len(owned)!=20 or len(set(owned))!=20 or len(live)!=20:raise RuntimeError('training requires20liveuniqueSandboxIDs')
 if len(set(live))!=20:raise RuntimeError('ambiguous training VM ownership')
 # Perf identifies threads by TID. Refuse attribution if a training vCPU
 # inherited a TID from a source-sandbox thread that exited during capture.
 seen_tids={tid for process in (origin or {}).values() for tid in process['tids']}
 index=[];seen_pids=set();proc_root=Path(proc_root)
 for sid in owned:
  pid=sandbox_pid(sid)
  if pid not in live or pid in seen_pids:
   raise RuntimeError('ambiguous training VM ownership')
  runtime=runtime_executable(pid,runtime_sha256,proc_root=proc_root)
  tasks=proc_root/str(pid)/'task';threads=[]
  for task in tasks.iterdir():
   match=re.fullmatch(r'vcpu(0|[1-9][0-9]*)',(task/'comm').read_text().strip())
   if match:threads.append((int(match[1]),int(task.name)))
  if len(threads)!=vcpu_count or {cpu for cpu,tid in threads}!=set(range(vcpu_count)):
   raise RuntimeError('live threads differ from configured vCPU count')
  tids=[tid for cpu,tid in sorted(threads)]
  if len(set(tids))!=vcpu_count or seen_tids.intersection(tids):
   raise RuntimeError('ambiguous training vCPU ownership')
  seen_pids.add(pid);seen_tids.update(tids)
  mapped=[]
  for line in (proc_root/str(pid)/'maps').read_text().splitlines():
   fields=line.split(None,5);dev_major,dev_minor=[int(x,16) for x in fields[3].split(':')]
   if os.makedev(dev_major,dev_minor)==fingerprint['dev'] and int(fields[4])==fingerprint['ino']:
    if fields[1][-1]!='p':raise RuntimeError('source mapping is not private')
    begin,end=[int(x,16) for x in fields[0].split('-')];mapped.append(dict(raw=line,start=begin,end=end,offset=int(fields[2],16),dev=fingerprint['dev'],dev_major=dev_major,dev_minor=dev_minor,inode=int(fields[4]),path=fields[5] if len(fields)>5 else ''))
  if not mapped:raise RuntimeError('expected exact source private mapping')
  index.append(dict(id=sid,host_pid=pid,runtime_executable=runtime,vcpu_count=vcpu_count,tids=tids,mapped_source_regions=mapped))
 return index

def capture_window(config_path,command):
 """Record until owned vCPUs exit, after the API selection window closes."""
 cfg=json.loads(Path(config_path).read_text());out=Path(cfg['out'])
 cm=['cubemastercli','--address',cfg['master_ip'],'--port',str(cfg['master_port'])]
 origin=cfg.get('origin_sandbox', {})
 def ids():return sandbox_ids(cfg['master_ip'],cfg['master_port'])
 time.sleep(2);start_ns=time.monotonic_ns();epoch=time.time()
 result=subprocess.run(command,env=dict(os.environ,CUBE_TRAINING_OWNED_JOURNAL='guarded-v1'))
 end_ns=time.monotonic_ns()
 window=dict(mono_start=start_ns/1e9,mono_end=end_ns/1e9,mono_start_ns=start_ns,
             mono_end_ns=end_ns,start=epoch,end=time.time(),exit=result.returncode)
 save(out/'window.json',window)
 try:
  if result.returncode:raise RuntimeError('training cube-bench failed')
  report=json.loads((out/'benchmark.json').read_text())
  validate_benchmark(report,cfg['source_id'])
  owned=owned_ids(out/'owned-ids.txt')
  if 'selection_window' in cfg:
   create_return_cutoffs(cfg['selection_window'],report,owned,window)
  if origin.keys() & set(owned) or set(ids()) - origin.keys() != set(owned):
   raise RuntimeError('unexpected sandbox appeared during training')
  index=collect_index(owned,cfg['source_fingerprint'],cfg['runtime_sha256'],
                      vcpu_count=cfg.get('vcpu_count',2),origin=origin)
  save(out/'index.json',index)
 finally:
  # Only the journal authorizes destruction. The origin is always protected.
  # Existing guests may still fault after the final API response. Keep perf
  # recording through their teardown so even calls begun inside the benchmark
  # window have a chance to return. Decoder loss/unpaired gates stay strict.
  owned=owned_ids(out/'owned-ids.txt',cleanup=True);current=[sid for sid in ids() if sid in owned and sid not in origin];cleanup=dict(start=time.time(),requested_ids=current)
  known_pids={row['host_pid'] for row in json.loads((out/'index.json').read_text())} if (out/'index.json').exists() else None
  if current:
   destroyed=subprocess.run(cm+['cubebox','destroy']+current,capture_output=True,text=True,timeout=120)
   cleanup['destroy_exit']=destroyed.returncode;save(out/'capture-cleanup.json',cleanup)
   if destroyed.returncode:raise RuntimeError('in-capture training cleanup failed')
  deadline=time.monotonic()+180
  while True:
   remaining=[sid for sid in ids() if sid in owned and sid not in origin]
   live=vms()
   protected=live_origin_pids(live,origin)
   processes=[pid for pid in live if pid not in protected and (known_pids is None or pid in known_pids)]
   if not remaining and not processes:break
   if time.monotonic()>=deadline:raise RuntimeError('training vCPUs remain at capture end')
   time.sleep(.2)
  cleanup.update(status='COMPLETE',end=time.time(),remaining_ids=remaining,remaining_vms=processes)
  save(out/'capture-cleanup.json',cleanup)
 return result.returncode

def training_benchmark_args(args, out):
 command = [str(args.cube_bench.resolve()), '-c', '1', '-n', '20', '-m', 'create-only',
            '-w', '0', '-t', args.source_id, '--no-tui', '-o', str(out/'benchmark.json'),
            '--owned-ids-file', str(out/'owned-ids.txt')]
 if getattr(args, 'training_node_ip', None):
  command.extend(['--training-node-ip', args.training_node_ip])
 return command

@contextmanager
def pagemap_training_lock(source_id):
 fd = os.open(PAGEMAP_LOCK, os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600)
 with os.fdopen(fd, 'r+b') as lock:
  info = os.fstat(fd)
  if not stat.S_ISREG(info.st_mode) or info.st_uid != 0 or stat.S_IMODE(info.st_mode) != 0o600:
   raise RuntimeError('invalid pagemap training lock ownership or permissions')
  fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
  lock.truncate(0)
  lock.write(source_id.encode('ascii'))
  lock.flush()
  yield


def select_pagemap_samples(out, stream, owners, host_page_size):
 # The shim logger writes asynchronously. Read the inode opened before Create
 # and allow queued records to flush while retaining the fixed capture offset.
 offset = stream.tell()
 deadline = time.monotonic() + 5
 while True:
  stream.seek(offset)
  content = stream.read()
  markers = ''.join(line for line in content.splitlines(keepends=True)
                    if line.endswith('\n') and 'COW_TRAINING_PAGEMAP_' in line)
  try:
   samples, timings = read_samples(owners, host_page_size, markers)
   break
  except ValueError:
   if time.monotonic() >= deadline: raise
   time.sleep(.1)
 selected = sorted(pagemap_profile(samples.values()))
 if not 0 < len(selected) <= 4096:
  raise ValueError('invalid candidate count; no threshold adjustment or trimming')
 target = out / 'selected.pages'
 target.write_text('CUBE_COW_DIAG_V1 4096\n' + ''.join(f'{g:x}\n' for g in selected))
 (out / 'pagemap-markers.log').write_text(markers)
 summary = dict(collector='pagemap', threshold=16, training_sandboxes=20,
                host_page_size=host_page_size, pages_by_vm={sid: sorted(pages) for sid, pages in samples.items()},
                timings=timings, selected_pages=len(selected), selected_sha256=sha(target))
 save(out / 'summary.json', summary)
 return summary


def execute(args, held_lock=None):
 collector = getattr(args, 'collector', 'pagemap')
 use_perf = collector == 'perf'
 host_page_size=validate_host_page_size(os.sysconf('SC_PAGE_SIZE'))
 out=args.out.resolve();memory=args.memory_file.resolve();profile=Path(str(memory)+'.cow-pages.json');cm=['cubemastercli','--address',args.master_ip,'--port',str(args.master_port)]
 origin=getattr(args,'origin_sandbox',{})
 def ids():return sandbox_ids(args.master_ip,args.master_port)
 def probe(command):
  fd=os.open(K,os.O_WRONLY|os.O_APPEND)
  try:os.write(fd,(command+'\n').encode())
  finally:os.close(fd)
 children=[];registered=[];profile_before=None;group='cowtrain_'+str(os.getpid());owned=[]
 def stop_children():
  for child in reversed(children):
   if child.poll() is None:
    os.killpg(child.pid,signal.SIGINT)
    try:child.wait(timeout=20)
    except subprocess.TimeoutExpired:os.killpg(child.pid,signal.SIGKILL);child.wait()
 def stop(sig,frame):stop_children();raise SystemExit(sig)
 signal.signal(signal.SIGTERM,stop);signal.signal(signal.SIGINT,stop)
 def run(command,path,timeout):
  with Path(path).open('w') as log:
   return run_child(command,children,stop_children,log,log,timeout)
 with (nullcontext(held_lock) if held_lock is not None else open(args.lock,'a')) as lock:
  fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
  if not matches_origin(ids(),vms(),origin):raise RuntimeError('deployment contains unexpected sandboxes before training')
  if subprocess.check_output(['uname','-r'],text=True).strip()!=args.expected_kernel:raise RuntimeError('kernel differs from the configured training kernel')
  if not valid_source_id(args.source_id,args.kind):raise ValueError('invalid training source kind or ID')
  if args.kind=='snapshot' and not valid_source_id(args.template_id,'template'):raise ValueError('snapshot training requires --template-id origin label')
  actual={str(p):sha(p) for p in args.runtime_binary}
  if any(x!=args.runtime_sha256 for x in actual.values()):raise RuntimeError('runtime identity mismatch')
  out.mkdir(parents=True,exist_ok=False)
  health=deployment_health(args);save(out/'deployment-health-before.json',health)
  if not health['healthy']:raise RuntimeError('training deployment is unhealthy')
  vcpu_count=source_vcpu_count(args.source_id,args.kind,args.master_ip,args.master_port)
  layout=probe_layout() if use_perf else dict(mode='in-vmm-pagemap')
  if layout['mode']=='x86-steal-v1' and host_page_size!=4096:raise ValueError('x86 steal-time attribution requires 4096-byte host pages')
  save(out/'probe-layout.json',layout)
  save(out/'config.json',dict(group=group,collector=collector,selection_window=CREATE_RETURN_WINDOW,vcpu_count=vcpu_count,deployment_role=getattr(args,'deployment_role','control'),host_page_size=host_page_size,kvm_gfn_unit_bytes=host_page_size,profile_page_size=PROFILE_PAGE_SIZE,selection_unit='host_page_first_4k_gfn',kind=args.kind,source_id=args.source_id,memory_file=str(memory),runtime_binaries=actual,requests=20,concurrency=1,warmup=0,threshold=16,profile_temporarily_disabled=True,expected_kernel=args.expected_kernel,cow_attribution=layout))
  before_events=K.read_text() if use_perf else '';(out/'kprobe-events-before.txt').write_text(before_events)
  if before_events.strip():raise RuntimeError('dedicated training requires no existing kprobes; counter names otherwise ambiguous')
  if use_perf: (out/'probe-profile-before.txt').write_text(Path('/sys/kernel/tracing/kprobe_profile').read_text())
  success=False;errors=[];perf_exit=None;decode_exit=None;source_before=None;log_mark=args.vmm_log.stat();counters={}
  with ExitStack() as restore_profile:
   try:
    profile_before=restore_profile.enter_context(disabled_source_profile(profile))
    # Keep the original source FD alive throughout training and inspect actual VMM maps.
    fd=os.open(memory,os.O_RDONLY|os.O_NOFOLLOW)
    with os.fdopen(fd,'rb') as source:
     source_before=dict(fingerprint=identity(source),sha256=hash_fd(source));save(out/'source-before.json',source_before)
     definitions=probe_definitions(group,layout) if use_perf else {}
     save(out/'probe-definitions.json',definitions)
     for name,value in definitions.items():probe(value);registered.append(name)
     save(out/'capture-config.json',dict(out=str(out),origin_sandbox=origin,selection_window=CREATE_RETURN_WINDOW,vcpu_count=vcpu_count,master_ip=args.master_ip,master_port=args.master_port,training_node_ip=getattr(args,'training_node_ip',None),source_id=args.source_id,source_fingerprint=source_before['fingerprint'],runtime_sha256=args.runtime_sha256,protocol='benchmark window, index live guests, destroy guests, wait for vCPU exit, stop perf'))
     command=[sys.executable,str(Path(__file__).resolve()),'_capture',str(out/'capture-config.json'),*training_benchmark_args(args, out)]
     if use_perf:
      command=['perf','record','--no-bpf-event','-B','-N','-a','--clockid','mono','-m','512','-e',group+':*','-o',str(out/'training.perf.data'),'--',*command]
      perf_exit=run(command,out/'perf-record.log',600)
      if perf_exit:raise RuntimeError('training cube-bench/perf failed; see perf-record.log')
     else:
      shim_log = restore_profile.enter_context(SHIM_LOG.open(errors='replace'))
      shim_log.seek(0, os.SEEK_END)
      with pagemap_training_lock(args.source_id):
       if run(command,out/'pagemap-capture.log',600):
        raise RuntimeError('training cube-bench failed; see pagemap-capture.log')
     validate_benchmark(json.loads((out/'benchmark.json').read_text()),args.source_id)
     index=json.loads((out/'index.json').read_text());owned=[row['id'] for row in index]
     closed=json.loads((out/'capture-cleanup.json').read_text())
     if len(index)!=20 or len(set(owned))!=20 or closed.get('status')!='COMPLETE' or set(closed['requested_ids'])!=set(owned) or closed['remaining_ids'] or closed['remaining_vms'] or not matches_origin(ids(),vms(),origin):raise RuntimeError('incomplete training capture lifecycle')
     if use_perf:
      after=Path('/sys/kernel/tracing/kprobe_profile').read_text();(out/'probe-profile-after.txt').write_text(after)
      counters=read_probe_counters(after,definitions,allow_zero=('steal_in','steal_out'))
      decode_command=['perf','script','--guest-code','--ns','--show-lost-events','-i',str(out/'training.perf.data'),'-F','tid,time,event,trace']
      with (out/'events.txt').open('w') as stdout,(out/'decode.log').open('w') as stderr:decode_exit=run_child(decode_command,children,stop_children,stdout,stderr,600)
      if decode_exit:raise RuntimeError('perf guest-code decode failed')
      with (out/'raw-perf-stats.txt').open('w') as stdout,(out/'raw-perf-stats.log').open('w') as stderr:stats_exit=run_child(['perf','report','--stdio','--stats','--percent-limit','100','-i',str(out/'training.perf.data')],children,stop_children,stdout,stderr,600)
      if stats_exit:raise RuntimeError('raw perf stats failed')
      save(out/'decode-command.json',dict(args=decode_command,exit=decode_exit,raw_stats_exit=stats_exit,raw_sha256=sha(out/'training.perf.data')))
     source_after=dict(fingerprint=identity(source),sha256=hash_fd(source));save(out/'source-after.json',source_after)
     if source_before!=source_after or sha(memory)!=source_before['sha256']:raise RuntimeError('fixed source changed during training')
     st=args.vmm_log.stat()
     if st.st_ino!=log_mark.st_ino or st.st_size<log_mark.st_size:raise RuntimeError('VMM log rotated')
     with args.vmm_log.open() as f:f.seek(log_mark.st_size);text=f.read()
     records=[dict(sandbox_id=sid,pages=int(n)) for sid,n in re.findall(r'^([a-zA-Z0-9_-]+)\s+---.*?COW_PREPARE pages=(\d+)',text,re.M) if sid in owned];save(out/'base-mode-proof.json',dict(records=records,log_start=log_mark.st_size,log_end=st.st_size,inode=st.st_ino))
     if records:raise RuntimeError('training source private-page preparation was active; refuse contaminated Base samples')
     summary=reconstruct(out) if use_perf else select_pagemap_samples(out, shim_log, owned, host_page_size);success=True
   except BaseException as exc:save(out/'failure.json',dict(time=time.time(),error=repr(exc),traceback=traceback.format_exc()));raise
   finally:
    try:restore_profile.close()
    except Exception as exc:errors.append('profile restoration '+repr(exc))
    stop_children()
    for name in reversed(registered):
     try:probe('-:'+group+'/'+name)
     except Exception as exc:errors.append('probe removal '+repr(exc))
    after_events=K.read_text() if use_perf else '';(out/'kprobe-events-after.txt').write_text(after_events)
    save(out/'probes-closed.json',dict(group=group,group_absent=group not in after_events,before_equal=before_events==after_events,perf_record_exit=perf_exit,perf_decode_exit=decode_exit,profile_counters=counters,errors=errors))
    # Only API-returned IDs in the durable journal belong to this task.
    try:
     journal=set(owned_ids(out/'owned-ids.txt',cleanup=True))
     current=[sid for sid in ids() if sid in journal and sid not in origin]
     if current:
      result=subprocess.run(cm+['cubebox','destroy']+current,capture_output=True,text=True,timeout=120);save(out/'cleanup-command.json',dict(exit=result.returncode,count=len(current)))
     deadline=time.monotonic()+180
     while time.monotonic()<deadline and any(sid in ids() for sid in current):time.sleep(1)
    except Exception as exc:errors.append('sandbox cleanup '+repr(exc))
    health=deployment_health(args)
    final_ids,final_pids=ids(),vms()
    state=dict(time=time.time(),empty=not final_ids,vms=final_pids,origin_sandbox=origin,baseline_restored=matches_origin(final_ids,final_pids,origin),services=health['services'],deployment_health=health,runtime_binaries={str(p):sha(p) for p in args.runtime_binary},profile_restored=(profile.read_bytes()==profile_before if profile_before is not None else not profile.exists()),probe_group_absent=group not in after_events,errors=errors);save(out/'final-state.json',state)
    if errors or not state['baseline_restored'] or not health['healthy'] or not state['profile_restored'] or before_events!=after_events or state['runtime_binaries']!=actual:raise RuntimeError('training cleanup/restoration failed')
  if success:
   frozen=time.time();manifest=dict(collector=collector,vcpu_count=vcpu_count,host_page_size=host_page_size,kvm_gfn_unit_bytes=host_page_size,profile_page_size=PROFILE_PAGE_SIZE,selection_unit='host_page_first_4k_gfn',schema_version=1,status='VALIDATED_TRAINING',section='3.2' if args.kind=='template' else '4.3',kind=args.kind,source_id=args.source_id,template_id=args.source_id if args.kind=='template' else args.template_id,snapshot_id=args.source_id if args.kind=='snapshot' else None,memory_file=str(memory),source_sha256=source_before['sha256'],source_fingerprint=source_before['fingerprint'],pages_file='selected.pages',pages_sha256=summary['selected_sha256'],expected_pages=summary['selected_pages'],probes_closed=True,probes_removed=True,frozen_at_epoch=frozen,registered=False,evidence_sha256={name:sha(out/name) for name in ['config.json','probe-layout.json','probe-definitions.json','capture-config.json','capture-cleanup.json','index.json','window.json','benchmark.json','source-before.json','source-after.json','summary.json','probes-closed.json','base-mode-proof.json','final-state.json','deployment-health-before.json']+(['training.perf.data','events.txt','raw-perf-stats.txt'] if use_perf else ['pagemap-markers.log','pagemap-capture.log'])})
   save(out/'training-manifest.json',manifest)
   save(out/'done.json',dict(status='PASS',registration_status='NOT_REGISTERED',time=frozen,selected_pages=summary['selected_pages'],selected_sha256=summary['selected_sha256'],source_sha256=source_before['sha256']))

def main():
 if len(sys.argv)>1 and sys.argv[1]=='_capture':raise SystemExit(capture_window(sys.argv[2],sys.argv[3:]))
 if len(sys.argv)>1 and sys.argv[1]=='_window':
  time.sleep(2);start=time.monotonic();epoch=time.time();result=subprocess.run(sys.argv[3:]);save(sys.argv[2],dict(mono_start=start,mono_end=time.monotonic(),start=epoch,end=time.time(),exit=result.returncode));raise SystemExit(result.returncode)
 parser=argparse.ArgumentParser(description=__doc__);parser.add_argument('--execute',action='store_true');parser.add_argument('--collector',choices=['pagemap','perf'],default='pagemap');parser.add_argument('--kind',choices=['template','snapshot']);parser.add_argument('--source-id');parser.add_argument('--template-id');parser.add_argument('--expected-kernel');parser.add_argument('--memory-file',type=Path);parser.add_argument('--cube-bench',type=Path);parser.add_argument('--out',type=Path);parser.add_argument('--runtime-binary',type=Path,action='append');parser.add_argument('--runtime-sha256');parser.add_argument('--training-node-ip',help='limit training sandboxes to this worker IP');parser.add_argument('--master-ip',default='127.0.0.1');parser.add_argument('--master-port',type=int,default=8089);parser.add_argument('--deployment-role',choices=['control','compute'],default=os.environ.get('CUBE_SOURCE_TRAINING_ROLE','control'));parser.add_argument('--vmm-log',type=Path,default=Path('/data/log/CubeVmm/vmm.log'));parser.add_argument('--lock',default=os.environ.get('CUBE_COW_LOCK','/tmp/cube-cow-benchmark.lock'));args=parser.parse_args()
 if not args.execute:print(json.dumps(dict(mode='PLAN_ONLY',collector=args.collector,supported_host_page_sizes=[4096,16384,65536],profile_page_size=PROFILE_PAGE_SIZE,samples=20,concurrency=1,warmup=0,threshold=16,max_selected_pages=4096,source_kinds=['template','snapshot'],output='fresh OUT/selected.pages; never automatically registered',requires='dedicated node, with only the snapshot origin optionally running; expected runtime SHA; exact fixed source memory file',no_old_artifact_dependencies=True),indent=2));return
 if not all([args.kind,args.source_id,args.memory_file,args.cube_bench,args.out,args.runtime_binary,args.runtime_sha256,args.expected_kernel]):parser.error('--execute requires kind/source-id/memory-file/cube-bench/out/runtime-binary/runtime-sha256/expected-kernel')
 execute(args)
if __name__=='__main__':main()
