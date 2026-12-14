let importMode='screen',screenDraft=[],screenFrame=null,screenCrop=null,screenAnchor=null;
let screenGeneration=0,screenBusy=false,screenController=null,screenStream=null;

function currentChatInput(){
  return importMode==='screen'?{screen:screenDraft.map(row=>({...row}))}:{text:$('pasteText').value};
}
function chooseInputMode(mode){
  if(pasteBusy)return;
  if(importMode!==mode){
    clearScreenContent();
    $('pasteText').value='';
    invalidatePaste();
  }
  importMode=mode==='paste'?'paste':'screen';
  $('modeScreen').checked=importMode==='screen';
  $('modePaste').checked=importMode==='paste';
  $('screenPane').hidden=importMode!=='screen';
  $('pastePane').hidden=importMode!=='paste';
  $('pasteStatus').textContent=importMode==='screen'?'':'仅处理这次复制的内容，不会读取微信全部历史，也不会自动同步。';
  updateScreenControls();
}
function screenNotice(text,error=false){
  $('screenStatus').textContent=text;
  $('screenStatus').dataset.error=String(error);
}
function clearScreenImage(){
  if(screenFrame)screenFrame.width=screenFrame.height=1;
  screenFrame=null;screenCrop=null;screenAnchor=null;
  $('screenCanvas').width=$('screenCanvas').height=1;
  $('screenImage').hidden=$('screenWhole').hidden=true;
}
function clearScreenContent(){
  ++screenGeneration;
  closeScroll();
  screenStream?.getTracks().forEach(track=>track.stop());screenStream=null;
  screenController?.abort();screenController=null;
  clearScreenImage();
  screenBusy=false;screenDraft=[];
  $('screenRows').replaceChildren();
  $('screenEditor').hidden=true;
  $('screenReviewed').checked=false;
  screenNotice('选择微信窗口仅取一帧。连续翻页时，只识别你框选的聊天区域，停止前窗口保持共享。仅在本机处理，不能自动同步完整历史。');
  updateScreenControls();
}
function discardScreen(){
  if(pasteBusy)return;
  clearScreenContent();
  invalidatePaste();
}
function updateScreenControls(){
  const busy=screenBusy||pasteBusy;
  const locked=busy||!!scrollSession;
  $('screenCapture').disabled=$('screenScroll').disabled=locked;
  $('screenClipboard').disabled=locked;
  $('screenWhole').disabled=busy||!screenFrame;
  $('screenFile').disabled=locked;
  $('screenUpload').setAttribute('aria-disabled',String(locked));
  $('screenRecognize').hidden=!!scrollSession;
  $('scrollBegin').disabled=!screenCrop||busy;
  $('scrollFinish').disabled=!scrollSession;
  $('screenRecognize').disabled=busy||!screenCrop;
  $('screenCropReset').disabled=busy||!screenFrame||screenFrame.width<40||screenFrame.height<32;
  $('screenAdd').disabled=busy||screenDraft.length>=500;
  $('screenReviewed').disabled=busy;
  $('screenAnalyse').disabled=busy||!screenDraft.length||!$('screenReviewed').checked;
  $('screenDiscard').hidden=!!scrollSession||!(screenBusy||screenFrame||screenDraft.length||!$('screenEditor').hidden);
  $('screenDiscard').disabled=pasteBusy;
  $('modeScreen').disabled=$('modePaste').disabled=pasteBusy||!!scrollSession;
  for(const element of $('screenRows').querySelectorAll('input,textarea,select,button'))element.disabled=busy;
}
async function captureChatWindow(continuous=false){
  if(screenBusy||pasteBusy||scrollSession)return;
  if(!navigator.mediaDevices?.getDisplayMedia){
    screenNotice('当前浏览器没有窗口选择功能，请用 Chrome / Edge 打开，或选择聊天截图。',true);return;
  }
  discardScreen();
  const revision=screenGeneration;
  screenBusy=true;updateScreenControls();
  screenNotice('等待选择窗口，请在系统选择器的“窗口”中选择微信。');
  let stream,video,timer,handedOff=false;
  try{
    stream=await navigator.mediaDevices.getDisplayMedia({video:{displaySurface:'window'},audio:false,preferCurrentTab:false,selfBrowserSurface:'exclude'});
    if(revision!==screenGeneration)return;
    const surface=stream.getVideoTracks()[0]?.getSettings().displaySurface;
    if(surface!=='window')throw new Error('surface');
    screenStream=stream;
    video=document.createElement('video');
    video.muted=true;video.srcObject=stream;
    await Promise.race([video.play(),new Promise((_,reject)=>{timer=setTimeout(()=>reject(new Error('frame')),5000);})]);
    if(revision!==screenGeneration)return;
    if(!video.videoWidth||!video.videoHeight)throw new Error('frame');
    const frame=document.createElement('canvas');
    const ratio=Math.min(1,4000/video.videoWidth,4000/video.videoHeight,Math.sqrt(8_000_000/(video.videoWidth*video.videoHeight)));
    frame.width=Math.floor(video.videoWidth*ratio);frame.height=Math.floor(video.videoHeight*ratio);
    if(frame.width<40||frame.height<32||stream.getVideoTracks()[0].readyState!=='live')throw new Error('frame');
    frame.getContext('2d').drawImage(video,0,0,frame.width,frame.height);
    screenFrame=frame;showScreenFrame();
    if(continuous){
      startScrollSelection(video,stream);
      handedOff=true;
      return;
    }
    screenNotice('已取到所选窗口的一帧，共享已停止。请拖动框选聊天气泡，排除联系人列表和输入框。');
  }catch(error){
    if(revision!==screenGeneration)return;
    screenNotice(error.message==='surface'?'请选择“窗口”中的微信，不要选择整个屏幕或浏览器标签页。':error.name==='NotAllowedError'?'已取消或未允许窗口选择。可以重试，也可以选择聊天截图。':'没有取得窗口画面。请保持微信窗口打开，或选择聊天截图。',true);
  }finally{
    clearTimeout(timer);
    if(!handedOff){
      if(screenStream===stream)screenStream=null;
      stream?.getTracks().forEach(track=>track.stop());
      if(video){video.srcObject=null;video.remove();}
    }
    if(revision===screenGeneration){screenBusy=false;updateScreenControls();}
  }
}
async function readScreenClipboard(){
  if(screenBusy||pasteBusy||scrollSession)return;
  const revision=++screenGeneration;
  screenBusy=true;updateScreenControls();
  try{
    const items=await navigator.clipboard.read();
    for(const item of items){
      const type=item.types.find(t=>['image/png','image/jpeg','image/webp'].includes(t));
      if(!type)continue;
      const image=await item.getType(type);
      if(revision!==screenGeneration)return;
      screenBusy=false;
      await loadScreenFile(image);
      return;
    }
    if(revision===screenGeneration)screenNotice('剪贴板里没有截图。复制了聊天文字时，可切换到“复制文字”。',true);
  }catch{
    if(revision===screenGeneration)screenNotice('浏览器未能读取截图。可以直接粘贴截图，或选择图片文件。',true);
  }finally{
    if(revision===screenGeneration){screenBusy=false;updateScreenControls();}
  }
}
async function loadScreenFile(file){
  if(!file||screenBusy||pasteBusy||scrollSession)return;
  if(!['image/png','image/jpeg','image/webp'].includes(file.type)||file.size>20*1024*1024){
    screenNotice('请选择 20 MB 以内的 PNG、JPG 或 WebP 聊天截图。',true);return;
  }
  discardScreen();
  const revision=screenGeneration;
  screenBusy=true;updateScreenControls();
  let bitmap;
  try{
    bitmap=await createImageBitmap(file);
    if(revision!==screenGeneration)return;
    if(bitmap.width<40||bitmap.height<32)throw new Error('small');
    const ratio=Math.min(1,4000/bitmap.width,4000/bitmap.height,Math.sqrt(8_000_000/(bitmap.width*bitmap.height)));
    screenFrame=document.createElement('canvas');
    screenFrame.width=Math.floor(bitmap.width*ratio);screenFrame.height=Math.floor(bitmap.height*ratio);
    if(screenFrame.width<40||screenFrame.height<32)throw new Error('small');
    screenFrame.getContext('2d').drawImage(bitmap,0,0,screenFrame.width,screenFrame.height);
    $('screenWhole').hidden=false;
    showScreenFrame();
    screenNotice('截图已打开。可识别整张截图，或拖动框选聊天气泡。');
  }catch(error){
    if(revision!==screenGeneration)return;
    screenFrame=null;
    screenNotice('这张截图无法读取，请重新选择普通 PNG、JPG 或 WebP 图片。',true);
  }finally{
    bitmap?.close();
    if(revision===screenGeneration){screenBusy=false;updateScreenControls();}
  }
}
function recognizeWholeImage(){
  if(screenBusy||pasteBusy||!screenFrame||$('screenWhole').hidden)return;
  screenCrop={x:0,y:0,w:screenFrame.width,h:screenFrame.height};
  drawScreenCrop();
  return recognizeSelectedChat();
}
function showScreenFrame(){
  const canvas=$('screenCanvas');
  canvas.width=screenFrame.width;canvas.height=screenFrame.height;
  $('screenImage').hidden=false;
  drawScreenCrop();
  canvas.scrollIntoView({block:'nearest'});
}
function drawScreenCrop(){
  const canvas=$('screenCanvas'),ctx=canvas.getContext('2d');
  if(!screenFrame||canvas.width<2||canvas.height<2){ctx.clearRect(0,0,canvas.width,canvas.height);return;}
  ctx.drawImage(screenFrame,0,0);
  if(!screenCrop)return;
  const {x,y,w,h}=screenCrop;
  ctx.save();ctx.fillStyle='rgba(0,0,0,.38)';
  ctx.beginPath();ctx.rect(0,0,canvas.width,canvas.height);ctx.rect(x,y,w,h);ctx.fill('evenodd');
  ctx.strokeStyle='#2496b7';ctx.lineWidth=Math.max(2,canvas.width/500);ctx.strokeRect(x,y,w,h);ctx.restore();
}
function resetScreenCrop(){
  if(screenBusy||pasteBusy)return;
  screenCrop=null;screenDraft=[];$('screenRows').replaceChildren();$('screenEditor').hidden=true;
  $('screenReviewed').checked=false;
  invalidatePaste();drawScreenCrop();updateScreenControls();
  screenNotice(scrollSession?'共享中，请框选聊天气泡区域。':'请重新框选聊天气泡区域。');
}
function screenPoint(event){
  const canvas=$('screenCanvas'),rect=canvas.getBoundingClientRect();
  return {x:Math.round(Math.max(0,Math.min(canvas.width,(event.clientX-rect.left)*canvas.width/rect.width))),
    y:Math.round(Math.max(0,Math.min(canvas.height,(event.clientY-rect.top)*canvas.height/rect.height)))};
}
async function recognizeScreenCrop(crop,signal){
  const blob=await new Promise(resolve=>crop.toBlob(resolve,'image/png'));
  if(signal.aborted)return [];
  if(!blob)throw new Error('无法生成所选区域，请重新框选。');
  const response=await fetch('/api/screen_text',{method:'POST',headers:{'Content-Type':'image/png','X-Chat-Selection':'1'},body:blob,signal});
  const result=await response.json();
  if(!response.ok)throw new Error(result.error||'识别没有完成，请重试。');
  const rows=screenMessagesFromWords(result,crop.width);
  if(!rows.length)throw new Error('只识别到时间分隔信息，没有聊天正文。请重新框选。');
  return rows;
}
async function recognizeSelectedChat(){
  if(screenBusy||pasteBusy||scrollSession||!screenCrop||!screenFrame)return;
  const revision=++screenGeneration,{x,y,w,h}=screenCrop;
  screenBusy=true;screenDraft=[];$('screenRows').replaceChildren();$('screenEditor').hidden=true;
  $('screenReviewed').checked=false;
  invalidatePaste();updateScreenControls();screenController=new AbortController();
  screenNotice('正在用 Windows 中文组件识别所选区域…');
  try{
    const crop=document.createElement('canvas');crop.width=w;crop.height=h;
    crop.getContext('2d').drawImage(screenFrame,x,y,w,h,0,0,w,h);
    const rows=await recognizeScreenCrop(crop,screenController.signal);
    crop.width=crop.height=1;
    if(revision!==screenGeneration)return;
    screenDraft=rows;
    $('screenReviewed').checked=false;
    renderScreenRows();
    screenNotice(`识别出 ${screenDraft.length} 个待核对消息。只含这次选区，不代表整个会话。`);
    $('screenEditor').scrollIntoView({block:'start'});
  }catch(error){
    if(revision!==screenGeneration||error.name==='AbortError')return;
    screenNotice(error.message,true);
  }finally{
    if(revision===screenGeneration){screenBusy=false;screenController=null;updateScreenControls();}
  }
}
function screenMessagesFromWords(result,width){
  const segments=[];
  for(const line of result.lines||[]){
    const words=line.filter(word=>typeof word.text==='string'&&word.w>0&&word.h>0).sort((a,b)=>a.x-b.x);
    let group=[];
    const finish=()=>{
      if(!group.length)return;
      const x=Math.min(...group.map(word=>word.x)),y=Math.min(...group.map(word=>word.y));
      const right=Math.max(...group.map(word=>word.x+word.w)),bottom=Math.max(...group.map(word=>word.y+word.h));
      const text=group.reduce((text,word)=>{
        const next=word.text.trim();
        return text+(/[a-zA-Z0-9]$/.test(text)&&/^[a-zA-Z0-9]/.test(next)?' ':'')+next;
      },'').trim();
      if(text)segments.push({x,y,right,bottom,text});
      group=[];
    };
    for(const word of words){
      const last=group.at(-1);
      if(last&&word.x-last.x-last.w>Math.max(32,word.h*1.8))finish();
      group.push(word);
    }
    finish();
  }
  segments.sort((a,b)=>a.y-b.y||a.x-b.x);
  const rows=[];
  let lastSegment=null;
  for(const segment of segments){
    const {x,y,right,bottom,text}=segment;
    const center=(x+right)/2;
    const centered=Math.abs(center-width/2)<width*.18;
    // OCR may split the digits of a centered separator, e.g. "1 2：30".
    if(centered&&/^(?:\d{4}[-/.年]\d{1,2}[-/.月]\d{1,2}日?|今天|昨天|前天|星期[一二三四五六日天])?(?:上午|下午|晚上|凌晨|中午|早上)?(?:[01]?\d|2[0-3])[:：][0-5]\d(?:[:：][0-5]\d)?$/.test(text.replace(/\s/g,''))){
      lastSegment=null;continue;
    }
    const left=x<width*.23,rightAligned=width-right<width*.23;
    const side=left===rightAligned?'':left?'对方':'我';
    const previous=rows.at(-1),height=bottom-y;
    if(previous&&lastSegment&&side&&previous.side===side&&Math.abs(lastSegment.x-x)<width*.08&&
      y-lastSegment.bottom>=-2&&y-lastSegment.bottom<Math.max(7,height*.65)){
      previous.body+='\n'+text;
    }else{
      rows.push({side,clock:'',body:text});
    }
    lastSegment=segment;
  }
  if(rows.length>500)throw new Error('识别结果超过 500 条，请缩小选区后分次识别。');
  return rows;
}
function renderScreenRows(){
  $('screenRows').replaceChildren();
  screenDraft.forEach((row,index)=>{
    const item=document.createElement('div');item.className='screen-row';
    const sideLabel=document.createElement('label');sideLabel.textContent=`第 ${index+1} 条发言人`;
    const select=document.createElement('select');select.required=true;select.setAttribute('aria-label',`第 ${index+1} 条发言人`);
    for(const [name,value] of [['请核对',''],['我 · 右侧','我'],['对方 · 左侧','对方']])select.add(new Option(name,value));
    select.value=row.side;
    select.onchange=()=>{row.side=select.value;screenEditChanged();};
    sideLabel.append(select);
    const timeLabel=document.createElement('label');timeLabel.textContent='实际时刻（可空）';
    const time=document.createElement('input');time.type='time';time.step='60';time.value=row.clock;
    time.setAttribute('aria-label',`第 ${index+1} 条实际时刻`);
    time.oninput=()=>{row.clock=time.value;screenEditChanged();};
    timeLabel.append(time);
    const bodyLabel=document.createElement('label');bodyLabel.className='screen-body';bodyLabel.textContent='消息正文';
    const body=document.createElement('textarea');body.rows=2;body.value=row.body;body.maxLength=20000;
    body.setAttribute('aria-label',`第 ${index+1} 条消息正文`);
    body.oninput=()=>{row.body=body.value;screenEditChanged();};
    bodyLabel.append(body);
    const remove=document.createElement('button');remove.type='button';remove.className='btn';remove.title=`删除第 ${index+1} 条`;
    remove.setAttribute('aria-label',remove.title);remove.innerHTML='<i data-lucide="trash-2"></i>';
    remove.onclick=()=>{screenDraft.splice(index,1);screenEditChanged();renderScreenRows();};
    item.append(sideLabel,timeLabel,bodyLabel,remove);$('screenRows').append(item);
  });
  $('screenEditor').hidden=false;
  $('screenRowCount').textContent=`待核对消息 · ${screenDraft.length} 条`;
  showUnresolved();
  lucide.createIcons();updateScreenControls();
}
function showUnresolved(){
  const unknown=screenDraft.filter(row=>!row.side).length;
  $('screenUnresolved').textContent=unknown?`有 ${unknown} 条需要选择发言人`:'';
}
function addScreenMessage(){
  if(screenBusy||pasteBusy||screenDraft.length>=500)return;
  screenDraft.push({side:'',clock:'',body:''});screenEditChanged();renderScreenRows();
  $('screenRows').lastElementChild?.scrollIntoView({block:'nearest'});
}
function screenEditChanged(){
  $('screenReviewed').checked=false;
  showUnresolved();
  invalidatePaste();updateScreenControls();
}
function screenReviewChanged(){
  invalidatePaste();updateScreenControls();
}
function initScreen(){
  chooseInputMode('screen');
  document.addEventListener('paste',event=>{
    if(importMode!=='screen'||screenBusy||pasteBusy||scrollSession||!$('p-data').classList.contains('active'))return;
    if(event.target.closest('input,textarea,[contenteditable]'))return;
    const file=Array.from(event.clipboardData?.files||[]).find(file=>file.type.startsWith('image/'));
    if(file){event.preventDefault();loadScreenFile(file);}
  });
  const canvas=$('screenCanvas');
  canvas.addEventListener('pointerdown',event=>{
    if(screenBusy||pasteBusy||!screenFrame||event.button!==0||!event.isPrimary)return;
    resetScreenCrop();screenAnchor=screenPoint(event);canvas.setPointerCapture(event.pointerId);event.preventDefault();
  });
  canvas.addEventListener('pointermove',event=>{
    if(!screenAnchor||!event.isPrimary)return;
    const point=screenPoint(event);
    screenCrop={x:Math.min(point.x,screenAnchor.x),y:Math.min(point.y,screenAnchor.y),w:Math.abs(point.x-screenAnchor.x),h:Math.abs(point.y-screenAnchor.y)};
    drawScreenCrop();
  });
  const finish=event=>{
    if(!screenAnchor||!event.isPrimary)return;
    screenAnchor=null;
    if(canvas.hasPointerCapture(event.pointerId))canvas.releasePointerCapture(event.pointerId);
    if(event.type==='pointercancel'||!screenCrop||screenCrop.w<40||screenCrop.h<32){screenCrop=null;screenNotice('请重新框选聊天气泡。',true);}
    else screenNotice(scrollSession?'共享中，已框选聊天区域。可重新框选，或开始连续识别。':'聊天区域已选定，识别前可以重新框选。');
    drawScreenCrop();updateScreenControls();
    if(scrollSession&&screenCrop)$('scrollPanel').scrollIntoView({block:'nearest'});
  };
  canvas.addEventListener('pointerup',finish);
  canvas.addEventListener('pointercancel',finish);
  window.addEventListener('pagehide',()=>{
    clearScreenContent();
    $('pasteText').value='';
    resetPastePreview();
    setPasteBusy('');
  });
}
