// 6035 real-device board. The legacy simulator pad and controls remain separate.
(() => {
  if (location.port !== '6035' && !window.liveTest) return;
  const panel = document.createElement('section');
  panel.className = 'panel';
  panel.id = 'liveBoard';
  panel.innerHTML = `
    <style>
    #liveBoard{--accent:#63ddcb;padding:18px;background:linear-gradient(125deg,#142136,#131b30);border-color:#2b465c}
    #liveBoard h2{font:600 17px system-ui;color:#f1f6ff;letter-spacing:.04em}
    #liveBoard .row{gap:8px;margin-bottom:12px}
    #liveBoard small,#liveBoard output{color:#a9bbd4;font-size:12px}
    #liveBoard .badge{color:var(--accent);font-size:11px;letter-spacing:.08em}
    #liveBoard .spacer{flex:1}
    #liveBoard canvas{width:100%;aspect-ratio:4;display:block;background:#000;touch-action:none;image-rendering:pixelated;cursor:crosshair;outline:1px solid #43526c;border-radius:4px;margin:16px 0}
    #liveBoard input{accent-color:var(--accent);max-width:100%}
    #liveBoard label{display:inline-flex;align-items:center;gap:5px;color:#b8c8de}
    #liveBoard [aria-pressed=true],#liveBegin{background:var(--accent);color:#08202a;border-color:transparent;font-weight:600}
    #liveBoard button:disabled{opacity:.45;cursor:default}
    #liveBoard .target{border:1px solid #344b64;border-radius:5px;padding:7px 10px}
    #liveBoard #liveDevices:empty:after{content:"暂无支持实时投影的设备 · 请连接已绑定的 1.3.8 测试设备";font:13px system-ui;color:#a9bbd4}
    #liveMetrics{white-space:pre-wrap;overflow-wrap:anywhere;line-height:1.7}
    #liveBoard #liveStatus{color:var(--accent);font:13px system-ui}
    @media(max-width:650px){#liveBoard{padding:12px}#liveBoard button{padding:7px}#liveBoard input[type=range]{width:90px}}
    </style>
    <span class="drag" aria-hidden="true">⠿</span>
    <div class="row"><h2>实时画板</h2><span class="badge">320 × 80 · GRAY8</span>
      <span class="spacer"></span><span id="liveStatus" role="status">本地预览</span></div>
    <div id="liveDevices" class="row"></div>
    <div class="row" id="liveTools"></div>
    <div class="row">
      <label>粗细 <input type="range" id="liveSize" min="1" max="24" value="3"><output id="livePx">3 px</output></label>
      <label>灰度 <input type="range" id="liveGray" min="0" max="255" value="192"><output id="liveV">192</output></label>
      <span class="spacer"></span><button id="liveUndo">撤销</button><button id="liveRedo">重做</button><button id="liveClear">清屏</button>
    </div>
    <canvas width="320" height="80" id="liveCanvas" aria-label="实时投影灰度画布"></canvas>
    <div class="row"><input id="liveText" type="text" maxlength="64" placeholder="输入文字后点画布放置" aria-label="画板文字">
      <label>字号 <input type="number" min="8" max="80" value="38" style="width:66px" id="liveFont"></label>
      <button id="liveImport">导入图片</button><input id="liveFile" type="file" accept="image/png,image/jpeg,image/webp" hidden></div>
    <div class="row"><button id="liveBegin">开始实时投影</button><button id="liveEnd" disabled>停止并恢复播放</button>
      <small>同一画面 · 最多 8 台 · 抬笔保持</small></div>
    <output id="liveMetrics"></output>`;
  $('panels').prepend(panel);
  const canvas=$('liveCanvas'), ctx=canvas.getContext('2d',{alpha:false,willReadFrequently:true});
  const W=320,H=80, history=[], redo=[], selected=new Set(), metrics=new Map(), sent=new Map();
  let tool=2, stroke=null, dirty=8, previous=null, seq=0, ws=null, ready=false, running=false, retry=0, reconnect, identity='';
  const snapshot=()=>ctx.getImageData(0,0,W,H);
  const status=t=>$('liveStatus').textContent=t;
  function controls(){
    $('liveBegin').disabled=running||!selected.size||!token;
    $('liveEnd').disabled=!running;
    $('liveUndo').disabled=!history.length;
    $('liveRedo').disabled=!redo.length;
    panel.querySelectorAll('.target input').forEach(c=>c.disabled=running||c.dataset.off==='1');
  }
  function checkpoint(){
    const image=snapshot();history.push(image);if(history.length>32)history.shift();
    redo.length=0;controls();return image;
  }
  function black(){ctx.fillStyle='#000';ctx.fillRect(0,0,W,H);}
  function devices(rows){
    const list=rows.filter(d=>d.transport==='mqtt'&&!d.simulated&&d.capabilities?.includes('live_ws_v1'));
    for(const id of selected)if(!list.some(d=>d.device_id===id&&d.online)){stop('设备离线或权限变化');selected.delete(id);}
    $('liveDevices').replaceChildren();
    for(const d of list){
      const label=document.createElement('label'), c=document.createElement('input');
      label.className='target';c.type='checkbox';c.dataset.off=d.online?'0':'1';c.checked=selected.has(d.device_id);
      c.onchange=()=>{
        if(c.checked&&selected.size>=8){c.checked=false;status('最多选择 8 台');return;}
        if(c.checked)selected.add(d.device_id);else selected.delete(d.device_id);
        controls();
      };
      label.append(c,d.device_id+(d.online?'':' · 离线'));$('liveDevices').append(label);
    }
    controls();
  }
  const tools=[[2,'画笔'],[5,'橡皮擦'],[9,'直线'],[3,'矩形'],[4,'圆形'],[7,'文字']];
  function choose(id){
    tool=id;
    for(const b of $('liveTools').children)b.setAttribute('aria-pressed',String(+b.dataset.tool===id));
  }
  for(const [id,name] of tools){
    const b=document.createElement('button');b.dataset.tool=id;b.textContent=name;b.onclick=()=>choose(id);$('liveTools').append(b);
  }
  choose(2);black();controls();
  $('liveText').onfocus=()=>choose(7);
  $('liveSize').oninput=e=>$('livePx').value=e.target.value+' px';
  $('liveGray').oninput=e=>$('liveV').value=e.target.value;
  function pos(e){
    const box=canvas.getBoundingClientRect();
    return [Math.max(0,Math.min(W-1,Math.floor((e.clientX-box.left)*W/box.width)))+.5,
            Math.max(0,Math.min(H-1,Math.floor((e.clientY-box.top)*H/box.height)))+.5];
  }
  function paint(e){
    if(!stroke||e.pointerId!==stroke.id)return;
    const [x,y]=pos(e), [a,b]=stroke.last, op=stroke.tool;
    if(op===7||op===9||op===3||op===4)ctx.putImageData(stroke.base,0,0);
    ctx.beginPath();
    if(op===7){
      ctx.font='600 '+Math.min(80,Math.max(8,+$('liveFont').value))+'px sans-serif';
      ctx.textBaseline='middle';ctx.fillText($('liveText').value,x,y,W-x);
    }else if(op===3){ctx.strokeRect(a,b,x-a,y-b);}
    else if(op===4){ctx.arc(a,b,Math.hypot(x-a,y-b),0,2*Math.PI);ctx.stroke();}
    else{
      if(a===x&&b===y){ctx.arc(x,y,ctx.lineWidth/2,0,2*Math.PI);ctx.fill();}
      else{ctx.moveTo(a,b);ctx.lineTo(x,y);ctx.stroke();}
      if(op!==9)stroke.last=[x,y];
    }
    dirty=op===9?2:op;
  }
  canvas.onpointerdown=e=>{
    if(stroke||e.button!==0)return;
    if(tool===7&&!$('liveText').value){$('liveText').focus();return;}
    canvas.setPointerCapture(e.pointerId);
    const v=tool===5?0:+$('liveGray').value;
    ctx.strokeStyle=ctx.fillStyle='rgb('+v+','+v+','+v+')';ctx.lineWidth=+$('liveSize').value;ctx.lineCap=ctx.lineJoin='round';
    stroke={tool,id:e.pointerId,base:checkpoint(),last:pos(e)};
    paint(e);if(tool===2)dirty=1;
  };
  canvas.onpointermove=paint;
  canvas.onpointerup=e=>{if(stroke?.id===e.pointerId){if(tool!==7)paint(e);stroke=null;}};
  canvas.onlostpointercapture=canvas.onpointercancel=e=>{if(stroke?.id===e.pointerId)stroke=null;};
  function restore(from,to){if(from.length){to.push(snapshot());ctx.putImageData(from.pop(),0,0);dirty=8;controls();}}
  $('liveUndo').onclick=()=>restore(history,redo);$('liveRedo').onclick=()=>restore(redo,history);
  $('liveClear').onclick=()=>{checkpoint();black();dirty=6;};
  $('liveImport').onclick=()=>$('liveFile').click();
  $('liveFile').onchange=async e=>{
    const file=e.target.files[0];e.target.value='';if(!file)return;
    try{
      if(file.size>12*1024*1024)throw Error('图片超过 12 MB');
      const image=await createImageBitmap(file);
      checkpoint();black();
      const k=Math.min(W/image.width,H/image.height),w=image.width*k,h=image.height*k;
      ctx.drawImage(image,(W-w)/2,(H-h)/2,w,h);image.close();
      const img=snapshot(),p=img.data;
      for(let i=0;i<p.length;i+=4)p[i]=p[i+1]=p[i+2]=Math.round(.299*p[i]+.587*p[i+1]+.114*p[i+2]);
      ctx.putImageData(img,0,0);dirty=8;
    }catch(error){status('图片读取失败 · '+error.message);}
  };
  function flush(){
    if(!ready||!dirty||ws?.readyState!==1||ws.bufferedAmount>52000)return;
    const data=snapshot().data, frame=new Uint8Array(W*H), full=!previous||dirty===8||dirty===6;
    let left=W,top=H,right=-1,bottom=-1;
    for(let i=0;i<frame.length;i++){
      frame[i]=data[i*4];
      if(full||frame[i]!==previous[i]){
        const x=i%W,y=Math.floor(i/W);
        left=Math.min(left,x);right=Math.max(right,x);top=Math.min(top,y);bottom=Math.max(bottom,y);
      }
    }
    const op=previous?dirty:8;dirty=0;
    if(right<0)return;
    const w=right-left+1,h=bottom-top+1, packet=new Uint8Array(16+w*h),view=new DataView(packet.buffer);
    packet.set([69,76,1,op]);view.setUint32(4,++seq);
    [left,top,w,h].forEach((v,i)=>view.setUint16(8+i*2,v));
    for(let y=0;y<h;y++){const i=(top+y)*W+left;packet.set(frame.subarray(i,i+w),16+y*w);}
    sent.set(seq,performance.now());sent.delete(seq-256);
    ws.send(packet);previous=frame;
  }
  function stop(reason='本地预览'){
    running=ready=false;clearTimeout(reconnect);
    const old=ws;ws=null;
    if(old?.readyState===1)old.send(JSON.stringify({type:'live_stop'}));
    old?.close();metrics.clear();sent.clear();$('liveMetrics').textContent='';
    status(reason);controls();
  }
  function connect(){
    if(!running||identity!==token){stop();return;}
    status('连接测试服…');
    const socket=ws=new WebSocket('wss://de.genlyn.com/test/ws/live/client');
    socket.onopen=()=>{if(ws===socket)socket.send(JSON.stringify({type:'live_start',token,device_ids:[...selected]}));};
    socket.onmessage=e=>{
      if(ws!==socket)return;
      const m=JSON.parse(e.data);
      if(m.type==='error'){stop(m.state==='device_stop'?'设备已停止投影，请检查显示模式或硬件':m.state==='busy'?'设备已有画板占用':'设备离线、版本或授权不匹配');return;}
      if(m.type==='live_start'){
        ready=true;previous=null;seq=0;dirty=8;sent.clear();metrics.clear();retry=0;
        status('已连接 · 等待设备确认');flush();return;
      }
      if(!selected.has(m.device_id))return;
      const now=performance.now(),row=metrics.get(m.device_id)||{acks:[]};
      row.state=m.state;
      if(m.state==='displayed'){
        row.acks.push(now);row.last=m.seq;
        row.ms=sent.has(m.seq)?Math.round(now-sent.get(m.seq)):null;
      }
      metrics.set(m.device_id,row);render();
    };
    socket.onclose=()=>{
      if(ws!==socket)return;
      ready=false;ws=null;
      if(running){status('连接中断 · 正在重连');reconnect=setTimeout(connect,Math.min(10000,1000*2**retry++));}
    };
  }
  function render(){
    if(!ready)return;
    let count=0;
    const rows=[...selected].map(id=>{
      const row=metrics.get(id);
      if(!row)return id+' · 等待设备连接';
      if(row.state!=='displayed')return id+' · '+({connected:'等待首帧',disconnected:'已断开，等待重连',wake_failed:'唤醒失败'}[row.state]||row.state);
      count++;row.acks=row.acks.filter(t=>performance.now()-t<1000);
      return id+' · 第 '+row.last+' 帧 · 更新 '+row.acks.length+' fps · 确认往返 '+(row.ms??'—')+' ms';
    });
    status('已确认显示 '+count+' / '+selected.size);$('liveMetrics').textContent=rows.join('\n');
  }
  $('liveBegin').onclick=()=>{if(!selected.size||!token||running)return;identity=token;running=true;controls();connect();};
  $('liveEnd').onclick=()=>stop();
  setInterval(flush,34);setInterval(render,500);
  setInterval(()=>{if(ready&&ws?.readyState===1)ws.send('{"type":"ping"}');},3000);
  window.addEventListener('pagehide',()=>stop());
  window.liveBoard={devices,reset(){stop();selected.clear();devices([]);history.length=redo.length=0;black();controls();}};
  devices([...$('ctlDev').options].map(o=>deviceMetadata.get(o.value)).filter(Boolean));
})();
