"""Strict owner-vCPU GFN reconstruction for fixed-source Create training."""
import collections,hashlib,json,re
from pathlib import Path

CREATE_RETURN_WINDOW = "create-return-monotonic-v1"
PROFILE_PAGE_SIZE = 4096
SUPPORTED_HOST_PAGE_SIZES = (4096, 16384, 65536)
MAX_U64 = (1 << 64) - 1


def validate_host_page_size(value):
 if type(value) is not int or value not in SUPPORTED_HOST_PAGE_SIZES:
  raise ValueError('host_page_size must be 4096, 16384 or 65536')
 return value


def profile_gfn(kvm_gfn, host_page_size):
 """Use one 4KiB-addressed touch at the start of each host COW page."""
 host_page_size = validate_host_page_size(host_page_size)
 if type(kvm_gfn) is not int or kvm_gfn < 0 or kvm_gfn > MAX_U64 // host_page_size:
  raise ValueError('KVM GFN address overflow')
 address = kvm_gfn * host_page_size
 if address > MAX_U64 - (host_page_size - 1):
  raise ValueError('KVM page end overflow')
 return address // PROFILE_PAGE_SIZE


def source_mappings(index, fingerprint, host_page_size):
 """Bind fault addresses to the exact source checked by collect_index."""
 if (not isinstance(fingerprint,dict)
     or any(type(fingerprint.get(k)) is not int or fingerprint[k]<0 for k in ('dev','ino','len'))
     or not fingerprint['ino'] or not fingerprint['len']):
  raise ValueError('invalid source mapping fingerprint')
 result={}
 for row in index:
  regions=row.get('mapped_source_regions')
  if not isinstance(regions,list) or not regions:raise ValueError('source mappings missing')
  ordered=[]
  for region in regions:
   if (not isinstance(region,dict)
       or any(type(region.get(k)) is not int or region[k]<0 for k in ('start','end','offset','dev','inode'))
       or region['dev']!=fingerprint['dev'] or region['inode']!=fingerprint['ino']
       or not region['start']<region['end']<=MAX_U64
       or any(region[k]%host_page_size for k in ('start','end','offset'))
       or region['offset']+region['end']-region['start']>fingerprint['len']):
    raise ValueError('invalid exact source mapping')
   ordered.append((region['start'],region['end']))
  ordered.sort()
  if any(left[1]>right[0] for left,right in zip(ordered,ordered[1:])):
   raise ValueError('ambiguous exact source mappings')
  for tid in row['tids']:result[tid]=ordered
 return result


def create_return_cutoffs(protocol, report, owned, window):
 """Bind each serial Create response to its journaled VM, using perf's clock."""
 if protocol != CREATE_RETURN_WINDOW:
  raise ValueError('unknown selection window protocol')
 if len(owned) != 20 or len(set(owned)) != 20:
  raise ValueError('expected 20 unique journaled owners')
 start, end = window.get('mono_start_ns'), window.get('mono_end_ns')
 if type(start) is not int or type(end) is not int or not 0 < start <= end:
  raise ValueError('invalid monotonic capture window')
 config = report['config']
 if config.get('selection_window') != CREATE_RETURN_WINDOW:
  raise ValueError('new captures require a Linux cube-bench with per-sandbox Create timestamps')
 rows = report['raw']
 if (any(type(config.get(k)) is not int or config[k] != v
         for k, v in (('concurrency', 1), ('total', 20), ('warmup', 0)))
     or config.get('mode') != 'create-only' or not isinstance(rows, list) or len(rows) != 20):
  raise ValueError('expected 20 serial Create results')
 # collect_index retains the order of the durable ownership journal. Bind the
 # 1-based sequence and returned ID together even if exported rows are reordered.
 by_seq = {}
 for row in rows:
  if not isinstance(row, dict):
   raise ValueError('invalid per-sandbox Create result')
  seq, stamp = row.get('seq'), row.get('create_return_mono_ns')
  if (type(seq) is not int or not 1 <= seq <= 20 or seq in by_seq or row.get('error')
      or row.get('sandbox_id') != owned[seq - 1] or type(stamp) is not int
      or not start <= stamp <= end):
   raise ValueError('invalid per-sandbox Create sequence, owner or timestamp')
  by_seq[seq] = stamp
 stamps = [by_seq[seq] for seq in range(1, 21)]
 if any(a >= b for a, b in zip(stamps, stamps[1:])):
  raise ValueError('serial Create timestamps must increase')
 return dict(zip(owned, stamps))


def perf_time_ns(value):
 seconds, fraction = value.split('.')
 if len(fraction) > 9:
  raise ValueError('invalid perf timestamp precision')
 return int(seconds) * 1_000_000_000 + int(fraction.ljust(9, '0'))


def reconstruct(root):
 root=Path(root);cfg=json.loads((root/'config.json').read_text());idx=json.loads((root/'index.json').read_text());window=json.loads((root/'window.json').read_text())
 host_page_size=validate_host_page_size(cfg.get('host_page_size',4096))
 vcpu_count=cfg.get('vcpu_count',2)
 if type(vcpu_count) is not int or vcpu_count<=0:raise ValueError('invalid configured vCPU count')
 if len(idx)!=20 or len({x['id'] for x in idx})!=20:raise ValueError('training requires20uniqueSandboxIDs')
 for row in idx:
  if (('vcpu_count' in cfg and 'vcpu_count' not in row)
      or type(row.get('vcpu_count',2)) is not int or row.get('vcpu_count',2)!=vcpu_count
      or not isinstance(row['tids'],list) or len(row['tids'])!=vcpu_count
      or any(type(tid) is not int or tid<=0 for tid in row['tids'])):
   raise ValueError('training threads differ from configured vCPU count')
 owner={tid:x['id'] for x in idx for tid in x['tids']}
 if len(owner)!=20*vcpu_count:raise ValueError('training requires unique vCPU ownership')
 cutoffs=None
 if 'selection_window' in cfg:
  cutoffs=create_return_cutoffs(cfg['selection_window'],json.loads((root/'benchmark.json').read_text()),
                                [row['id'] for row in idx],window)
 elif 'mono_start_ns' in window or 'mono_end_ns' in window:
  raise ValueError('capture missing selection window protocol')
 after_return=collections.Counter()
 layout=cfg.get('cow_attribution',{'mode':'pfn'})
 if not isinstance(layout,dict) or layout.get('mode') not in ('pfn','x86-steal-v1'):
  raise ValueError('unknown COW attribution protocol')
 direct=layout['mode']=='x86-steal-v1'
 expected_events={'pfn_in','pfn_out','cow'}
 mappings={}
 cpu_owner={tid:cpu for row in idx for cpu,tid in enumerate(row['tids'])}
 if direct:
  if host_page_size!=4096:raise ValueError('x86 steal-time attribution requires 4096-byte host pages')
  expected_events.update(('steal_in','steal_out'))
  mappings=source_mappings(idx,json.loads((root/'source-before.json').read_text())['fingerprint'],host_page_size)
 pattern=re.compile(r'\s*(\d+)\s+(\d+\.\d+):\s+'+re.escape(cfg['group'])+r':(\w+):\s+(.*)')
 pending=collections.defaultdict(list);pages={x['id']:set() for x in idx};counts=collections.Counter();allcounts=collections.Counter();flags=collections.Counter();failures=collections.Counter();lost=[];routes=collections.Counter()
 with (root/'events.txt').open() as stream:
  for line in stream:
   if re.search(r'PERF_RECORD_LOST|LOST \d+ events|lost samples',line,re.I):lost.append(line.strip())
   m=pattern.match(line)
   if not m:continue
   tid,t,event,args=m.groups();tid=int(tid);allcounts[event]+=1
   if event not in expected_events:raise ValueError('unknown training event')
   if tid not in owner:continue
   counts[event]+=1
   if event=='pfn_in':
    match=re.search(r'gfn=(0x[0-9a-f]+|\d+) foll=(0x[0-9a-f]+|\d+)',args)
    if not match:raise ValueError('invalid KVM probe fields')
    pending[tid].append(('pfn',profile_gfn(int(match[1],0),host_page_size),int(match[2],0)))
   elif event=='steal_in':
    match=re.search(r'msr=(0x[0-9a-f]+|\d+) vcpu_id=(0x[0-9a-f]+|\d+)',args)
    if not match:raise ValueError('invalid direct guest-write probe fields')
    msr,cpu=(int(value,0) for value in match.groups())
    if msr>MAX_U64 or msr&62 or cpu!=cpu_owner[tid]:
     raise ValueError('invalid steal-time MSR or vCPU ownership')
    # KVM's stable steal-time MSR ABI uses bit0 as enabled and bits63:6
    # as the guest physical address. A disabled call cannot explain a COW.
    pending[tid].append(('steal',profile_gfn((msr&~63)//4096,4096) if msr&1 else None,None))
   elif event in ('pfn_out','steal_out'):
    kind='pfn' if event=='pfn_out' else 'steal'
    if pending[tid] and pending[tid][-1][0]==kind:pending[tid].pop()
    else:failures['orphan_return']+=1
   elif event=='cow':
    if not pending[tid]:failures['cow_without_pfn']+=1;continue
    kind,gfn,foll=pending[tid][-1]
    if direct:
     match=re.search(r'address=(0x[0-9a-f]+|\d+)',args)
     if not match:raise ValueError('COW fault address missing')
     address=int(match[1],0)
     if address>MAX_U64 or sum(begin<=address<end for begin,end in mappings[tid])!=1:
      raise ValueError('COW fault is outside the exact source mapping')
     if gfn is None:raise ValueError('disabled steal-time MSR cannot explain COW')
    routes[kind]+=1
    sid=owner[tid]
    if cutoffs is None:
     selected_time=window['mono_start']<=float(t)<=window['mono_end']
    else:
     t_ns=perf_time_ns(t)
     selected_time=window['mono_start_ns']<=t_ns<=cutoffs[sid]
     if cutoffs[sid]<t_ns<=window['mono_end_ns']:after_return[sid]+=1
    if selected_time:
     pages[sid].add(gfn)
     if foll is not None:flags[foll]+=1
 for name in ['perf-record.log','decode.log']:
  lost += [x for x in (root/name).read_text(errors='replace').splitlines() if re.search(r'PERF_RECORD_LOST|lost \d+ (chunks|events|samples)|\d+ chunks lost',x,re.I)]
 stats=(root/'raw-perf-stats.txt').read_text();rawcounts={name:int(n) for name,n in re.findall(re.escape(cfg['group'])+r':(\w+) stats:\s+SAMPLE events:\s+(\d+)',stats)}
 if direct:
  # perf can omit the stats block for a valid zero-hit optional probe.
  for name in ('steal_in','steal_out'):
   rawcounts.setdefault(name,0);allcounts.setdefault(name,0)
 frequencies=collections.Counter(g for values in pages.values() for g in values);selected=sorted(g for g,n in frequencies.items() if n>=16)
 summary=dict(vcpu_count=vcpu_count,unique_vcpu_threads=len(owner),host_page_size=host_page_size,kvm_gfn_unit_bytes=host_page_size,profile_page_size=PROFILE_PAGE_SIZE,selection_unit='host_page_first_4k_gfn',training_sandboxes=20,threshold=16,selected_pages=len(selected),pages_by_vm={k:sorted(v) for k,v in pages.items()},frequencies={str(k):v for k,v in sorted(frequencies.items())},flags=dict(flags),boundary=dict(failures),pending_at_end=sum(map(len,pending.values())),lost_events=lost,owned_event_counts=dict(counts),all_group_event_counts=dict(allcounts),raw_event_counts=rawcounts,cow_attribution=layout['mode'],cow_route_counts=dict(routes))
 if cutoffs is not None:
  summary.update(selection_window=CREATE_RETURN_WINDOW,after_create_cow_events_by_vm=dict(after_return))
 (root/'summary.json').write_text(json.dumps(summary,indent=2)+'\n')
 if lost or failures or summary['pending_at_end']:raise ValueError('lost/unpaired owned events')
 if rawcounts!=dict(allcounts) or set(rawcounts)!=expected_events:raise ValueError('raw sample counts differ from complete guest-code decoding')
 if counts['pfn_in']!=counts['pfn_out'] or not all(pages.values()):raise ValueError('missing perSandbox COW evidence')
 if direct and counts['steal_in']!=counts['steal_out']:raise ValueError('unpaired direct guest-write evidence')
 if not 0<len(selected)<=4096:raise ValueError('invalid candidate count; no threshold adjustment or trimming')
 payload='CUBE_COW_DIAG_V1 4096\n'+''.join(f'{g:x}\n' for g in selected);target=root/'selected.pages';target.write_text(payload);summary['selected_sha256']=hashlib.sha256(target.read_bytes()).hexdigest();(root/'summary.json').write_text(json.dumps(summary,indent=2)+'\n');return summary
