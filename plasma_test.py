#!/usr/bin/env python3
import sys,time,json
exec(open('/root/DO_MLP/e2e_test.py').read().split('# ---------- persistent sim device')[0])
DEVS=json.loads(open('/tmp/e2e_devs.json').read())
u='plasma'+str(int(time.time()))
r=api('/api/eviyos/auth/register',{'username':u,'password':'x12345678'});tok=r['token']
for did,code in DEVS.items():
    print('bind',did,api('/api/eviyos/bind',{'code':code},tok))
ref=open('/root/DO_MLP/server/videos/plasma.bin','rb').read()
def retry(fn,tries=6,wait=7):
    last=None
    for _ in range(tries):
        last=fn();t=str(last)
        if isinstance(last,bytes) and len(last)>200:return last
        if not any(k in t for k in ('offline','link lost','timeout','502')):return last
        time.sleep(wait)
    return last
results=[]
for it in range(1,6):
    ok=True
    for dev in DEVS:
        d=retry(lambda:api(f'/api/eviyos/devices/{dev}/video',{'name':'plasma'},tok))
        good=isinstance(d,dict) and d.get('ok')
        print(f'r{it} push→{dev[-2:]}:', 'ok' if good else d);ok=ok and good
    time.sleep(2)
    for dev in DEVS:
        pulled=retry(lambda:api(f'/api/eviyos/devices/{dev}/video-pull',{'name':'plasma'},tok,raw=True),tries=4)
        good=pulled==ref
        print(f'r{it} pull←{dev[-2:]}:', 'BYTE-EXACT' if good else f'{len(pulled) if isinstance(pulled,bytes) else pulled}B vs {len(ref)}B');ok=ok and good
    results.append(ok)
    print(f'== round {it}:','PASS' if ok else 'FAIL')
print(f'===== {sum(results)}/5 rounds PASS =====')
