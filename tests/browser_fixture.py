"""Render the actual embedded console with isolated fake APIs; no real credentials."""
from pathlib import Path
s=(Path(__file__).resolve().parents[1]/'static/index.html').read_text()
mock=r'''
<script>
localStorage.setItem('eviyos_lang','zh');
window.testCalls=[];window.testFailure='';window.confirm=()=>true;
window.testDevice={device_id:'EVIYOS-001122334455',fw:'1.3.3',capabilities:['sync_playback_v1','https_sd_download_v1'],hardware_version:'1.0.0',hardware_profile:'legacy',online:true,transport:'mqtt',bound_me:true,simulated:false};
const release={id:'ftest',version:'1.3.4',hardware_version:'1.0.0',hardware_profile:'legacy',size:1234,md5:'testmd5',sha256:'testsha',hardware_source:'embedded'};
window.simDevices=[1,2,3,4].map(i=>({...testDevice,device_id:'EVIYOS-VSIM0'+i,fw:'1.5.0-farm',transport:'websocket',simulated:true}));
window.mockBatches=[];window.mockTasks={};
window.fetch=async(path,o={})=>{testCalls.push({path,method:o.method||'GET',body:typeof o.body==='string'?JSON.parse(o.body):null});let d={ok:true};
if(path.endsWith('/all-devices')||path.endsWith('/devices'))d.devices=[testDevice,{...testDevice,device_id:'EVIYOS-001122334456'},...simDevices];
else if(path.endsWith('/media'))d={ok:true,complete:false,truncated:true,files:[{name:'TEST 01.BIN',src:'sd',playing:false}]};
else if(path==='/api/eviyos/sync-play')d={ok:true,session:{id:'sync-test',state:'preparing',file:'TEST 01.BIN',devices:{}}};
else if(path.includes('/sync-play/'))d={ok:true,session:{id:'sync-test',state:path.endsWith('/stop')?'stopped':'armed',file:'TEST 01.BIN',devices:{}}};
else if(path.endsWith('/cmd'))d={ok:true,out:'VSTAT: state=PLAYING'};
else if(path==='/api/eviyos/ota/firmwares')d=o.method==='POST'?{ok:true,firmware:release}:{ok:true,firmwares:[release]};
else if(path==='/api/eviyos/ota/overview')d={ok:true,devices:[testDevice,{...testDevice,device_id:'EVIYOS-001122334456'},...simDevices].map(x=>({device_id:x.device_id,kind:x.simulated?'simulation':'native',current_version:x.fw,latest_task:mockTasks[x.device_id]||null})),batches:mockBatches,simulation_versions:['1.5.1-farm','1.5.2-farm']};
else if(path==='/api/eviyos/ota/batches'){
 const input=JSON.parse(o.body),results=input.device_ids.map(id=>({device_id:id,state:input.preview?'ready':'succeeded',task:input.preview?undefined:{id:'t'+id,device_id:id,status:'succeeded',from_version:id.includes('VSIM')?'1.5.0-farm':'1.3.3',target_version:input.version||release.version,updated_at:1800000000,progress:100,kind:input.kind}}));
 const id='batch'+(mockBatches.length+1);if(!input.preview){for(const x of results)mockTasks[x.device_id]=x.task;mockBatches.unshift({id,kind:input.kind,created_at:1800000000,results});}
 d={ok:true,batch_id:id,results};}

else if(path.includes('/ota/batches/'))d={ok:true,results:[{device_id:testDevice.device_id,state:'succeeded'}]};
else if(path.endsWith('/media-download'))d={ok:true,task:{id:'mtest',state:'succeeded',received:25616,asset:{size:25616,filename:'V1234567.BIN'}}};
else if(path.endsWith('/ota-task'))d={ok:true,task:{id:'otest',status:'pending'}};
else if(path.endsWith('/ota-tasks')){const id=decodeURIComponent(path.split('/').at(-2));d={ok:true,tasks:[mockTasks[id],{device_id:id,status:'failed',from_version:'1.5.0-farm',target_version:'1.5.1-farm',updated_at:1700000000,sample:true,error:'示例：模拟下载失败'}].filter(Boolean)};}
else if(path.endsWith('/firmwares'))d.firmwares=[];
else if(path.endsWith('/videos'))d.videos=[{name:'test',frames:1,fps:25}];
else if(path.endsWith('/pending-binds'))d.binds=[{device_id:'EVIYOS-001122334455',code:'123456',expires_in:600}];
return {ok:true,status:200,json:async()=>d};};
window.addEventListener('error',e=>{window.testFailure=e.message});
window.addEventListener('unhandledrejection',e=>{window.testFailure=String(e.reason)});
</script>
'''
s=s.replace('<script>',mock+'\n<script>',1)
s=s.replace("let token=localStorage.getItem('eviyos_tok')||'', user=localStorage.getItem('eviyos_user')||'';","let token='test-only',user='test-user';")
checks=r'''
<script>
(async()=>{
const wait=()=>new Promise(r=>setTimeout(r,80));const assert=(p,m)=>{if(!p)throw Error(m)};
try{
await wait();assert(!testFailure,'JS runtime error: '+testFailure);
const choose=ids=>{document.querySelectorAll('#devs .gc').forEach(c=>{c.checked=ids.includes(c.dataset.id);c.dispatchEvent(new Event('change'));});};
choose([testDevice.device_id,'EVIYOS-001122334456']);
assert(document.querySelectorAll('#realOTAPanel input[type=checkbox]').length===1,'unexpected separate OTA selection checkboxes');

assert(document.getElementById('ctlDev').value===testDevice.device_id,'real online device not selected');
const button=document.querySelector('[data-k="vstat"]');assert(!button.disabled,'vstat incorrectly disabled');button.click();await wait();
assert(document.getElementById('ctlFeedback').textContent.includes('VSTAT: state=PLAYING'),'no inline command result');
assert(testCalls.some(x=>x.path.includes(testDevice.device_id+'/cmd')&&x.body.cmd==='vstat'),'no command request');
assert(document.querySelector('[data-k="test 9"]').disabled,'unsupported test pattern enabled');
assert(document.querySelector('[data-k="reboot"]').disabled,'unsupported reboot enabled');
Object.defineProperty(document.getElementById('otaBin'),'files',{value:[new File(['test'],'test.bin')],configurable:true});
document.getElementById('otaUpload').click();await wait();assert(document.getElementById('otaUploadStatus').textContent.includes('上传成功'),'upload feedback missing');
document.getElementById('otaAssign').click();await wait();assert(testCalls.some(x=>x.path==='/api/eviyos/ota/batches'&&x.body?.preview===false&&x.body?.release_id==='ftest'&&x.body.device_ids.length===2),'native OTA targets wrong');
document.getElementById('btnDevVids').click();await wait();
assert(document.getElementById('devVidStat').textContent.includes('截断'),'missing partial-list warning');
assert(document.getElementById('syncFile').value==='TEST 01.BIN','filename not populated');
assert(!document.getElementById('syncStart').disabled,'sync disabled for two capable devices');
document.getElementById('syncStart').click();await wait();
assert(testCalls.some(x=>x.path==='/api/eviyos/sync-play'&&x.body.device_ids.length===2&&x.body.file==='TEST 01.BIN'),'wrong sync group or file');
document.getElementById('syncStop').click();await wait();assert(testCalls.some(x=>x.path==='/api/eviyos/sync-play/sync-test/stop'),'sync stop not sent');
choose(['EVIYOS-VSIM01']);
const pkg=document.getElementById('otaRelease');pkg.value='sim:1.5.1-farm';pkg.dispatchEvent(new Event('change'));
assert(document.getElementById('otaDevices').rows.length===1,'single selection not reused');
document.getElementById('otaAssign').click();await wait();await wait();
const single=testCalls.filter(x=>x.path==='/api/eviyos/ota/batches'&&x.body?.preview===false).at(-1);
assert(single.body.kind==='simulation'&&single.body.device_ids.join()==='EVIYOS-VSIM01','single sim selection wrong');
const singleBatch=document.getElementById('otaBatchSelect').value;
choose(simDevices.map(x=>x.device_id));pkg.value='sim:1.5.2-farm';pkg.dispatchEvent(new Event('change'));
assert(document.getElementById('otaDevices').rows.length===4,'four device selection not reused');
document.getElementById('otaAssign').click();await wait();await wait();
const batch=testCalls.filter(x=>x.path==='/api/eviyos/ota/batches'&&x.body?.preview===false).at(-1);
assert(batch.body.device_ids.length===4&&batch.body.version==='1.5.2-farm','four sim batch wrong');
const batchID=document.getElementById('otaBatchSelect').value;
choose(['EVIYOS-VSIM02']);await refreshOTAOverview();
assert(document.getElementById('otaDevices').rows.length===1,'selection table stale');
assert(document.querySelectorAll('#otaTaskStatus tbody tr').length===4&&document.getElementById('otaBatchSelect').value===batchID,'selection altered submitted batch');
document.querySelector('.otaHistoryButton').click();await wait();assert(document.getElementById('otaHistory').textContent.includes('示例历史'),'sample history not labelled');
const batches=document.getElementById('otaBatchSelect');batches.value=singleBatch;batches.dispatchEvent(new Event('change'));await refreshOTAOverview();
assert(batches.value===singleBatch&&document.querySelectorAll('#otaTaskStatus tbody tr').length===1,'old batch selection not retained');
choose([testDevice.device_id,'EVIYOS-001122334456']);

assert(testCalls.some(x=>x.path==='/api/eviyos/ota/batches'&&x.body.preview===true),'batch preflight missing');
assert(testCalls.some(x=>x.path==='/api/eviyos/ota/batches'&&x.body.preview===false&&x.body.request_id),'batch submission missing idempotency key');
document.querySelector('#vidList>div button').click();await wait();
assert(testCalls.some(x=>x.path.endsWith('/media-download')&&x.method==='POST'&&x.body.name==='test'&&x.body.play_after===false),'physical SD download missing or unexpected autoplay');
testDevice.online=false;refresh();await wait();assert(document.querySelector('[data-k="vstat"]').disabled,'offline commands enabled');
document.getElementById('btnLogout').click();assert(!document.getElementById('otaTaskTarget').textContent.includes('EVIYOS-'),'logout retained device selection');assert(!document.getElementById('otaTaskStatus').textContent.includes('EVIYOS-'),'logout retained batch');assert(!testFailure,'JS runtime error: '+testFailure);document.body.setAttribute('data-browser-test','PASS');
}catch(e){document.body.setAttribute('data-browser-test','FAIL '+e.message)}
})();
</script>
'''
s=s.replace('</body>',checks+'</body>')
Path('/private/tmp/eviyos-console-browser-test.html').write_text(s)
