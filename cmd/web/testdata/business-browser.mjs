// Explicit opt-in: node --test cmd/web/testdata/business-browser.mjs
// Only HTTP responses are synthetic. Chrome runs the shipped UI and native SSE.
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {createServer} from 'node:http';
import {createRequire} from 'node:module';
import {after, before, test} from 'node:test';
import {once} from 'node:events';
import {mkdtemp, writeFile} from 'node:fs/promises';
import {join} from 'node:path';

const {chromium} = createRequire(import.meta.url)('playwright-core');
const group = 'conv_' + 'a'.repeat(43), version = 'ctx_' + 'b'.repeat(43);
const selection = 'expense.' + 'c'.repeat(43);
const chat = {id:'s_chat0001', recovery_required:false, created_at:'2027-01-01T00:00:00Z'};
const assets = new Map();
for (const [file, type] of [['index.html','text/html'],['workspace.js','text/javascript'],['workspace.css','text/css']]) {
  assets.set(file === 'index.html' ? '/' : '/assets/'+file, {type, body:readFileSync(new URL('../ui/'+file,import.meta.url))});
}
const hotel = {mock:true,hotel:'示例酒店',room:'标准间',city:'北京',area:'国贸',total_fen:98005,currency:'CNY',partial:true};
const expense = {mock:true,outcome:'precheck_draft',reason:'evidence_and_rules_checked',
  amount:{fen:128560,currency:'CNY',evidence:{ref:'mock-invoice-1',line:4}},
  approval:{number:'TR-4107',evidence:{ref:'mock-trip-1',line:2}}};
let browser, shots;
before(async () => {
  browser = await chromium.launch({executablePath:process.env.CLAW_CHROME || '/Applications/Chrome.app/Contents/MacOS/Google Chrome',
    headless:true,chromiumSandbox:true,args:['--disable-background-networking','--no-proxy-server','--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']});
  console.log('Chrome',browser.version());
  if (process.env.CLAW_BROWSER_SHOTS) {
    shots = await mkdtemp(join(process.env.CLAW_BROWSER_SHOTS,'workspace-'));
    console.log('Screenshots:',shots);
  }
});
after(async () => browser?.close());

function fixture() {
  const rows = [], runs = new Map(), details = new Map(), posts = [], streams = [], errors = [];
  const state = {posts,streams,errors,rows,details};
  state.add = () => {
    const row = {...chat,id:'s_trip000'+(rows.length+1),mode:'business_auto',conversation_id:group};
    rows.unshift(row);
    return row;
  };
  state.result = (capability, kind, data, status='succeeded', reason='model_stopped') => {
    const sid = rows[0].id;
    const parent = {session_id:sid,id:'r_parent0'+sid.slice(-3),version:'3',status:'succeeded',reason:'model_stopped',created_at:chat.created_at};
    const child = {...parent,id:'r_child00'+sid.slice(-3),status,reason,created_at:'2027-01-01T00:00:00.000001Z',version:status==='queued'?'1':'3'};
    const dto = (kind,data) => ({schema_version:1,capability,capability_version:1,kind,data});
    const ask = kind === 'needs_input';
    runs.set(sid,ask ? [parent] : [child,parent]);
    details.set(parent.id,{...parent,business_result:ask ? dto(kind,data) : dto('routed',{child_run_id:child.id})});
    if (!ask) details.set(child.id,status==='succeeded' ? {...child,business_result:dto(kind,data)} : child);
    return child;
  };
  state.serve = async (req,res) => {
    const {pathname:path,searchParams:q} = new URL(req.url,'http://127.0.0.1');
    const send = (body,code=200) => res.writeHead(code,{'Content-Type':'application/json','Cache-Control':'no-store'}).end(JSON.stringify(body));
    const list = items => send({items,next_cursor:null});
    if (req.method==='POST') {
      let raw=''; for await (const chunk of req) raw+=chunk;
      const post={path,key:req.headers['idempotency-key'],body:JSON.parse(raw)};
      posts.push(post);
      assert.equal(req.headers['x-csrf-token'],'fixture');
      if (path.endsWith('/cancel')) {
        const id=path.split('/')[4];
        assert.equal(details.get(id)?.status,'queued');
        return send(state.result('hotel',null,null,'canceled','user_canceled'));
      }
      assert.ok(post.key);
      assert.equal(post.body.mode,'business_auto');
      if (path==='/api/v1/sessions') return send(state.add(),201);
      assert.equal(path,`/api/v1/sessions/${rows[0].id}/runs`);
      if (state.uncertain) { state.uncertain=false; return send({},503); }
      state.onSubmit(post.body);
      return send({...runs.get(rows[0].id).at(-1),status:'queued',version:'1',reason:null},202);
    }
    assert.equal(req.method,'GET');
    const asset=assets.get(path);
    if (asset) return res.writeHead(200,{'Content-Type':asset.type+'; charset=utf-8','Cache-Control':'no-store',
      'Content-Security-Policy':"default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'"}).end(asset.body);
    if (path==='/auth/session') return send({csrf_token:'fixture',business_auto:true});
    if (path==='/api/v1/corpora') return list([]);
    if (path==='/api/v1/travel/expense-cases') return send({items:[{selection_ref:selection,display_name:'差旅报销单 A'}]});
    if (path==='/api/v1/sessions') return list(q.get('conversation_id')===group ? rows : [chat]);
    const id=path.split('/')[4];
    if (path===`/api/v1/runs/${id}` && details.has(id)) return state.readError ? send({},503) : send(details.get(id));
    assert.ok(id===chat.id || rows.some(row=>row.id===id),path);
    if (path.endsWith('/runs')) return list(runs.get(id) || []);
    if (path.endsWith('/events')) {
      const items=id===chat.id ? [{type:'user/message',run_id:'r_chat0001',seq:'2',data:{content:'普通会话历史'}}] : [];
      return send({items,has_more:false,next_seq:'7',high_water_seq:'7'});
    }
    if (path.endsWith('/stream')) {
      res.writeHead(200,{'Content-Type':'text/event-stream','Cache-Control':'no-store'});
      res.write(': connected\n\n');
      streams.push({id,after:q.get('after_seq'),res});
      return;
    }
    throw Error('unexpected path: '+path);
  };
  return state;
}

async function open(t,{restore, width=1280, height=900}={}) {
  const f=fixture();
  if (restore) { f.add(); restore(f); }
  const server=createServer((req,res)=>f.serve(req,res).catch(err=>{ f.errors.push(err.message); res.writeHead(500).end(); }));
  server.listen(0,'127.0.0.1');
  await once(server,'listening');
  t.after(()=>{ server.close(); server.closeAllConnections(); assert.deepEqual(f.errors,[]); });
  const page=await browser.newPage({viewport:{width,height},locale:'zh-CN'});
  t.after(()=>page.close());
  page.setDefaultTimeout(4000);
  page.on('pageerror',err=>f.errors.push(err.message));
  const origin=`http://127.0.0.1:${server.address().port}`;
  await page.goto(origin+'/' + (restore ? '#conversation='+group : ''));
  const el=id=>page.locator('#'+id);
  const card=async text=>el('business-card').getByText(text).first().waitFor();
  const start=async()=>{ await el('start-business').click(); await el('prompt').waitFor(); };
  const submit=async text=>{ await el('prompt').fill(text); await el('submit-prompt').click(); };
  const capture=async name=>{ if (shots) await writeFile(join(shots,name+'.png'),await page.screenshot()); };
  return {f,page,el,card,start,submit,capture};
}

test('hotel: double click, reload clarification, follow up, reload verified child',async t=>{
  const {f,page,el,card,start,capture}=await open(t);
  f.onSubmit=body=>body.context_version ? f.result('hotel','hotel_recommendation',hotel) : f.result('hotel','needs_input',{missing:['guests'],context_version:version});
  await start();
  await el('prompt').fill('北京国贸酒店，明天到后天，每晚600元');
  await el('submit-prompt').dblclick();
  await card(/人数/);
  assert.equal(f.posts.length,2);
  await page.reload(); await card(/人数/);
  assert.ok(await el('expense-case').isDisabled());
  await el('prompt').fill('两个人'); await el('submit-prompt').click();
  await card(/¥980\.05/); await card(/部分报价/);
  await page.reload(); await card(/示例酒店/);
  assert.equal(f.posts.length,4);
  assert.equal(new Set(f.posts.map(p=>p.key)).size,4);
  assert.deepEqual(f.posts[2].body,{mode:'business_auto',conversation_id:group});
  assert.deepEqual(f.posts[3].body,{mode:'business_auto',prompt:'两个人',context_version:version});
  assert.equal(f.rows.length,2);
  await capture('hotel');
  const select = async row => {
    await page.locator(`[data-session-id="${row.id}"]`).click();
    await el('selection').getByText(row.id).waitFor();
  };
  await el('prompt').fill('本轮草稿');
  await select(f.rows[0]);
  assert.equal(await el('prompt').inputValue(),'本轮草稿');
  await select(f.rows[1]); await card(/人数/);
  assert.equal(await el('prompt').inputValue(),'');
  assert.equal(f.posts.length,4);
});

test('expense: explicit selection and uncertain submit retry reuse the original request',async t=>{
  const {f,page,el,card,submit}=await open(t,{restore:f=>f.result('expense','needs_input',{missing:['selection_ref'],context_version:version})});
  await card(/请选择报销单/);
  await submit('预审报销单');
  await el('notice').getByText(/请先选择/).waitFor();
  assert.equal(f.posts.length,0);
  await el('expense-case').selectOption(selection);
  f.uncertain=true; f.onSubmit=()=>f.result('expense','expense_precheck',expense);
  await el('submit-prompt').click(); await el('retry-run').waitFor();
  assert.ok(await el('back-to-chat').isDisabled());
  await el('retry-run').click(); await card(/¥1285\.60/);
  await page.reload(); await card(/TR-4107/); await card(/mock-invoice-1 第 4 行/);
  assert.equal(await el('expense-case').inputValue(),'');
  assert.equal(f.posts.length,3);
  assert.deepEqual(f.posts[1],f.posts[2]);
  assert.deepEqual(f.posts[1].body,{mode:'business_auto',prompt:'预审报销单',selection_ref:selection,context_version:version});
});

const queued=f=>f.result('hotel',null,null,'queued',null);
test('native SSE reconnect resumes the checkpoint and syncs a completed child',async t=>{
  const {f,el,card}=await open(t,{restore:queued});
  await card(/正在等待/); await el('stream-status').getByText(/已连接/).waitFor();
  assert.ok(await el('prompt').isDisabled());
  const {id,res}=f.streams.at(-1);
  res.write(`id: ${id}:9\nevent: checkpoint\ndata: {"next_seq":"9"}\n\n`);
  res.end();
  await el('stream-status').getByText(/重连中/).waitFor();
  await el('stream-status').getByText(/已连接/).waitFor();
  assert.equal(f.streams.at(-1).after,'9');
  f.result('hotel','hotel_recommendation',hotel);
  f.streams.at(-1).res.write(`event: run_sync\ndata: {"session_id":"${id}","refresh_runs":true}\n\n`);
  await card(/示例酒店/);
  assert.equal(f.posts.length,0);
});

test('cancel the queued child from the task list and reload without rerunning',async t=>{
  const {f,page,card}=await open(t,{restore:queued});
  await card(/正在等待/);
  await page.locator('.runs-panel summary').click();
  await page.getByRole('button',{name:'停止任务'}).click();
  await card(/用户请求停止/);
  await page.reload(); await card(/用户请求停止/);
  assert.deepEqual(f.posts.map(p=>p.path),['/api/v1/runs/r_child00001/cancel']);
});

test('unreadable result, interruption and failure never masquerade as no offers',async t=>{
  const {f,page,el,card}=await open(t,{restore:f=>{ queued(f); f.readError=true; }});
  await card(/暂无法读取/);
  assert.ok(await el('prompt').isDisabled());
  f.readError=false;
  for (const [status,reason,label] of [['interrupted','executor_lost',/执行器中断/],['failed','duration_budget',/时长上限/]]) {
    f.result('hotel',null,null,status,reason);
    await page.reload(); await card(label);
    assert.doesNotMatch(await el('business-card').innerText(),/没有满足条件/);
  }
  assert.equal(f.posts.length,0);
});

test('chat and travel do not inherit unsent drafts or history from each other',async t=>{
  const {f,page,el,start}=await open(t);
  const select=()=>page.locator(`[data-session-id="${chat.id}"]`).click();
  await select(); await el('messages').getByText('普通会话历史').waitFor();
  await el('prompt').fill('普通聊天草稿'); await start();
  assert.equal(await el('messages').locator('.chat-message').count(),0);
  assert.equal(await el('prompt').inputValue(),'');
  await el('prompt').fill('差旅草稿'); await el('back-to-chat').click();
  assert.equal(await el('prompt').inputValue(),'');
  await select();
  await el('messages').getByText('普通会话历史').waitFor();
  assert.equal(await el('prompt').inputValue(),'');
  assert.ok(await el('business-card').isHidden());
  assert.equal(f.posts.length,0);
});

test('Shift+Enter inserts a newline; Enter submits once',async t=>{
  const {f,el,card,start}=await open(t);
  f.onSubmit=()=>f.result('hotel','hotel_recommendation',hotel);
  await start(); await el('prompt').fill('北京酒店');
  // Synthetic composition flags cover IME keydown without an OS input method.
  for (const flags of [{isComposing:true},{keyCode:229},{repeat:true}]) {
    const submitted = await el('prompt').evaluate((input,flags)=>{
      let count=0;
      const track=()=>count++;
      input.form.addEventListener('submit',track);
      input.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',cancelable:true,...flags}));
      input.form.removeEventListener('submit',track);
      return count;
    },flags);
    assert.equal(submitted,0);
  }
  await el('prompt').press('Shift+Enter');
  assert.equal(await el('prompt').inputValue(),'北京酒店\n');
  assert.equal(f.posts.length,0);
  await el('prompt').press('Enter'); await card(/示例酒店/);
  assert.equal(f.posts.length,2);
  assert.equal(f.posts[1].body.prompt,'北京酒店\n');
});

test('narrow screen: result and composer remain reachable with task list expanded',async t=>{
  const {page,card,el,capture}=await open(t,{width:390,height:844,restore:f=>f.result('expense','expense_precheck',expense)});
  await card(/TR-4107/); await capture('expense-mobile');
  await page.locator('.runs-panel summary').click();
  await capture('tasks-mobile');
  for (const id of ['business-card','expense-case','submit-prompt']) {
    await el(id).scrollIntoViewIfNeeded();
    const reachable=await el(id).evaluate(node=>{
      const r=node.getBoundingClientRect();
      return r.left>=0 && r.right<=innerWidth && node.contains(document.elementFromPoint(r.x+r.width/2,r.y+r.height/2));
    });
    assert.ok(reachable,id+' clipped or covered');
  }
});
