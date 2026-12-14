let scrollSession=null;

function startScrollSelection(video,stream){
  const s=scrollSession={
    video,stream,width:video.videoWidth,height:video.videoHeight,
    pages:0,overlaps:0,reading:false,active:false,
    controller:new AbortController()
  };
  const track=stream.getVideoTracks()[0];
  track.addEventListener('ended',()=>{
    if(scrollSession===s)finishScroll('窗口共享已结束。');
  },{signal:s.controller.signal});
  s.timeout=setTimeout(()=>finishScroll('框选超时，已停止共享。'),90000);
  $('scrollPanel').hidden=false;
  $('scrollBegin').hidden=false;
  $('scrollProgress').textContent='窗口共享中 · 等待框选';
  $('scrollState').textContent='从最近的消息开始，框住左右两侧的聊天气泡，避开侧栏、标题和输入框。';
  screenNotice('已取得窗口画面，尚未识别。请保持在同一个会话中。');
  $('scrollPanel').scrollIntoView({block:'start'});
}

function closeScroll(){
  const s=scrollSession;
  if(!s)return;
  scrollSession=null;
  clearTimeout(s.timeout);clearInterval(s.poll);
  s.controller.abort();
  s.stream.getTracks().forEach(t=>t.stop());
  if(screenStream===s.stream)screenStream=null;
  s.video.srcObject=null;s.video.remove();
  for(const canvas of [s.crop,s.probe]){
    if(canvas)canvas.width=canvas.height=1;
  }
  $('scrollPanel').hidden=true;
}

function finishScroll(reason='',warn=false){
  const s=scrollSession;
  if(!s)return;
  const pending=s.reading?'最后一屏尚未识别完，未计入。':'';
  closeScroll();
  screenBusy=false;
  clearScreenImage();
  const result=s.pages?`已合并 ${s.pages} 屏，共 ${screenDraft.length} 条，重叠 ${s.overlaps} 条。`:'没有添加消息。';
  screenNotice(`共享已停止。${reason}${pending}${result}`,warn);
  if(screenDraft.length)renderScreenRows();
  updateScreenControls();
  if($('p-data').classList.contains('active'))$('screenStatus').scrollIntoView({block:'start'});
}

// Compare consecutive pages in reading order. An isolated "OK", or a run
// of identical bubbles, is not enough evidence to join two screens.
function joinOlderPage(older,history){
  if(!history.length)return {rows:older,overlap:0};
  const same=(a,b)=>a.side===b.side&&a.body===b.body;
  const matches=[];
  for(let n=Math.min(older.length,history.length);n>=2;n--){
    const edge=older.slice(-n);
    if(!edge.every((row,i)=>row.side&&same(row,history[i])))continue;
    if(new Set(edge.map(row=>row.body)).size<2)continue;
    matches.push(n);
  }
  if(matches.length!==1)return null;
  const overlap=matches[0];
  return {rows:older.slice(0,older.length-overlap).concat(history),overlap};
}

function beginScroll(){
  const s=scrollSession;
  if(!s||s.active||!screenCrop||!screenFrame||screenBusy||pasteBusy)return;
  s.active=true;
  screenBusy=true;
  const {x,y,w,h}=screenCrop;
  s.crop=document.createElement('canvas');
  s.crop.width=w;s.crop.height=h;
  s.probe=document.createElement('canvas');
  s.probe.width=180;s.probe.height=120;
  s.thumb=s.probe.getContext('2d',{willReadFrequently:true});
  s.context=s.crop.getContext('2d');
  s.context.drawImage(screenFrame,x,y,w,h,0,0,w,h);
  const scaleX=s.width/screenFrame.width,scaleY=s.height/screenFrame.height;
  s.source=[x*scaleX,y*scaleY,w*scaleX,h*scaleY];
  clearScreenImage();
  clearTimeout(s.timeout);
  s.timeout=setTimeout(()=>finishScroll('本次已达 5 分钟。'),300000);
  s.lastChange=Date.now();
  $('scrollBegin').hidden=true;
  screenNotice('连续识别中。请在同一个微信会话里慢慢往上翻，每屏停留约 2 秒，保留至少两条不同的完整消息重叠。');
  updateScreenControls();
  s.poll=setInterval(()=>sampleScroll(s),250);
  s.thumb.drawImage(s.crop,0,0,180,120);
  s.accepted=s.thumb.getImageData(0,0,180,120).data;
  readScrollPage(s);
}

// Only the cropped thumbnail is sampled. Wait for motion to settle before
// copying a full-resolution crop to the local recognizer.
function scrollChanged(a,b){
  if(!a||!b)return true;
  let changes=0;
  for(let i=0;i<a.length;i+=4){
    if(Math.abs(a[i]-b[i])+Math.abs(a[i+1]-b[i+1])+Math.abs(a[i+2]-b[i+2])>48&&++changes>35)return true;
  }
  return false;
}
function sampleScroll(s){
  if(s!==scrollSession)return;
  const t=Date.now();
  if(t-s.lastChange>=60000){finishScroll('一分钟没有识别到新增内容。');return;}
  if(s.video.videoWidth!==s.width||s.video.videoHeight!==s.height){
    finishScroll('窗口尺寸发生变化，请重新框选。',true);return;
  }
  if(s.reading||s.video.readyState<2)return;
  try{
    s.thumb.drawImage(s.video,...s.source,0,0,180,120);
    const sample=s.thumb.getImageData(0,0,180,120).data;
    if(!scrollChanged(s.accepted,sample)){s.candidate=null;return;}
    if(scrollChanged(s.candidate,sample)){
      s.candidate=sample;s.stillSince=t;return;
    }
    if(t-s.stillSince<600)return;
    s.context.drawImage(s.video,...s.source,0,0,s.crop.width,s.crop.height);
    s.accepted=sample;s.candidate=null;
    readScrollPage(s);
  }catch{
    finishScroll('无法继续取得所选区域。',true);
  }
}
async function readScrollPage(s){
  s.reading=true;
  $('scrollProgress').textContent=`共享中 · 识别第 ${s.pages+1} 屏`;
  $('scrollState').textContent=`已收 ${screenDraft.length} 条。请稍候。`;
  try{
    const page=await recognizeScreenCrop(s.crop,s.controller.signal);
    if(s!==scrollSession)return;
    s.reading=false;
    const joined=joinOlderPage(page,screenDraft);
    if(!joined){
      finishScroll('这一屏和上一屏没有可靠的重叠，已排除这一屏。请核对最早一条。',true);return;
    }
    if(joined.rows.length>500){
      finishScroll('加入这一屏会超过 500 条，已排除这一屏。',true);return;
    }
    if(joined.rows.length>screenDraft.length){
      screenDraft=joined.rows;
      s.pages++;s.overlaps+=joined.overlap;s.lastChange=Date.now();
    }
    $('scrollProgress').textContent=`共享中 · 已收 ${s.pages} 屏 · ${screenDraft.length} 条`;
    $('scrollState').textContent=`已合并 ${s.overlaps} 条重叠消息。可继续往上翻，或停止共享后核对。`;
    if(screenDraft.length===500)finishScroll('本次已达 500 条。');
  }catch(error){
    if(s!==scrollSession)return;
    s.reading=false;
    finishScroll(error.message,true);
  }
}

function downloadScreenSummary(){
  if(!pasteData||importMode!=='screen'||!$('screenReviewed').checked)return;
  const canvas=document.createElement('canvas');
  canvas.width=1000;canvas.height=640;
  const ctx=canvas.getContext('2d');
  ctx.fillStyle='#f5fafb';ctx.fillRect(0,0,1000,640);
  function write(text,x,y,size,ink='#193844',bold=false){
    ctx.fillStyle=ink;ctx.font=`${bold?600:400} ${size}px "Microsoft YaHei", sans-serif`;
    ctx.fillText(text,x,y);
  }
  write('微信聊天统计',62,80,34,'#193844',true);
  write('所选聊天片段',742,80,25,'#426473');
  write(`${pasteData.rows.length} 条消息`,62,165,48,'#193844',true);
  write(`${pasteData.characters.toLocaleString('zh-CN')} 个文本字符`,526,165,36,'#193844',true);
  const self=pasteData.people.find(p=>p.name==='我');
  const metrics=[['消息条数',self?.count||0,pasteData.rows.length,'条'],['文本字符',self?.chars||0,pasteData.characters,'字']];
  metrics.forEach(([label,count,total,unit],i)=>{
    const y=243+162*i,ratio=total?count/total:0;
    write(label,62,y,24);
    ctx.fillStyle=total?'#e4a564':'#d3e1e5';ctx.fillRect(62,y+22,876,22);
    ctx.fillStyle='#248c89';ctx.fillRect(62,y+22,876*ratio,22);
    write(`我   ${count} ${unit}${total?`   ${(ratio*100).toFixed(1)}%`:''}`,62,y+91,25,'#146a68',true);
    ctx.textAlign='right';
    write(`对方   ${total-count} ${unit}${total?`   ${((1-ratio)*100).toFixed(1)}%`:''}`,938,y+91,25,'#9b571b',true);
    ctx.textAlign='left';
  });
  write('统计范围仅限本次核对的消息，不代表完整会话。',62,584,23,'#526d78');
  const link=document.createElement('a');
  link.download='微信聊天统计-聊天片段.png';link.href=canvas.toDataURL('image/png');link.click();
}
