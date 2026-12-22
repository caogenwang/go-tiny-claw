// Run with node --test cmd/web/testdata/business-workspace.test.mjs.
// Exercise the shipped handlers with a minimal DOM and local HTTP responses.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { setImmediate } from 'node:timers/promises';
import { runInNewContext } from 'node:vm';

const script = readFileSync(new URL('../ui/workspace.js', import.meta.url), 'utf8');
const html = readFileSync(new URL('../ui/index.html', import.meta.url), 'utf8');
const group = 'conv_' + 'a'.repeat(43);
const row = {id:'s_fixture001', conversation_id:group, mode:'business_auto', recovery_required:false};

class Element {
  dataset = {};
  setAttribute() {}
  listeners = {};
  childNodes = [];
  value = '';
  append(...nodes) { this.childNodes.push(...nodes); }
  replaceChildren(...nodes) { this.childNodes = nodes; }
  querySelector() { return new Element(); }
  addEventListener(name, callback) { this.listeners[name] = callback; }
  async fire(name) {
    this.listeners[name]({preventDefault() {}});
    await setImmediate();
  }
}

const selection = 'expense.' + 'a'.repeat(43);
async function workspace(reply, restore, list = () => Response.json({items:[{display_name:'差旅报销单 A',selection_ref:selection}]})) {
  const elements = new Map(Array.from(html.matchAll(/\bid="([^"]+)"/g), m => [m[1], new Element()]));
  const el = id => elements.get(id);
  const posts = [], streams = [], timers = [];
  class Stream extends Element {
    static CLOSED = 2;
    constructor(url) { super(); this.url = url; streams.push(this); }
    close() { this.readyState = Stream.CLOSED; }
    async send(name, value) { this.listeners[name]({data:JSON.stringify(value)}); await setImmediate(); }
  }
  async function fetch(path, request) {
    if (request.method === 'POST') {
      posts.push({path, key:request.headers['Idempotency-Key'], body:JSON.parse(request.body)});
      return reply?.(posts.length) ?? Response.json({},{status:503});
    }
    if (path === '/auth/session') return Response.json({csrf_token:'fixture', business_auto:true,hotel_booking:!!restore?.booking,expense_submission:!!restore?.submission});
    if (restore?.submission && path === `/api/v1/travel/expense-submissions/${child.id}`) {
      return restore.revoked ? Response.json({error:{code:'not_found'}},{status:404}) : Response.json(restore.submission);
    }
    if (restore?.booking && path === `/api/v1/travel/hotel-bookings/${child.id}`) return Response.json(restore.booking);
    if (path === '/api/v1/travel/expense-cases') return list();
    if (restore) {
      if (path.includes('conversation_id='+group)) return Response.json({items:[row],next_cursor:null});
      if (path.includes('/events?') && restore.expired) return Response.json({error:{code:'evidence_expired',message:'expired'}},{status:410});
      if (path.includes('/events?')) return Response.json({items:[],has_more:false,next_seq:'7',high_water_seq:'7'});
      if (path.includes('/runs?')) return Response.json({items:restore.runs,next_cursor:null});
      if (path.startsWith('/api/v1/runs/')) return Response.json(restore.detail[path.split('/').pop()]);
    }
    if (path.startsWith('/api/v1/corpora?') || path.startsWith('/api/v1/sessions?')) return Response.json({items:[],next_cursor:null});
    throw Error('unexpected route: ' + path);
  }
  runInNewContext(script, {
    EventSource:Stream, setTimeout:fn=>timers.push(fn), clearTimeout() {},
    fetch, crypto, TextEncoder, URLSearchParams, Option:Element, window:new Element(),
    document:{getElementById:el,createElement:()=>new Element(),createTextNode:text=>text, querySelector:()=>new Element()},
    location:{hash:restore ? '#conversation='+group : '',pathname:'/',search:''},history:{replaceState() {}},
  });
  await setImmediate();
  if (restore) return {el,posts,streams,timers,card:()=>el('business-card').childNodes.map(n=>n.textContent).join(' ')};
  assert.equal(el('start-business').hidden,false);
  await el('start-business').fire('click');
  assert.equal(el('prompt').disabled,false);
  return {el,posts};
}

test('hotel mode cannot create an ordinary workspace, even via form submit', async () => {
  const {el,posts} = await workspace();
  assert.equal(el('create').disabled,true);
  await el('create-form').fire('submit');
  assert.equal(posts.length,0);
  await el('back-to-chat').fire('click');
  assert.equal(el('create').disabled,false);
});

test('uncertain create and submit reuse distinct original keys and the frozen prompt', async () => {
  const {el,posts} = await workspace(n => {
    if (n === 2) return Response.json(row,{status:201});
    if (n === 4) return Response.json({error:{code:'business_context_stale'}},{status:409});
    throw Error('response lost');
  });
  el('prompt').value = 'two guests';
  await el('prompt-form').fire('submit');
  assert.equal(el('back-to-chat').disabled,true);
  el('prompt').value = 'changed';
  await el('retry-run').fire('click');
  await el('retry-run').fire('click');
  assert.equal(posts.length,4);
  assert.deepEqual(posts[0],posts[1]);
  assert.deepEqual(posts[2],posts[3]);
  assert.notEqual(posts[0].key,posts[2].key);
  assert.equal(posts[2].path,`/api/v1/sessions/${row.id}/runs`);
  assert.deepEqual(posts[2].body,{mode:'business_auto',prompt:'two guests'});
  assert.equal(el('retry-run').hidden,true);
  assert.equal(el('back-to-chat').disabled,false);
});

test('the UTF-8 byte limit is checked before reserving a session', async () => {
  const {el,posts} = await workspace();
  el('prompt').value = '人'.repeat(683);
  await el('prompt-form').fire('submit');
  assert.equal(posts.length,0);
  assert.match(el('notice').textContent,/2048/);
  assert.equal(el('prompt').disabled,false);
});

const parent = {id:'r_parent001',session_id:row.id,status:'succeeded',created_at:'2027-01-01T00:00:00Z',version:'3'};
const child = {...parent,id:'r_child001',created_at:'2027-01-01T00:00:00.000001Z'};
const result = (kind,data) => ({schema_version:1,capability:'hotel',capability_version:1,kind,data});
const route = {...parent,business_result:result('routed',{child_run_id:child.id})};

test('booking buttons bind the frozen offer; lost submit response leads only to GET and explicit reconciliation', async () => {
  const offer = {mock:true,hotel:'测试酒店',room:'双床房',city:'北京',check_in:'2027-03-04',check_out:'2027-03-05',
    total_fen:49000,currency:'CNY',cancel_terms:'免费取消',expires_at:'2027-03-02T09:00:00Z'};
  const ref = {id:'bk_'+'a'.repeat(43),version:1,snapshot:'f'.repeat(64)};
  const booking = {run_id:child.id,status:'not_prepared'};
  const restore = {booking,runs:[parent,child],detail:{[parent.id]:route,
    [child.id]:{...child,business_result:result('hotel_recommendation',offer)}}};
  const {el,posts,card} = await workspace(n => {
    if (n === 1) Object.assign(booking,{ref,guests:2,offer,status:'awaiting_confirmation'});
    if (n === 2) booking.status = 'confirmed';
    if (n === 3) {booking.status = 'submission_unknown'; throw Error('lost response');}
    if (n === 4) Object.assign(booking,{status:'mock_booked',number:'MOCK-1234567890123456'});
    return Response.json(booking);
  },restore);
  const click = async label => {
    const button = el('business-card').childNodes.find(n => n.textContent === label);
    assert.ok(button, label); assert.equal(button.disabled,false);
    await button.fire('click');
  };
  assert.equal(posts.length,0);
  await click('准备 Mock 预订');
  assert.match(card(),/含税总价：¥490.00.*入住人数：2 人/);
  await click('确认以上预订信息');
  await click('提交 Mock 预订');
  assert.match(card(),/提交结果未知/);
  const restored = await workspace(null,restore);
  assert.equal(restored.posts.length,0);
  assert.match(restored.card(),/核对原订单/);
  assert.doesNotMatch(restored.card(),/提交 Mock 预订/);
  await click('核对原订单');
  assert.match(card(),/Mock 预订成功/);
  assert.deepEqual(posts.map(x=>x.body),[{},ref,ref,ref]);
  assert.deepEqual(posts.map(x=>x.path.split('/').pop()),['prepare','confirm','submit','reconcile']);
});

test('restored clarification carries only the approved version to a new session', async () => {
  const version = 'ctx_'+'b'.repeat(43);
  const detail = {...parent,business_result:result('needs_input',{missing:['guests'],context_version:version})};
  const {el,posts,card} = await workspace(n=>n===1 ? Response.json({...row,id:'s_followup01'}) : Response.json({},{status:503}),
    {runs:[parent],detail:{[parent.id]:detail}});
  assert.match(card(),/人数/);
  assert.equal(el('expense-case').disabled,true);
  assert.equal(posts.length,0);
  el('prompt').value='两个人';
  await el('prompt-form').fire('submit');
  assert.deepEqual(posts[0].body,{mode:'business_auto',conversation_id:group});
  assert.equal(posts[1].path,'/api/v1/sessions/s_followup01/runs');
  assert.deepEqual(posts[1].body,{mode:'business_auto',prompt:'两个人',context_version:version});
});

test('reconnect resumes the cursor and follows the route to the verified child without posting', async () => {
  const queued = {...child,status:'queued',version:'1'};
  const restore = {runs:[queued,parent],detail:{[parent.id]:route,[child.id]:queued}};
  const {el,streams,timers,posts,card} = await workspace(null,restore);
  assert.match(card(),/等待/);
  assert.equal(el('prompt').disabled,true);
  await streams[0].onerror(); timers.shift()();
  assert.match(streams[1].url,/after_seq=7/);
  restore.runs=[child,parent];
  restore.detail[child.id]={...child,business_result:result('hotel_recommendation',{mock:true,hotel:'示例酒店',total_fen:98005,currency:'CNY',partial:true})};
  await streams[1].send('run_sync',{session_id:row.id,refresh_runs:true});
  assert.match(card(),/示例酒店.*¥980.05.*部分报价/);
  assert.equal(el('prompt').disabled,false);
  await el('back-to-chat').fire('click');
  await streams[1].send('run_state',child);
  assert.equal(el('business-card').hidden,true);
  assert.equal(posts.length,0);
});

for (const mode of ['initial','frame','disconnect']) {
  test('archived round keeps its verified card without replay: '+mode,async () => {
    const detail = {...child,business_result:result('hotel_recommendation',{mock:true,hotel:'示例酒店',total_fen:98005,currency:'CNY'})};
    const restore = {runs:[child,parent],detail:{[parent.id]:route,[child.id]:detail},expired:mode==='initial'};
    const {el,streams,timers,posts,card} = await workspace(null,restore);
    restore.expired = true;
    if (mode==='frame') await streams[0].send('stream_error',{error:{code:'evidence_expired'}});
    if (mode==='disconnect') await streams[0].onerror();
    assert.match(el('stream-status').textContent,/已过期/);
    assert.match(card(),/示例酒店/);
    assert.equal(streams.length,mode==='initial'?0:1);
    assert.equal(timers.length,0);
    assert.equal(posts.length,0);
  });
}

for (const [status,reason,label] of [['failed','duration_budget',/时长上限/],['canceled','user_canceled',/停止/],['interrupted','executor_lost',/中断/]]) {
  test('restored '+status+' child reports the actual terminal reason', async () => {
    const done = {...child,status,reason};
    const {card,posts} = await workspace(null,{runs:[done,parent],detail:{[parent.id]:route,[child.id]:done}});
    assert.match(card(),label);
    assert.doesNotMatch(card(),/没有满足条件/);
    assert.equal(posts.length,0);
  });
}

const expense = (kind,data) => ({...result(kind,data),capability:'expense'});
const expenseRoute = {...parent,business_result:expense('routed',{child_run_id:child.id})};
const draft = {mock:true,outcome:'precheck_draft',reason:'evidence_and_rules_checked',
  amount:{fen:128560,currency:'CNY',evidence:{ref:'mock-invoice-1',line:4}},
  approval:{number:'TR-4107',evidence:{ref:'mock-trip-1',line:2}}};

function expenseRestore() {
  return {submission:{run_id:child.id,status:'not_prepared'},runs:[parent,child],detail:{[parent.id]:expenseRoute,
    [child.id]:{...child,business_result:expense('expense_precheck',draft)}}};
}
const frozen = {ref:{id:'ex_'+'b'.repeat(43),version:1,snapshot:'a'.repeat(64)},display_name:'差旅报销单 A',
  amount:draft.amount,approval:draft.approval,status:'awaiting_confirmation'};

test('expense uses only the frozen reference; a lost response never resubmits', async () => {
  const restore = expenseRestore(), view = restore.submission;
  const {el,card,posts} = await workspace(n=>{
    if (n===1) Object.assign(view,frozen);
    if (n===2) view.status = 'confirmed';
    if (n===3) { view.status = 'submission_unknown'; throw Error('lost'); }
    if (n===4) Object.assign(view,{status:'mock_submitted',number:'MOCK-1234567890123456'});
    return Response.json(view);
  },restore);
  const click = label => el('business-card').childNodes.find(n=>n.textContent===label).fire('click');
  await click('准备 Mock 报销');
  assert.match(card(),/差旅报销单 A.*冻结金额：¥1285\.60.*TR-4107/);
  await click('确认以上报销信息');
  await click('提交 Mock 报销');
  const restored = await workspace(null,restore);
  assert.equal(restored.posts.length,0);
  assert.match(restored.card(),/提交结果未知.*核对原报销记录/);
  assert.doesNotMatch(restored.card(),/提交 Mock 报销/);
  await click('核对原报销记录');
  assert.match(card(),/Mock 报销提交成功/);
  assert.doesNotMatch(card(),/未送审/);
  assert.deepEqual(posts.map(p=>p.body),[{},frozen.ref,frozen.ref,frozen.ref]);
  assert.deepEqual(posts.map(p=>p.path),['prepare','confirm','submit','reconcile'].map(op=>`/api/v1/travel/expense-submissions/${child.id}/${op}`));
});

for (const mode of ['refresh','post','mismatch']) test(`expense hides stale evidence: ${mode}`, async () => {
  const restore = expenseRestore();
  Object.assign(restore.submission,frozen);
  if (mode==='mismatch') restore.submission.amount = {...draft.amount,fen:1};
  const {el,card,posts} = await workspace(()=>Response.json({error:{code:'not_found'}},{status:404}),restore);
  if (mode!=='mismatch') {
    const button = el('business-card').childNodes.find(n=>n.textContent==='确认以上报销信息');
    restore.revoked = true;
    if (mode==='refresh') await el('refresh-expenses').fire('click');
    else await button.fire('click');
    await button.fire('click');
    assert.match(card(),/资料不可用/);
  }
  assert.doesNotMatch(card(),/1285|4107|差旅报销单|确认以上报销信息/);
  assert.equal(posts.length,mode==='post'?1:0);
});

test('expense followup needs an explicit selection and freezes both references for retry', async () => {
  const version = 'ctx_'+'c'.repeat(43);
  const detail = {...parent,business_result:expense('needs_input',{missing:['selection_ref'],context_version:version})};
  const {el,posts,card} = await workspace(n=>n===1 ? Response.json({...row,id:'s_followup01'}) : Response.json({},{status:503}),
    {runs:[parent],detail:{[parent.id]:detail}});
  assert.match(card(),/请选择报销单/);
  assert.equal(el('expense-picker').hidden,false);
  assert.equal(el('expense-case').disabled,false);
  el('prompt').value = '预审报销单';
  await el('prompt-form').fire('submit');
  assert.equal(posts.length,0);
  el('expense-case').value = selection;
  await el('prompt-form').fire('submit');
  assert.deepEqual(posts[1].body,{mode:'business_auto',prompt:'预审报销单',context_version:version,selection_ref:selection});
  assert.equal(el('expense-case').disabled,true);
  el('expense-case').value = '';
  el('prompt').value = 'changed';
  await el('retry-run').fire('click');
  assert.deepEqual(posts[1],posts[2]);
});

test('refresh clears an old selection, and an empty or unavailable list leaves hotel usable', async () => {
  let calls = 0;
  const {el,posts} = await workspace(null,null,()=>{
    if (++calls === 1) return Response.json({items:[{selection_ref:selection,display_name:'A'}]});
    return calls === 2 ? Response.json({items:[]}) : Response.json({},{status:503});
  });
  el('expense-case').value = selection;
  await el('refresh-expenses').fire('click');
  assert.equal(el('expense-case').value,'');
  assert.match(el('expense-status').textContent,/暂无/);
  await el('refresh-expenses').fire('click');
  assert.match(el('expense-status').textContent,/暂不可用/);
  assert.equal(el('prompt').disabled,false);
  assert.equal(posts.length,0);
});

for (const [name, data, expected] of [
  ['draft',draft,/¥1285\.60.*mock-invoice-1 第 4 行.*TR-4107.*mock-trip-1 第 2 行/],
  ['missing',{...draft,outcome:'needs_materials',reason:'approval_missing',missing:['approval_number']},/缺少出差审批号/],
  ['review',{...draft,outcome:'needs_review',reason:'amount_unverifiable'},/金额无法核实/],
]) {
  test('expense restore: '+name, async () => {
    const done = {...child,business_result:expense('expense_precheck',{...data,ocr:'PRIVATE'})};
    const {card,posts} = await workspace(null,{runs:[child,parent],detail:{[parent.id]:expenseRoute,[child.id]:done}});
    assert.match(card(),expected);
    assert.doesNotMatch(card(),/PRIVATE/);
    if (name !== 'draft') assert.doesNotMatch(card(),/1285|4107/);
    assert.equal(posts.length,0);
  });
}

test('a mismatched child cannot supply a card', async () => {
  const done = {...child,business_result:expense('expense_precheck',draft)};
  const {card} = await workspace(null,{runs:[child,parent],detail:{[parent.id]:route,[child.id]:done}});
  assert.match(card(),/没有可展示/);
});
