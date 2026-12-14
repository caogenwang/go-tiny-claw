// Run only from the isolated TestPostgresWebOutputProcess fixture. No external
// packages or network debugger: a fresh Chrome profile, CDP over inherited pipes.
import {spawn} from 'node:child_process';
import {readFile} from 'node:fs/promises';
import {once} from 'node:events';
import {setTimeout as sleep} from 'node:timers/promises';

const [chrome, profile, origin, fixtureFile, scenario, older] = process.argv.slice(2);
if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(origin)) throw Error('requires loopback fixture');
const credentials = JSON.parse(await readFile(fixtureFile, 'utf8'));
const child = spawn(chrome, ['--headless', '--remote-debugging-pipe', `--user-data-dir=${profile}`, '--no-first-run',
  '--no-default-browser-check','--disable-background-networking','--disable-component-update','--disable-sync',
  '--disable-extensions','--no-proxy-server','--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1','about:blank'], {stdio:['ignore','ignore','ignore','pipe','pipe']});
const exited = once(child, 'exit');
let buffer = '', serial = 0, sessionId, stage = 'start', creates = 0, runPosts = 0, deletePosts = 0;
const pending = new Map();
child.stdio[4].setEncoding('utf8').on('data', chunk => {
  buffer += chunk; let i;
  while ((i = buffer.indexOf('\0')) >= 0) {
    const m = JSON.parse(buffer.slice(0, i)); buffer = buffer.slice(i+1);
    if (m.method === 'Network.requestWillBeSent') {
      const request = m.params.request;
      const pathname = new URL(request.url).pathname;
      if (request.method === 'POST') {
        if (request.url === origin+'/api/v1/sessions') creates++;
        if (/\/api\/v1\/sessions\/s_[A-Za-z0-9_-]+\/runs$/.test(pathname)) runPosts++;
      }
      if (request.method === 'DELETE' && /\/api\/v1\/sessions\/s_[A-Za-z0-9_-]+$/.test(pathname)) deletePosts++;
    }
    const waiter = pending.get(m.id); if (!waiter) continue;
    pending.delete(m.id); clearTimeout(waiter.timer);
    m.error ? waiter.reject(Error('browser command failed')) : waiter.resolve(m.result);
  }
});
function cmd(method, params={}, session=sessionId) {
  const id = ++serial;
  return new Promise((resolve,reject) => {
    const timer = setTimeout(() => reject(Error('browser command timeout')),5000);
    pending.set(id,{resolve,reject,timer}); child.stdio[3].write(JSON.stringify({id,method,params,sessionId:session || undefined})+'\0');
  });
}
async function evaluate(expression) {
  const v = await cmd('Runtime.evaluate',{expression,returnByValue:true});
  if (v.exceptionDetails) throw Error('browser evaluation failed'); return v.result.value;
}
async function waitFor(expr, attempts = 800) {
  for (let i=0;i<attempts;i++) { if (await evaluate(expr)) return; await sleep(50); }
  throw Error('UI condition not reached');
}
async function signIn(index) {
  await waitFor(`document.querySelector('#signin')?.hidden === false && !document.querySelector('#token').disabled`);
  await evaluate(`document.querySelector('#token').value=${JSON.stringify(credentials[index].login_token)};document.querySelector('#login-form').requestSubmit()`);
  await waitFor(`document.querySelector('#workspace')?.hidden === false && !document.querySelector('#create').disabled`);
}
async function checkSessionPages() {
  stage='sessions first page'; await signIn(0);
  if (!await evaluate(`document.querySelector('#sessions').options.length===21 && !document.querySelector('#next-sessions').disabled`)) throw Error();
  stage='sessions next page'; await evaluate(`document.querySelector('#next-sessions').click()`);
  const value = JSON.stringify(older);
  await waitFor(`document.querySelector('#sessions').options[1]?.value===${value} && document.querySelector('#next-sessions').disabled && !document.querySelector('#sessions').disabled`);
  await evaluate(`{const s=document.querySelector('#sessions');s.value=${value};s.dispatchEvent(new Event('change'));}`);
  await waitFor(`document.querySelector('#selection').textContent.includes(${value}) && !document.querySelector('#first-sessions').disabled`);
  stage='sessions return to first page'; await evaluate(`document.querySelector('#first-sessions').click()`);
  await waitFor(`document.querySelector('#sessions').options.length===21 && !document.querySelector('#next-sessions').disabled`);
  if (creates!==0) throw Error();
}
async function checkConversation() {
  stage='conversation login'; await signIn(0);
  stage='conversation create'; await evaluate(`document.querySelector('#corpus').value='c_fixture001';document.querySelector('#create-form').requestSubmit()`);
  await waitFor(`document.querySelector('#created').textContent.includes('s_')`);
  const sid = await evaluate(`document.querySelector('#created').textContent.match(/s_[A-Za-z0-9_-]+/)?.[0]`);
  if (!/^s_[A-Za-z0-9_-]{8,64}$/.test(sid)) throw Error('missing conversation session');
  await evaluate(`window.__connections=0;window.EventSource=class extends EventSource {constructor(...args){super(...args);window.__connections++;window.__source=this}};void 0`);
  stage='conversation select'; await evaluate(`{const s=document.querySelector('#sessions');s.value=${JSON.stringify(sid)};s.dispatchEvent(new Event('change'));}`);
  await waitFor(`document.querySelector('#conversation')?.hidden===false && document.querySelector('#submit-prompt').disabled===false`);
  stage='conversation submit'; await evaluate(`document.querySelector('#prompt').value='read fixture';document.querySelector('#submit-prompt').click()`);
  try {
    await waitFor(`document.querySelector('#runs').textContent.includes('queued') || document.querySelector('#runs').textContent.includes('running') || document.querySelector('#runs').textContent.includes('succeeded')`, 160);
  } catch {
    const state = await evaluate(`JSON.stringify({posts:${runPosts},notice:document.querySelector('#notice')?.textContent,error:document.querySelector('#conversation-error')?.textContent,pending:document.querySelector('#pending-run')?.textContent,runs:document.querySelector('#runs')?.textContent,button:document.querySelector('#submit-prompt')?.disabled})`);
    console.error('conversation submit state '+state);
    throw Error('conversation submit state '+state);
  }
  if (runPosts !== 1) throw Error('run submitted more than once');
  stage='conversation partial reply';
  await waitFor(`document.querySelector('#messages .streaming .message-body')?.textContent==='fin' && document.querySelector('#runs').textContent.includes('running') && document.querySelector('#messages .thought')`, 180);
  const collapsed = `!document.querySelector('#execution') && document.querySelector('#messages .thought')?.open===false && document.querySelector('#messages .thinking-preview')?.innerText==='思考末行' && !document.querySelector('#messages').innerText.includes('先检查 fixture')`;
  if (!await evaluate(collapsed)) throw Error('unexpected collapsed thought');
  stage='expand thought while streaming';
  await evaluate(`document.querySelector('.thinking-toggle').click()`);
  await waitFor(`document.querySelector('.thought').open && document.querySelector('#messages').innerText.includes('先检查 fixture')`);
  stage='reconnect while streaming';
  await evaluate(`window.__initial=window.__connections;window.__source.dispatchEvent(new Event('error'))`);
  await waitFor(`window.__connections>window.__initial && document.querySelector('.streaming .message-body')?.textContent==='fin'`, 60);
  const complete = `document.querySelectorAll('#messages .assistant-message').length===1 && document.querySelector('#messages .assistant-message .message-body')?.textContent==='finished' && !document.querySelector('#messages .streaming') && document.querySelector('#messages').innerText.includes('read fixture') && !document.querySelector('#messages').innerText.includes('第 1 轮') && document.querySelector('#runs').textContent.includes('工具 read_file 已完成') && document.querySelector('#runs').textContent.includes('succeeded')`;
  stage='final reply replaces preview';
  await waitFor(complete, 180);
  if (!await evaluate(`document.querySelector('.thought').open`)) throw Error('thought collapsed during streaming');
  await evaluate(`document.querySelector('.thinking-toggle').click()`);
  await waitFor(collapsed);
  const runID = await evaluate(`document.querySelector('#runs strong')?.textContent.match(/r_[A-Za-z0-9_-]+/)?.[0]`);
  if (!/^r_[A-Za-z0-9_-]{8,64}$/.test(runID)) throw Error('missing completed run');
  stage='conversation refresh'; const start=await evaluate('performance.timeOrigin'); await cmd('Page.reload');
  try {
    await waitFor(`performance.timeOrigin!==${start} && document.querySelector('#conversation')?.hidden===false && ${complete} && ${collapsed} && document.querySelector('#runs').textContent.includes(${JSON.stringify(runID)})`, 160);
  } catch {
    const state = await evaluate(`JSON.stringify({posts:${runPosts},time:performance.timeOrigin!==${start},workspace:document.querySelector('#workspace')?.hidden,conversation:document.querySelector('#conversation')?.hidden,selection:document.querySelector('#selection')?.textContent,status:document.querySelector('#stream-status')?.textContent,error:document.querySelector('#conversation-error')?.textContent,messages:document.querySelector('#messages')?.textContent,runs:document.querySelector('#runs')?.textContent})`);
    console.error('conversation refresh state '+state);
    throw Error('conversation refresh state '+state);
  }
  const visible = await evaluate(`document.querySelector('#conversation')?.textContent || ''`);
  if (visible.includes('sample.txt') || visible.includes('fixture output') || visible.includes('arguments')) throw Error('private tool details leaked');
  if (runPosts !== 1) throw Error('refresh resubmitted run');
}
async function createEmptySession() {
  const previous = await evaluate(`document.querySelector('#created').textContent`);
  await evaluate(`document.querySelector('#corpus').value='';document.querySelector('#create-form').requestSubmit()`);
  await waitFor(`document.querySelector('#created').textContent!==${JSON.stringify(previous)} && document.querySelector('#created').textContent.includes('s_') && !document.querySelector('#create').disabled`);
  return await evaluate(`document.querySelector('#created').textContent.match(/s_[A-Za-z0-9_-]+/)?.[0]`);
}
async function selectSession(id) {
  const value = JSON.stringify(id);
  await evaluate(`document.querySelector('button[data-session-id='+${JSON.stringify(value)}+']')?.click()`);
  await waitFor(`document.querySelector('#selection').textContent.includes(${value}) && document.querySelector('#conversation')?.hidden===false`);
}
async function deleteSession(id) {
  const value = JSON.stringify(id);
  await waitFor(`document.querySelector('button[data-delete-session-id='+${JSON.stringify(value)}+']')?.disabled===false`);
  await evaluate(`document.querySelector('button[data-delete-session-id='+${value}+']').click()`);
}
async function checkDelete() {
  stage='delete login'; await signIn(0);
  await evaluate(`window.confirm=()=>true;window.__closedStreams=0;const Native=window.EventSource;window.EventSource=function(...args){const source=new Native(...args);const close=source.close.bind(source);source.close=()=>{window.__closedStreams++;return close()};return source};window.EventSource.prototype=Native.prototype;void 0`);
  stage='delete selected empty workspace'; const first=await createEmptySession(); await selectSession(first);
  await waitFor(`document.querySelector('#stream-status').textContent.includes('连接') || document.querySelector('#stream-status').textContent.includes('已连接')`);
  await evaluate(`document.querySelector('#messages').textContent='过期消息'`);
  stage='delete success'; await deleteSession(first);
  await waitFor(`!document.querySelector('button[data-delete-session-id='+${JSON.stringify(first)}+']') && document.querySelector('#notice').textContent.includes('空工作区已删除')`);
  if (!await evaluate(`location.hash==='' && document.querySelector('#messages').textContent==='' && !document.querySelector('#execution') && window.__closedStreams>0`)) throw Error('delete did not clear hash, stream, or messages');
  if (deletePosts!==1) throw Error('successful delete was repeated');

  stage='delete list refresh failure'; const refreshFailure=await createEmptySession();
  await evaluate(`{const real=window.fetch.bind(window);let failList=false;window.__failSessionList=()=>{failList=true};window.fetch=async(...args)=>{if(failList && typeof args[0]==='string' && args[0].startsWith('/api/v1/sessions?')){failList=false;return new Response('{}',{status:503})}return real(...args)}}`);
  await evaluate('window.__failSessionList()'); await deleteSession(refreshFailure);
  await waitFor(`document.querySelector('#notice').textContent.includes('已删除，但未能刷新列表')`);
  if (!await evaluate(`!document.querySelector('button[data-session-id='+${JSON.stringify(refreshFailure)}+']') && document.querySelector('#notice').textContent.includes('未能刷新列表')`)) throw Error('list refresh failure was not distinct');
  if (deletePosts!==2) throw Error('refresh-failed delete was repeated');

  stage='delete failure retains workspace'; const failed=await createEmptySession(); await selectSession(failed);
  await evaluate(`{const real=window.fetch.bind(window);window.__blockedDeletes=0;window.fetch=async(...args)=>{if(args[1]?.method==='DELETE' && ++window.__blockedDeletes===1){return new Response(JSON.stringify({error:{code:'session_busy'}}),{status:409,headers:{'Content-Type':'application/json'}})}return real(...args)}}`);
  await evaluate(`{const button=document.querySelector('button[data-delete-session-id='+${JSON.stringify(failed)}+']');button.click();button.click()}`);
  await waitFor(`document.querySelector('#notice').textContent.includes('会话仍有运行中的任务')`);
  if (!await evaluate(`document.querySelector('button[data-session-id='+${JSON.stringify(failed)}+']')!==null && document.querySelector('#notice').textContent.includes('会话仍有运行中的任务')`)) throw Error('delete failure did not retain workspace');
  if (deletePosts!==2 || await evaluate('window.__blockedDeletes')!==1) throw Error('duplicate DELETE during failure');
  stage='delete retained workspace cleanup'; await deleteSession(failed);
  await waitFor(`!document.querySelector('button[data-session-id='+${JSON.stringify(failed)}+']') && document.querySelector('#notice').textContent.includes('空工作区已删除')`);
  if (deletePosts!==3 || await evaluate('window.__blockedDeletes')!==2) throw Error('cleanup delete was repeated');
}
async function checkCreate() {
  stage='login and catalog'; await signIn(0);
  if (!await evaluate(`document.querySelector('#corpus').options.length===2 && document.querySelector('#corpus').options[1].value==='c_fixture001'`)) throw Error();
  // The real server commits the first POST; only the JS caller loses its response.
  stage='lost creation response'; await evaluate(`{
    const real=window.fetch.bind(window); let once=true;
    window.fetch=async (...args)=>{const res=await real(...args);if(once && args[0]==='/api/v1/sessions' && res.status===201){once=false; throw new TypeError('fixture lost response')}return res};
    document.querySelector('#corpus').value='c_fixture001';document.querySelector('#create-form').requestSubmit();
  }`);
  await waitFor(`document.querySelector('#create').textContent.includes('重试') && !document.querySelector('#create').disabled`);
  stage='explicit retry'; await evaluate(`document.querySelector('#create-form').requestSubmit()`);
  await waitFor(`document.querySelector('#created').textContent.includes('s_') && !document.querySelector('#create').disabled`);
  if (creates!==2) throw Error();
  const ownerID = await evaluate(`document.querySelector('#sessions').options[1]?.value`);
  if (!/^s_[A-Za-z0-9_-]{8,64}$/.test(ownerID) || !await evaluate(`document.querySelector('#created').textContent.includes(${JSON.stringify(ownerID)})`)) throw Error();
  stage='reload read-only'; const start=await evaluate('performance.timeOrigin'); await cmd('Page.reload');
  await waitFor(`performance.timeOrigin!==${start} && document.querySelector('#workspace')?.hidden===false && !document.querySelector('#create').disabled`);
  stage='select existing session';
  await evaluate(`{const s=document.querySelector('#sessions');s.value=${JSON.stringify(ownerID)};s.dispatchEvent(new Event('change'));}`);
  await waitFor(`document.querySelector('#selection').textContent.includes(${JSON.stringify(ownerID)}) && !document.querySelector('#logout').disabled`);
  if(creates!==2)throw Error();
  stage='switch user';await evaluate(`document.querySelector('#logout').click()`);await signIn(1);
  if(!await evaluate(`document.querySelector('#corpus').options.length===1 && document.querySelector('#created').textContent==='' && document.querySelector('#sessions').options.length===1 && !document.querySelector('#selection').textContent.includes(${JSON.stringify(ownerID)})`))throw Error();
  stage='other user empty workspace';await evaluate(`document.querySelector('#create-form').requestSubmit()`);
  await waitFor(`document.querySelector('#created').textContent.includes('s_')`);if(creates!==3)throw Error();
  stage='sign back into first account'; await evaluate(`document.querySelector('#logout').click()`); await signIn(0);
  if (!await evaluate(`document.querySelector('#sessions').options.length===2 && document.querySelector('#sessions').options[1].value===${JSON.stringify(ownerID)}`) || creates!==3) throw Error();
}
try {
  const target = await cmd('Target.createTarget',{url:'about:blank'});
  ({sessionId} = await cmd('Target.attachToTarget',{targetId:target.targetId,flatten:true}));
  await cmd('Page.enable'); await cmd('Network.enable'); await cmd('Page.navigate',{url:origin+'/'});
  if (scenario === 'pages') await checkSessionPages();
  else if (scenario === 'conversation') await checkConversation();
  else if (scenario === 'delete') await checkDelete();
  else await checkCreate();
} catch {
  console.error('workspace browser check failed at: '+stage);process.exitCode=1;
} finally {
  try { await cmd('Browser.close',{},null); } catch { child.kill(); }
  if(child.exitCode===null && child.signalCode===null) child.kill(); await exited;
}
