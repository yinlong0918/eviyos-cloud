#!/usr/bin/env python3
"""Full feature acceptance vs persistent sim farm (EVIYOS-VSIM01..04) on :6035.
Covers: media list, wifi push+readback, mp4 upload+transcode, lib download,
video push+pull byte-compare, OTA, draw, frame(投图), play/stop,
playback-while-transfer concurrency.
"""
import sys,time,json,os,threading,subprocess,urllib.request
exec(open('/root/DO_MLP/e2e_test.py').read().split('# ---------- persistent sim device')[0])
PORT=6035
DEVS=[f'EVIYOS-VSIM0{i}' for i in range(1,5)]
results=[]
def chk(name,cond,extra=''):
    results.append((name,bool(cond),extra))
    print(('PASS' if cond else 'FAIL'),name,extra[:160])

u='accept'+str(int(time.time()))
tok=api('/api/eviyos/auth/register',{'username':u,'password':'x12345678'})['token']
pend=api('/api/eviyos/pending-binds',tok=tok).get('binds',[])
latest={}
for b in pend: latest[b['device_id']]=b['code']
print('latest binds:',latest)
for d in DEVS:
    r=api('/api/eviyos/bind',{'code':latest[d]},tok)
    print('bind',d,r)
    chk(f'bind {d}',r.get('ok'))

def post_raw(path,data,tok):
    req=urllib.request.Request(f'http://{HOST}:{PORT}{path}',data=data,
        headers={'Authorization':'Bearer '+tok,'Content-Type':'application/octet-stream'},method='POST')
    try:
        r=urllib.request.urlopen(req,timeout=30); return json.loads(r.read())
    except Exception as e:
        try: return {'ok':False,'error':e.read()[:200].decode()}
        except Exception: return {'ok':False,'error':str(e)}

# ---------- 1. media list ----------
print('\n== media list ==')
dev_files={}
for d in DEVS:
    r=api(f'/api/eviyos/devices/{d}/media',tok=tok)
    files=[f['name'] for f in r.get('files',[])]
    dev_files[d]=set(files)
    chk(f'media {d}',r.get('ok') and len(files)>0,f'{len(files)} files: {files[:6]}')

# ---------- 2. wifi push + readback ----------
print('\n== wifi ==')
APSET=[{'ssid':'TestNet','pass':'pw123456'},{'ssid':'Backup5G','pass':'pw87654321'},{'ssid':'Lab2G','pass':'lablablab'}]
for d in DEVS:
    r=api(f'/api/eviyos/devices/{d}/wifi',{'aps':APSET},tok)
    chk(f'wifi push {d}',r.get('ok'),str(r)[:100])
time.sleep(1)
for d in DEVS:
    r=api(f'/api/eviyos/devices/{d}/cmd',{'cmd':'wifi_get'},tok)
    out=r.get('out','')
    got=None
    if 'WIFICFG' in out:
        try: got=json.loads(out.split('WIFICFG',1)[1].strip())
        except Exception: pass
    chk(f'wifi_get {d}',got and got.get('aps')==APSET,out[:140])

# ---------- 3. mp4 upload + transcode ----------
print('\n== upload/transcode ==')
fn='/tmp/accept_clip.mp4'
subprocess.run(['ffmpeg','-y','-f','lavfi','-i','testsrc=duration=1.0:size=320x80:rate=8','-pix_fmt','gray',fn],check=True,capture_output=True)
up=api('/api/eviyos/videos/upload',tok=tok,binary_file=({'fps':'8','name':'acceptclip'},fn))
chk('upload mp4',up.get('ok'),str(up)[:140])
vname=up.get('name','acceptclip')
vlist={v['name']:v for v in api('/api/eviyos/videos',tok=tok).get('videos',[])}
chk('in library',vname in vlist,str(vlist.get(vname))[:140])
frames=vlist.get(vname,{}).get('frames',0)
chk('transcoded frames>0',frames>0,f'frames={frames}')

# ---------- 4. library download ----------
dl=None
try:
    req=urllib.request.Request(f'http://{HOST}:{PORT}/videos/{vname}.bin')
    dl=urllib.request.urlopen(req,timeout=30).read()
except Exception as e:
    try: dl=urllib.request.urlopen(f'http://{HOST}:{PORT}/videos/{vname}',timeout=30).read()
    except Exception as e2: dl=None
chk('download .bin',dl and len(dl)==frames*25600,f'{len(dl) if dl else 0}B vs {frames*25600}B')

# ---------- 5. video push + pull ----------
print('\n== video push/pull ==')
ref=open('/root/DO_MLP/server/videos/plasma.bin','rb').read()
for d in DEVS:
    r=api(f'/api/eviyos/devices/{d}/video',{'name':'plasma'},tok)
    chk(f'push plasma {d}',r.get('ok'),str(r)[:120])
time.sleep(1)
for d in DEVS:
    pulled=api(f'/api/eviyos/devices/{d}/video-pull',{'name':'plasma'},tok,raw=True)
    chk(f'pull plasma {d}',pulled==ref,f'{len(pulled) if isinstance(pulled,bytes) else pulled}')
# push the uploaded clip too
r=api(f'/api/eviyos/devices/{DEVS[0]}/video',{'name':vname},tok)
chk(f'push {vname} VSIM01',r.get('ok'),str(r)[:120])

# ---------- 6. OTA ----------
print('\n== ota ==')
fw=api('/api/eviyos/firmwares',tok=tok)
vers=fw.get('firmwares') or fw.get('versions') or []
if isinstance(vers,list) and vers and isinstance(vers[0],dict): vers=[v.get('version') for v in vers]
chk('firmware list',len(vers)>0,str(vers))
ver=[v for v in vers if v and v!='1.5.0-farm'] or vers
ver=ver[0] if ver else '1.4.0'
r=api(f'/api/eviyos/devices/{DEVS[0]}/ota',{'version':ver},tok)
chk(f'ota push {ver}',r.get('ok'),str(r)[:120])
time.sleep(1)
ev=api(f'/api/eviyos/devices/{DEVS[0]}/events',tok=tok)
evs=json.dumps(ev)
chk('ota event logged','ota' in evs,evs[:160])

# ---------- 7. draw + frame ----------
print('\n== draw/frame ==')
ops=[{'op':'clear','v':0},{'op':'line','x0':0,'y0':0,'x1':319,'y1':79,'v':200},
     {'op':'rect','x':10,'y':10,'w':50,'h':30,'v':255,'fill':True},
     {'op':'circle','x':160,'y':40,'r':20,'v':120},
     {'op':'text','x':5,'y':60,'text':'HI','size':2,'v':255}]
r=api(f'/api/eviyos/devices/{DEVS[0]}/draw',{'ops':ops},tok)
chk('draw 5 ops',r.get('ok'),str(r)[:120])
r=api(f'/api/eviyos/devices/{DEVS[0]}/draw',{'ops':[{'op':'px','x':0,'y':0,'v':1}]*513},tok)
chk('draw 513 ops rejected',not r.get('ok') and 'many' in str(r),str(r)[:120])
frame=bytes([i%256 for i in range(25600)])
r=post_raw(f'/api/eviyos/devices/{DEVS[0]}/frame',frame,tok)
chk('frame 投图 25600B',r.get('ok'),str(r)[:120])

# ---------- 8. play / stop ----------
print('\n== play/stop ==')
r=api(f'/api/eviyos/devices/{DEVS[0]}/cmd',{'cmd':'play','arg':'plasma'},tok)
chk('play plasma',r.get('ok'),r.get('out','')[:120])
r=api(f'/api/eviyos/devices/{DEVS[0]}/cmd',{'cmd':'stop'},tok)
chk('stop',r.get('ok'),r.get('out','')[:120])

# ---------- 9. concurrency: play + push + pull + draw + frame ----------
print('\n== concurrency ==')
d1,d2=DEVS[0],DEVS[1]
errs=[]
def run(tag,fn):
    try:
        r=fn()
        if isinstance(r,dict) and not r.get('ok'): errs.append(f'{tag}:{str(r)[:100]}')
        elif isinstance(r,bytes) and len(r)<1000: errs.append(f'{tag}:short {len(r)}B')
    except Exception as e: errs.append(f'{tag}:{e}')
# start playback
api(f'/api/eviyos/devices/{d1}/cmd',{'cmd':'play','arg':'plasma'},tok)
api(f'/api/eviyos/devices/{d2}/cmd',{'cmd':'play','arg':'plasma'},tok)
ths=[
    threading.Thread(target=run,args=('pushA',lambda:api(f'/api/eviyos/devices/{d1}/video',{'name':vname},tok))),
    threading.Thread(target=run,args=('pushB',lambda:api(f'/api/eviyos/devices/{d2}/video',{'name':'plasma'},tok))),
    threading.Thread(target=run,args=('pullB',lambda:api(f'/api/eviyos/devices/{d2}/video-pull',{'name':'fire'},tok,raw=True))),
    threading.Thread(target=run,args=('drawA',lambda:api(f'/api/eviyos/devices/{d1}/draw',{'ops':ops},tok))),
    threading.Thread(target=run,args=('frameA',lambda:post_raw(f'/api/eviyos/devices/{d1}/frame',frame,tok))),
    threading.Thread(target=run,args=('cmdA',lambda:api(f'/api/eviyos/devices/{d1}/cmd',{'cmd':'videos'},tok))),
]
for t in ths:t.start()
for t in ths:t.join()
chk('concurrent ops all ok',not errs,'; '.join(errs))
# verify pushed file on VSIM01 intact after concurrency
time.sleep(1)
pulled=api(f'/api/eviyos/devices/{d1}/video-pull',{'name':vname},tok,raw=True)
chk('post-concurrency pull intact',pulled==dl,f'{len(pulled) if isinstance(pulled,bytes) else pulled}')
api(f'/api/eviyos/devices/{d1}/cmd',{'cmd':'stop'},tok)
api(f'/api/eviyos/devices/{d2}/cmd',{'cmd':'stop'},tok)

npass=sum(1 for _,c,_ in results if c)
print(f'\n===== {npass}/{len(results)} checks PASS =====')
for n,c,x in results:
    if not c: print('FAILED:',n,x[:160])
