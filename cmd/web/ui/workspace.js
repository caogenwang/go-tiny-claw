'use strict';
// Session credentials, results and pending idempotency keys live only in this page.
// Boot and refresh are read-only. A POST always requires a user action.
const el = id => document.getElementById(id);
let csrf = '', busy = false, listed = false, pending = null;
let sessionPage = new Map(), currentPageCursor = null, nextSessions = null;

let selectedSessionID = '', selectedSession = null;
let workspaceGeneration = 0;
let historyAfterSeq = '0';
let evidenceExpired = false;
let runsByID = new Map(), runsCursor = null, runsLoading = false;
let eventSource = null, reconnectTimer = null, reconnectAttempt = 0;
let streamStatus = '未连接', streamError = '';
let preview = null;
let businessEnabled = false, businessMode = false, businessConversation = '';
let businessPending = null, businessContext = '', businessCard = null, businessReady = false;
let businessFetch = 0;
let bookingEnabled = false;
let submissionEnabled = false;
const expenseRefs = new Set();
const conversationPattern = /^conv_[A-Za-z0-9_-]{43}$/;
const contextPattern = /^ctx_[A-Za-z0-9_-]{43}$/;
const queuedMessages = [];
const toolStates = new Map();
const pendingRuns = new Map();
const deletingSessions = new Set();

const sessionPattern = /^s_[A-Za-z0-9_-]{8,64}$/;
const runPattern = /^r_[A-Za-z0-9_-]{8,64}$/;
const seqPattern = /^(?:0|[1-9][0-9]*)$/;
const publicTypes = new Set(['user/message', 'assistant/message', 'tool/result', 'assistant/error', 'turn/start', 'turn/end', 'session/end']);
const runStatuses = new Set(['queued', 'running', 'cancel_requested', 'succeeded', 'failed', 'canceled', 'interrupted']);

function decimal(value, allowZero = true) {
  if (typeof value !== 'string' || !seqPattern.test(value)) throw new Error('invalid decimal');
  const number = BigInt(value);
  if (!allowZero && number < 1n) throw new Error('invalid positive decimal');
  return number;
}
function greaterDecimal(a, b) { return decimal(a) > decimal(b); }
function currentPendingRun() { return selectedSessionID ? pendingRuns.get(selectedSessionID) : null; }
function rememberSession(id) {
  const hash = businessConversation ? `#conversation=${encodeURIComponent(businessConversation)}` : id ? `#session=${encodeURIComponent(id)}` : '';
  if (location.hash !== hash) history.replaceState(null, '', `${location.pathname}${location.search}${hash}`);
}
function rememberedSession() {
  const match = location.hash.match(/^#session=([^&]+)$/);
  if (!match) return '';
  try {
    const id = decodeURIComponent(match[1]);
    return sessionPattern.test(id) ? id : '';
  } catch (_) { return ''; }
}
function closeStream() {
  if (reconnectTimer !== null) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  if (eventSource) {
    eventSource.close();
    eventSource = null;
  }
  reconnectAttempt = 0;
  streamStatus = '未连接';
}
function resetWorkspace() {
  closeStream();
  workspaceGeneration++;
  clearExpenses();
  el('prompt').value = '';
  selectedSessionID = '';
  selectedSession = null;
  preview = null; queuedMessages.length = 0; toolStates.clear(); el('messages').replaceChildren();
  runsLoading = false;
  historyAfterSeq = '0';
  evidenceExpired = false;
  runsByID = new Map(); runsCursor = null;
  streamError = '';
  pendingRuns.clear();
  businessFetch++; businessContext = ''; businessCard = null; businessReady = false;
  renderConversation();
}
function renderSessionNav() {
  const list = el('session-nav-list');
  if (!list) return;
  list.replaceChildren();
  for (const session of sessionPage.values()) {
    const item = document.createElement('li');
    item.className = 'session-item';
    const button = document.createElement('button');
    button.type = 'button';
    button.className = 'session-row';
    button.dataset.sessionId = session.id;
    button.setAttribute('aria-current', session.id === selectedSessionID ? 'page' : 'false');
    const source = session.mode === 'business_auto' ? '差旅 Mock' : session.corpus ? `${session.corpus.name} · ${session.corpus.version}` : '空工作区';
    appendText(button, source, 'session-row-title');
    appendText(button, session.id, 'session-row-meta');
    if (session.recovery_required) appendText(button, '中断待处理', 'session-row-status');
    item.append(button);
    if (!session.corpus && session.mode !== 'business_auto') {
      const remove = document.createElement('button');
      remove.type = 'button';
      remove.className = 'session-delete';
      remove.dataset.deleteSessionId = session.id;
      remove.setAttribute('aria-label', `删除空工作区 ${session.id}`);
      remove.disabled = deletingSessions.has(session.id);
      remove.textContent = remove.disabled ? '删除中' : '删除';
      item.append(remove);
    }
    list.append(item);
  }
  if (!sessionPage.size) {
    const empty = document.createElement('li');
    empty.className = 'session-nav-empty';
    empty.textContent = '当前没有可见会话';
    list.append(empty);
  }
}
function resetSessionPage() {
  sessionPage.clear(); currentPageCursor = null; nextSessions = null;
  el('sessions').replaceChildren(new Option('请选择已有会话', ''));
  el('selection').textContent = '';
  renderSessionNav();
}
function display(message = '') {
  el('notice').textContent = message || '';
  el('signin').hidden = !!csrf;
  el('workspace').hidden = !csrf;
  el('token').disabled = busy;
  el('login-form').querySelector('button').disabled = busy;
  el('corpus').disabled = businessMode || busy || !listed || !!pending;
  el('refresh').disabled = businessMode || busy || !!pending;
  el('create').disabled = businessMode || busy || !listed || !!pending?.blocked;
  el('create').textContent = pending?.blocked ? '请先核对创建结果' : pending ? '用原请求重试创建' : '创建私有会话';
  el('start-business').hidden = !businessEnabled || businessMode;
  el('start-business').disabled = busy || !!pending || pendingRuns.size > 0;
  el('back-to-chat').hidden = !businessMode;
  el('back-to-chat').disabled = busy || !!businessPending;
  el('logout').disabled = busy;
  el('first-sessions').disabled = busy;
  el('next-sessions').disabled = busy || !nextSessions;
  el('sessions').disabled = busy || !sessionPage.size;
  renderConversation();
}
function clearSession(clearRemembered = true) {
  businessEnabled = false; businessMode = false; businessConversation = ''; businessPending = null;
  bookingEnabled = false;
  submissionEnabled = false;
  csrf = ''; pending = null; listed = false; resetSessionPage(); resetWorkspace();
  if (clearRemembered) rememberSession('');
  el('created').textContent = ''; el('token').value = '';
  el('corpus').replaceChildren(new Option('空工作区', ''));
}
async function api(path, method = 'GET', body, headers = {}) {
  const res = await fetch(path, {method, credentials:'same-origin', mode:'same-origin', redirect:'error', cache:'no-store',
    headers:body === undefined ? headers : {'Content-Type':'application/json', ...headers},
    body:body === undefined ? undefined : JSON.stringify(body)});
  if (!res.ok) {
    const envelope = await res.json().catch(() => ({}));
    throw Object.assign(new Error('request failed'), {
      status:res.status, code:envelope.error?.code, retryAfter:res.headers.get('Retry-After')
    });
  }
  const value = res.status === 204 ? null : await res.json();
  if (value && typeof value === 'object') {
    try { Object.defineProperty(value, 'retryAfter', {value:res.headers.get('Retry-After')}); } catch (_) {}
  }
  return value;
}
async function listCorpora() {
  listed = false;
  el('corpus').replaceChildren(new Option('空工作区', ''));
  const options = []; let cursor = null, previous = '';
  // The catalog contains at most 100 snapshots. Never follow an arbitrary URL.
  for (let i = 0; i <= 100; i++) {
    const q = new URLSearchParams({limit:'50'}); if (cursor) q.set('cursor', cursor);
    const page = await api('/api/v1/corpora?' + q);
    if (!Array.isArray(page.items) || options.length + page.items.length > 100) throw new Error('invalid catalog');
    for (const item of page.items) {
      if (!/^c_[A-Za-z0-9_-]{8,64}$/.test(item.id) || item.id <= previous || typeof item.name !== 'string' || typeof item.version !== 'string') throw new Error('invalid order');
      previous = item.id; options.push(new Option(`${item.name} · ${item.version}`, item.id));
    }
    if (page.next_cursor === null) {
      await verifyLogin();
      el('corpus').append(...options); listed = true;
      return options.length ? '请选择语料快照，或创建空工作区。' : '没有获授权的语料，仍可创建空工作区。';
    }
    if (typeof page.next_cursor !== 'string' || !page.next_cursor || page.next_cursor === cursor) break;
    cursor = page.next_cursor;
  }
  throw new Error('invalid catalog pagination');
}
async function readSessionPage(cursor = null) {
  const limit = businessMode ? 64 : 20;
  const q = new URLSearchParams({limit:String(limit)}); if (cursor) q.set('cursor', cursor);
  if (businessMode && businessConversation) q.set('conversation_id', businessConversation);
  const page = businessMode && !businessConversation ? {items:[], next_cursor:null} : await api('/api/v1/sessions?' + q);
  if (!Array.isArray(page.items) || page.items.length > limit || !(page.next_cursor === null ||
      (typeof page.next_cursor === 'string' && page.next_cursor.length && page.next_cursor.length <= 512 && page.next_cursor !== cursor))) throw new Error('invalid session page');
  const entries = new Map(), options = [];
  for (const s of page.items) {
    if (!sessionPattern.test(s.id) || entries.has(s.id) || typeof s.recovery_required !== 'boolean' ||
        (businessMode ? s.mode !== 'business_auto' || s.conversation_id !== businessConversation : !!s.mode)) throw new Error('invalid session');
    const source = businessMode ? '差旅 Mock' : s.corpus ? `${s.corpus.name} · ${s.corpus.version}` : '空工作区';
    options.push(new Option(`${s.created_at} · ${source} · ${s.id}${s.recovery_required ? '（中断待处理）' : ''}`, s.id));
    entries.set(s.id, s);
  }
  await verifyLogin();
  sessionPage = entries; currentPageCursor = cursor; nextSessions = page.next_cursor;
  if (selectedSessionID && !entries.has(selectedSessionID)) resetWorkspace();
  else if (selectedSessionID) selectedSession = entries.get(selectedSessionID);
  el('sessions').replaceChildren(new Option('请选择已有会话', ''), ...options);
  renderSessionNav();
  el('selection').textContent = entries.size ? '请选择本页会话。' : nextSessions ? '本页无可见会话，可继续翻页。' : '当前没有可见会话。';
  return '会话列表已更新。';
}
async function verifyLogin() {
  const session = await api('/auth/session');
  if (session.csrf_token !== csrf) throw Object.assign(new Error(), {status:401});
  businessEnabled = session.business_auto === true;
  bookingEnabled = businessEnabled && session.hotel_booking === true;
  submissionEnabled = businessEnabled && session.expense_submission === true;
}
async function loadWorkspace() {
  const notice = await listCorpora();
  const group = location.hash.slice('#conversation='.length);
  if (location.hash.startsWith('#conversation=') && conversationPattern.test(group)) {
    businessMode = true; businessConversation = group;
    await readSessionPage();
    await loadExpenses();
    const newest = sessionPage.keys().next().value;
    if (newest) await selectSession(newest, false);
    return '已读取差旅 Mock 对话，不会重新提交任务。';
  }
  await readSessionPage();
  const remembered = rememberedSession();
  if (remembered && sessionPage.has(remembered)) await selectSession(remembered);
  return notice;
}
function safeReason(reason) {
  const labels = {
    model_stopped:'模型正常结束', max_turns:'达到轮次上限', token_budget:'达到令牌上限',
    duration_budget:'达到任务时长上限', budget:'达到预算上限', execution_error:'执行失败',
    user_canceled:'用户请求停止', executor_lost:'执行器中断', persistence_unconfirmed:'持久化状态未确认'
  };
  return labels[reason] || '';
}
function formatTime(value) {
  if (typeof value !== 'string') return '';
  const date = new Date(value); return Number.isNaN(date.valueOf()) ? '' : date.toLocaleString();
}
function validateRun(snapshot) {
  if (!snapshot || typeof snapshot !== 'object' || !runPattern.test(snapshot.id) || snapshot.session_id !== selectedSessionID || typeof snapshot.status !== 'string' || !runStatuses.has(snapshot.status) || typeof snapshot.created_at !== 'string') throw new Error('invalid run');
  decimal(snapshot.version, false);
  return snapshot;
}
function mergeRun(snapshot) {
  validateRun(snapshot);
  const old = runsByID.get(snapshot.id);
  if (old && !greaterDecimal(snapshot.version, old.version)) return;
  runsByID.set(snapshot.id, snapshot);
  if (preview?.runID === snapshot.id && snapshot.status !== 'running' && snapshot.status !== 'queued') clearPreview();
}
function renderRuns() {
  const list = el('runs'); list.replaceChildren();
  const rows = [...runsByID.values()].sort((a, b) => {
    const time = runTimeKey(b).localeCompare(runTimeKey(a));
    return time || b.id.localeCompare(a.id);
  });
  if (!rows.length) list.append(document.createTextNode('当前会话还没有任务。'));
  for (const run of rows) {
    const item = document.createElement('li');
    const title = document.createElement('strong'); title.textContent = `${run.id} · ${run.status}`; item.append(title);
    const details = document.createElement('p');
    const pieces = [`创建于 ${formatTime(run.created_at)}`];
    if (run.started_at) pieces.push(`开始于 ${formatTime(run.started_at)}`);
    if (run.finished_at) pieces.push(`结束于 ${formatTime(run.finished_at)}`);
    const reason = safeReason(run.reason); if (reason) pieces.push(reason);
    if (run.recorded_usage?.completeness === 'partial') pieces.push('已记录本次用量');
    details.textContent = pieces.join('；'); item.append(details);
    for (const label of toolStates.get(run.id)?.values() || []) appendText(item, label, 'section-note');
    if (run.status === 'queued' || run.status === 'running') {
      const stop = document.createElement('button'); stop.type = 'button'; stop.dataset.cancelRun = run.id; stop.textContent = '停止任务'; item.append(stop);
    } else if (run.status === 'cancel_requested') {
      const waiting = document.createElement('span'); waiting.textContent = '停止请求已提交，等待最终状态。'; item.append(waiting);
    }
    list.append(item);
  }
  el('load-runs').disabled = busy || runsLoading || !runsCursor || !selectedSession;
}
async function loadRuns(generation, cursor = null) {
  if (generation !== workspaceGeneration || !selectedSessionID || runsLoading) return;
  runsLoading = true; renderConversation();
  try {
    const q = new URLSearchParams({limit:'100'}); if (cursor) q.set('cursor', cursor);
    const page = await api(`/api/v1/sessions/${selectedSessionID}/runs?${q}`);
    if (generation !== workspaceGeneration) return;
    if (!Array.isArray(page.items) || page.items.length > 100 || !(page.next_cursor === null || typeof page.next_cursor === 'string')) throw new Error('invalid run page');
    if (!cursor) runsByID.clear();
    for (const snapshot of page.items) mergeRun(snapshot);
    runsCursor = page.next_cursor;
    streamError = '';
    if (businessMode) await refreshBusiness(generation);
  } finally {
    if (generation === workspaceGeneration) { runsLoading = false; renderConversation(); }
  }
}
function validatePublicEvent(event) {
  if (!event || typeof event !== 'object' || typeof event.seq !== 'string' || !seqPattern.test(event.seq) || !publicTypes.has(event.type) || typeof event.data !== 'object' || event.data === null) throw new Error('invalid public event');
  decimal(event.seq);
  if (event.run_id !== '' && !runPattern.test(event.run_id)) throw new Error('invalid public event run');
  if (event.type !== 'session/end' && !event.run_id) throw new Error('missing public event run');
  if (event.type === 'assistant/message') {
    if (!['thinking', 'action'].includes(event.data.phase) || typeof event.data.content !== 'string') throw new Error('invalid assistant event');
    if (event.data.phase === 'thinking' && Object.prototype.hasOwnProperty.call(event.data, 'tool_calls')) throw new Error('invalid thinking event');
  }
  return event;
}
function mergePublicEvent(event) {
  validatePublicEvent(event);
  if (!greaterDecimal(event.seq, historyAfterSeq)) return;
  queuedMessages.push(event);
  if (preview && greaterDecimal(event.seq, preview.after)) clearPreview();
  const data = event.data;
  if (event.type === 'tool/result' || data.tool_calls?.length) {
    if (!toolStates.has(event.run_id)) toolStates.set(event.run_id, new Map());
    const states = toolStates.get(event.run_id);
    if (event.type === 'tool/result') states.set(data.call_id, `工具 ${data.name} ${data.status === 'failed' ? '执行失败' : '已完成'}`);
    else for (const call of data.tool_calls) states.set(call.call_id, `准备调用工具 ${call.name}`);
  }
  historyAfterSeq = event.seq;
}
function chatMessage(event) {
  const data = event.data || {};
  let role, content, className;
  if (event.type === 'assistant/message' && data.phase === 'thinking') {
    const text = data.content.trimEnd();
    if (!text) return null;
    const item = document.createElement('li');
    item.dataset.seq = event.seq;
    const details = document.createElement('details'); details.className = 'thought';
    const summary = document.createElement('summary'); summary.className = 'thinking-toggle';
    summary.setAttribute('aria-label', '展开或收起思考');
    const last = document.createElement('span'); last.className = 'thinking-preview';
    last.textContent = text.slice(Math.max(text.lastIndexOf('\n'), text.lastIndexOf('\r')) + 1).trim();
    summary.append(last); details.append(summary);
    appendText(details, data.content, 'thinking-content');
    item.append(details);
    return item;
  }
  if (event.type === 'user/message') {
    role = '你';
    content = data.content;
    className = 'user-message';
  } else if (event.type === 'assistant/message' && data.phase === 'action') {
    role = '大模型';
    content = data.content;
    className = 'assistant-message';
    if (!content.trim()) {
      if (data.tool_calls?.length) return null;
      role = '系统提示';
      content = '这次任务没有生成最终答复。';
      className = 'error-message';
    }
  } else if (event.type === 'assistant/error') {
    role = '大模型';
    content = '模型调用失败';
    className = 'assistant-message error-message';
  } else {
    return null;
  }
  if (typeof content !== 'string' || !content) return null;
  const item = document.createElement('li');
  item.className = `message-item chat-message ${className}`;
  item.dataset.seq = event.seq;
  appendText(item, role, 'message-heading');
  appendText(item, content, 'message-body');
  return item;
}
function appendText(parent, text, className = '') {
  const node = document.createElement('div');
  if (className) node.className = className;
  node.textContent = text;
  parent.append(node);
  return node;
}
function updateChat(change) {
  const panel = document.querySelector('.messages-panel');
  const follow = panel.scrollHeight - panel.clientHeight - panel.scrollTop < 48;
  change(el('messages'));
  if (follow) panel.scrollTop = panel.scrollHeight;
}
function clearPreview() {
  preview?.item.remove(); preview = null;
}
function handleDelta(frame) {
  const {session_id, run_id, after_seq, reset, text} = JSON.parse(frame.data);
  if (session_id !== selectedSessionID || !runPattern.test(run_id) || typeof reset !== 'boolean' || typeof text !== 'string' || !text) throw new Error('invalid reply delta');
  const status = runsByID.get(run_id)?.status;
  if ((status && !['running', 'queued'].includes(status)) || greaterDecimal(historyAfterSeq, after_seq)) return;
  if (!reset && (preview?.runID !== run_id || preview.after !== after_seq)) throw new Error('missing reply prefix');
  updateChat(list => {
    if (reset) {
      clearPreview();
      const item = document.createElement('li');
      item.className = 'message-item chat-message assistant-message streaming';
      appendText(item, '大模型', 'message-heading');
      const body = appendText(item, '', 'message-body');
      const node = document.createTextNode(''); body.append(node);
      preview = {runID:run_id, after:after_seq, item, node};
      if (!list.childElementCount) list.replaceChildren();
      list.append(item);
    }
    preview.node.appendData(text);
  });
}
function renderMessages() {
  // History pages and persisted SSE frames arrive in ascending sequence order.
  // Keep existing details nodes, including their focus and open state.
  updateChat(list => {
    for (const event of queuedMessages) {
      const item = chatMessage(event);
      if (!item) continue;
      if (!list.childElementCount) list.replaceChildren();
      list.insertBefore(item, preview?.item || null);
    }
    queuedMessages.length = 0;
    if (!list.childNodes.length) list.textContent = '当前会话还没有公开消息。';
  });
}

function expireEvidence(generation) {
  if (generation !== workspaceGeneration || !businessMode || evidenceExpired) return;
  closeStream(); evidenceExpired = true;
  streamStatus = '原始记录已过期'; streamError = '';
  clearPreview(); queuedMessages.length = 0; toolStates.clear();
  el('messages').textContent = '本轮原始记录已过期。';
  businessContext = ''; businessCard = null;
  renderConversation();
}
async function refreshExpired(generation) {
  expireEvidence(generation);
  try { await loadRuns(generation); }
  catch (error) {
    if (generation === workspaceGeneration) display('任务暂不可访问。');
  }
}
async function loadHistory(generation) {
  for (let attempts = 0; attempts < 200; attempts++) {
    if (generation !== workspaceGeneration || !selectedSessionID) return;
    const after = historyAfterSeq;
    const q = new URLSearchParams({after_seq:after, limit:'100'});
    let page;
    try { page = await api(`/api/v1/sessions/${selectedSessionID}/events?${q}`); }
    catch (error) {
      if (businessMode && error.code === 'evidence_expired') return expireEvidence(generation);
      throw error;
    }
    if (generation !== workspaceGeneration) return;
    if (!Array.isArray(page.items) || typeof page.has_more !== 'boolean') throw new Error('invalid history page');
    const next = decimal(page.next_seq);
    if (next < decimal(after) || decimal(page.high_water_seq) < next) throw new Error('history cursor moved backwards');
    for (const event of page.items) mergePublicEvent(event);
    historyAfterSeq = page.next_seq;
    renderMessages();
    if (!page.has_more) return;
    if (page.next_seq === after) await new Promise(resolve => setTimeout(resolve, 1000));
  }
  // The SSE subscription resumes at historyAfterSeq and replays any remaining pages.
}
function mergeCheckpoint(nextSeq) {
  decimal(nextSeq);
  if (preview && greaterDecimal(nextSeq, preview.after)) clearPreview();
  if (greaterDecimal(nextSeq, historyAfterSeq)) historyAfterSeq = nextSeq;
}
function eventIDSequence(id) {
  if (typeof id !== 'string') throw new Error('missing event id');
  const prefix = `${selectedSessionID}:`;
  if (!id.startsWith(prefix)) throw new Error('event id belongs to another session');
  const seq = id.slice(prefix.length); decimal(seq); return seq;
}
function handleContent(frame, generation) {
  const seq = eventIDSequence(frame.lastEventId);
  const event = JSON.parse(frame.data); validatePublicEvent(event);
  if (event.seq !== seq) throw new Error('event id does not match content');
  if (generation !== workspaceGeneration) return;
  mergePublicEvent(event); mergeCheckpoint(seq); renderConversation();
}
function handleRunState(frame, generation) {
  const snapshot = JSON.parse(frame.data); if (generation !== workspaceGeneration) return;
  mergeRun(snapshot); renderConversation();
  if (businessMode) refreshBusiness(generation);
}
function scheduleReconnect(generation) {
  if (generation !== workspaceGeneration || evidenceExpired || reconnectTimer !== null || !selectedSessionID) return;
  clearPreview(); streamStatus = '重连中'; renderConversation();
  const delay = Math.min(5000, 250 * (2 ** Math.min(reconnectAttempt++, 5)));
  reconnectTimer = setTimeout(() => { reconnectTimer = null; connectStream(generation); }, delay);
}
function handleStreamError(frame, generation) {
  if (generation !== workspaceGeneration) return;
  let code = 'service_unavailable', message = '实时流暂不可用，正在重连。';
  try { const envelope = JSON.parse(frame.data); code = envelope.error?.code || code; message = envelope.error?.message || message; } catch (_) {}
  if (code === 'unauthenticated') { clearSession(); display('登录已失效，请重新登录。'); return; }
  if (code === 'not_found') { resetWorkspace(); streamError = message; display('当前会话已不可访问。'); return; }
  if (businessMode && code === 'evidence_expired') return refreshExpired(generation);
  streamError = message; closeStream(); scheduleReconnect(generation);
}
function connectStream(generation) {
  if (generation !== workspaceGeneration || evidenceExpired || !selectedSessionID) return;
  closeStream();
  const q = new URLSearchParams({after_seq:historyAfterSeq});
  const source = new EventSource(`/api/v1/sessions/${selectedSessionID}/stream?${q}`, {withCredentials:true});
  eventSource = source; streamStatus = '连接中'; streamError = ''; renderConversation();
  source.onopen = () => { if (generation === workspaceGeneration) { reconnectAttempt = 0; streamStatus = selectedSession?.recovery_required ? '已连接（会话中断）' : '已连接'; renderConversation(); } };
  source.onerror = async () => {
    if (generation !== workspaceGeneration || eventSource !== source) return;
    source.close(); eventSource = null;
    // Native EventSource hides a failed handshake's response body.
    if (businessMode) {
      try { await api(`/api/v1/sessions/${selectedSessionID}/events?after_seq=${historyAfterSeq}&limit=1`); }
      catch (error) {
        if (generation !== workspaceGeneration || eventSource) return;
        if (error.code === 'evidence_expired') return refreshExpired(generation);
        if (error.status === 404) { resetWorkspace(); display('当前会话已不可访问。'); return; }
      }
    }
    if (!eventSource) scheduleReconnect(generation);
  };
  function listen(type, handle) {
    source.addEventListener(type, event => {
      if (generation === workspaceGeneration && eventSource === source && source.readyState !== EventSource.CLOSED) handle(event);
    });
  }
  listen('reply_delta', event => {
    try { handleDelta(event); } catch (_) { streamError = '回复分片无效，正在重连。'; source.close(); scheduleReconnect(generation); }
  });
  listen('run_sync', event => {
    if (generation !== workspaceGeneration) return;
    try { const data = JSON.parse(event.data); if (data.session_id !== selectedSessionID || data.refresh_runs !== true) throw new Error('invalid run sync'); loadRuns(generation); } catch (_) { streamError = '实时任务状态无效，正在重连。'; source.close(); scheduleReconnect(generation); }
  });
  listen('run_state', event => {
    try { handleRunState(event, generation); } catch (_) { streamError = '实时任务状态无效，正在重连。'; source.close(); scheduleReconnect(generation); }
  });
  listen('content', event => {
    try { handleContent(event, generation); } catch (_) { streamError = '实时历史格式无效，正在重连。'; source.close(); scheduleReconnect(generation); }
  });
  listen('checkpoint', event => {
    try {
      const seq = eventIDSequence(event.lastEventId); const data = JSON.parse(event.data);
      if (data.next_seq !== seq) throw new Error('checkpoint mismatch');
      mergeCheckpoint(seq); renderMessages();
    } catch (_) { streamError = '实时历史游标无效，正在重连。'; source.close(); scheduleReconnect(generation); }
  });
  listen('stream_error', event => handleStreamError(event, generation));
}
function deleteErrorMessage(error) {
  if (error.status === 404 || error.code === 'not_found') return '会话已不存在或不可访问。';
  if (error.status === 409 && error.code === 'session_busy') return '会话仍有运行中的任务，暂时无法删除。';
  if (error.status === 409 && error.code === 'session_not_empty') return '只有从未使用的空工作区可以删除。';
  if (error.status === 503 || error.code === 'service_unavailable') return '删除状态尚未确认，请稍后重试。';
  return '删除未完成，会话仍保留在列表中。';
}
async function deleteSession(id) {
  const session = sessionPage.get(id);
  if (!session || session.corpus !== null) return '只有空工作区可以删除。';
  if (!window.confirm(`确定删除空工作区 ${id} 吗？此操作不可撤销。`)) return '已取消删除。';
  const current = id === selectedSessionID;
  deletingSessions.add(id);
  if (current) closeStream();
  renderSessionNav();
  try {
    await api(`/api/v1/sessions/${id}`, 'DELETE', undefined, {'X-CSRF-Token':csrf});
    pendingRuns.delete(id);
    sessionPage.delete(id);
    if (current) {
      resetWorkspace();
      rememberSession('');
    }
    renderSessionNav();
    try {
      await readSessionPage(currentPageCursor);
    } catch (error) {
      if (error.status === 401 || error.status === 403) throw error;
      return '会话已删除，但未能刷新列表，请刷新会话列表。';
    }
    return '空工作区已删除。';
  } catch (error) {
    if (current && selectedSessionID === id) connectStream(workspaceGeneration);
    if (error.status === 401 || error.status === 403) throw error;
    return deleteErrorMessage(error);
  } finally {
    deletingSessions.delete(id);
    renderSessionNav();
  }
}
async function selectSession(id, reload = true) {
  if (!id) { resetWorkspace(); rememberSession(''); return '请选择本页会话。'; }
  if (!sessionPattern.test(id)) return '会话 ID 无效。';
  if (reload) await readSessionPage(currentPageCursor);
  const selected = sessionPage.get(id);
  if (!selected) { resetWorkspace(); rememberSession(''); return '会话已不在本页或不可见，请从列表重新选择。'; }
  closeStream(); workspaceGeneration++;
  if (selectedSessionID !== id) el('prompt').value = '';
  el('expense-case').value = '';
  selectedSessionID = id; selectedSession = selected; rememberSession(id);
  businessFetch++; businessContext = ''; businessCard = null; businessReady = false;
  preview = null; queuedMessages.length = 0; toolStates.clear(); el('messages').replaceChildren();
  runsLoading = false;
  historyAfterSeq = '0';
  evidenceExpired = false;
  runsByID = new Map(); runsCursor = null; streamError = ''; streamStatus = '加载中';
  el('sessions').value = id;
  renderSessionNav();
  el('selection').textContent = `当前会话：${selected.id}。${selected.recovery_required ? '该会话已中断，不会自动继续。' : ''}`;
  const generation = workspaceGeneration;
  renderConversation();
  await Promise.all([loadHistory(generation), loadRuns(generation)]);
  if (generation !== workspaceGeneration) return '';
  if (evidenceExpired) { await refreshBusiness(generation); return '本轮原始记录已过期。'; }
  connectStream(generation);
  return selected.recovery_required ? '会话已加载。该会话已中断，不能提交新任务。' : '会话已加载，可以提交任务。';
}
// PostgreSQL orders UTC timestamps to microseconds. Go omits trailing zeros,
// so a bare second ending in Z must sort before its fractional children.
function runTimeKey(run) {
  return run.created_at.replace(/(?:\.(\d+))?Z$/, (_, fraction = '') => '.' + fraction.padEnd(9,'0'));
}
async function refreshBusiness(generation) {
  const serial = ++businessFetch;
  const current = () => businessMode && generation === workspaceGeneration && serial === businessFetch;
  const terminal = new Set(['succeeded', 'failed', 'interrupted', 'canceled']);
  const [parent] = [...runsByID.values()].sort((a,b) => runTimeKey(a).localeCompare(runTimeKey(b)) || a.id.localeCompare(b.id));
  businessReady = !parent; businessContext = ''; businessCard = null;
  if (!parent || !terminal.has(parent.status)) { renderConversation(); return; }
  try {
    let detail = validateRun(await api(`/api/v1/runs/${parent.id}`));
    if (!current()) return;
    if (detail.id !== parent.id) throw new Error('wrong route');
    let result = detail.status === 'succeeded' ? detail.business_result : null;
    let routed = '';
    if (result?.kind === 'routed' && result.schema_version === 1 && ['hotel','expense'].includes(result.capability) && result.capability_version === 1) {
      routed = result.capability;
      const child = result.data?.child_run_id;
      if (!runPattern.test(child) || child === parent.id) throw new Error('wrong derived run');
      detail = validateRun(await api(`/api/v1/runs/${child}`));
      if (!current()) return;
      if (detail.id !== child) throw new Error('wrong run');
      result = detail.status === 'succeeded' ? detail.business_result : null;
    }
    businessReady = terminal.has(detail.status);
    if (result?.schema_version === 1) {
      const valid = result.capability_version === 1 && ['hotel','expense'].includes(result.capability);
      if (!evidenceExpired && !routed && valid && result.kind === 'needs_input' && contextPattern.test(result.data?.context_version)) {
        businessContext = result.data.context_version; businessCard = result;
      } else if (result.kind === 'unavailable' || (valid && result.capability === routed && result.data?.mock === true &&
          (routed === 'hotel' && ['hotel_recommendation','hotel_no_offers'].includes(result.kind) ||
           routed === 'expense' && result.kind === 'expense_precheck'))) {
        if (submissionEnabled && result.kind === 'expense_precheck' && validDraft(result.data)) {
          result.runID = detail.id;
          try { result.submission = await readSubmission(result); }
          catch (e) {
            if (!current()) return;
            if (e.status !== 404) throw e;
            result = revokedExpense();
          }
          if (!current()) return;
        }
        businessCard = result;
        if (bookingEnabled && result.kind === 'hotel_recommendation') {
          const card = businessCard;
          card.runID = detail.id;
          try { card.booking = await readBooking(card.runID); }
          catch (_) { card.booking = null; }
          if (!current()) return;
        }
      }
    }
    if (businessReady && detail.status !== 'succeeded') businessCard = {kind:'terminal',data:{reason:detail.reason}};
    if (businessReady && !businessCard) businessCard = {kind:'unavailable'};
    if (!businessReady) businessCard = {kind:'waiting'};
  } catch (_) {
    if (!current()) return;
    businessCard = {kind:'read_error'};
  }
  renderConversation();
}
function clearExpenses() {
  expenseRefs.clear();
  el('expense-case').replaceChildren(new Option('未选择', ''));
  el('expense-case').value = '';
  el('expense-status').textContent = '';
}
async function loadExpenses() {
  if (!businessMode || !businessEnabled || businessPending) return;
  const generation = workspaceGeneration;
  clearExpenses();
  el('expense-status').textContent = '正在读取单据…';
  try {
    const {items} = await api('/api/v1/travel/expense-cases');
    if (generation !== workspaceGeneration) return;
    if (!Array.isArray(items) || items.length > 64) throw new Error('invalid cases');
    for (const item of items) {
      const ref = item.selection_ref;
      if (typeof ref !== 'string' || !/^expense\.[A-Za-z0-9_-]{43}$/.test(ref) || expenseRefs.has(ref) ||
          typeof item.display_name !== 'string' || !item.display_name.trim()) throw new Error('invalid case');
      expenseRefs.add(ref);
      el('expense-case').append(new Option(item.display_name, ref));
    }
    el('expense-status').textContent = items.length ? '' : '暂无可选报销单';
  } catch (error) {
    if (generation !== workspaceGeneration) return;
    clearExpenses();
    if (error.status === 401 || error.status === 403) throw error;
    el('expense-status').textContent = '单据暂不可用，仍可查酒店';
  }
}
function validDraft(data) {
  const {outcome, reason, amount, approval} = data;
  const evidence = e => typeof e?.ref === 'string' && /^mock-[a-z0-9-]+$/.test(e.ref) && Number.isSafeInteger(e.line) && e.line > 0;
  return outcome === 'precheck_draft' && reason === 'evidence_and_rules_checked' &&
      Number.isSafeInteger(amount?.fen) && amount.fen > 0 && amount.currency === 'CNY' && evidence(amount.evidence) &&
      /^TR-\d{4,12}$/.test(approval?.number) && evidence(approval.evidence);
}
function revokedExpense() {
  clearExpenses();
  return {kind:'unavailable',data:{reason:'authorization_changed'}};
}
async function readSubmission({runID,data}) {
  const view = await api(`/api/v1/travel/expense-submissions/${runID}`);
  if (view?.run_id !== runID) throw Error('wrong submission');
  if (['not_prepared','unavailable'].includes(view.status)) return {status:view.status};
  const same = (a,b) => a?.evidence?.ref === b.evidence.ref && a.evidence.line === b.evidence.line;
  if (!['awaiting_confirmation','confirmed','submission_unknown','mock_submitted'].includes(view.status) ||
      !/^ex_[A-Za-z0-9_-]{43}$/.test(view.ref?.id) || view.ref.version !== 1 || !/^[0-9a-f]{64}$/.test(view.ref.snapshot) ||
      typeof view.display_name !== 'string' || !view.display_name.trim() || !same(view.amount,data.amount) ||
      view.amount.fen !== data.amount.fen || view.amount.currency !== 'CNY' || !same(view.approval,data.approval) ||
      view.approval.number !== data.approval.number || (view.status === 'mock_submitted' && !/^MOCK-[A-Za-z0-9_-]{16}$/.test(view.number))) throw Error('invalid submission');
  return view;
}
function renderExpense(card, result) {
  const {submission,data} = result;
  const {outcome, reason} = data;
  const cite = e => `${e.ref} 第 ${e.line} 行`;
  if (validDraft(data)) {
    const frozen = !!submission?.ref;
    const {amount,approval} = frozen ? submission : data;
    appendText(card, frozen ? submission.display_name : '报销预审草稿 · 未送审');
    appendText(card, `${frozen ? '冻结金额' : '金额'}：¥${(amount.fen / 100).toFixed(2)}（${cite(amount.evidence)}）`);
    appendText(card, `出差审批号：${approval.number}（${cite(approval.evidence)}）`);
    if (submissionEnabled && submission) renderSubmission(card, result);
  } else if (outcome === 'needs_materials' && reason === 'approval_missing' && data.missing?.includes('approval_number')) {
    appendText(card, '需补材料：缺少出差审批号。');
  } else if (outcome === 'needs_review') {
    const reasons = {
      amount_unverifiable:'金额无法核实', amount_evidence_mismatch:'金额与证据不一致',
      approval_unverifiable:'审批号无法核实', approval_evidence_mismatch:'审批号与证据不一致',
      approval_inventory_conflict:'审批材料清单与证据不一致', rule_not_satisfied:'不符合报销规则',
      scope_mismatch:'单据版本不一致', invalid_candidate:'提取结果无法核实',
    };
    appendText(card, `需人工复核：${Object.hasOwn(reasons,reason) ? reasons[reason] : '证据不足'}。`);
  } else {
    appendText(card, '预审核验未完成。');
  }
}
async function readBooking(id) {
  const view = await api(`/api/v1/travel/hotel-bookings/${id}`);
  if (view?.run_id !== id) throw Error('wrong booking');
  if (['not_prepared','unavailable'].includes(view.status)) return {status:view.status};
  if (!['awaiting_confirmation','confirmed','submission_unknown','mock_booked'].includes(view.status) ||
      !/^bk_[A-Za-z0-9_-]{43}$/.test(view.ref?.id) || view.ref.version !== 1 || !/^[0-9a-f]{64}$/.test(view.ref.snapshot) ||
      !Number.isInteger(view.guests) || view.guests < 1 || view.guests > 8 || view.offer?.mock !== true ||
      !Number.isSafeInteger(view.offer.total_fen) || view.offer.total_fen < 1 || view.offer.currency !== 'CNY' ||
      !['hotel','room','city','check_in','check_out','cancel_terms','expires_at'].every(k => typeof view.offer[k] === 'string' && view.offer[k]) ||
      (view.status === 'mock_booked' && !/^MOCK-[A-Za-z0-9_-]{16}$/.test(view.number))) throw Error('invalid booking');
  return view;
}

function mockButton(card, result, field) {
  const expense = field === 'submission';
  const base = expense ? 'expense-submissions' : 'hotel-bookings';
  const state = result[field], runID = result.runID;
  return (label, op) => {
    const node = document.createElement('button');
    node.type = 'button'; node.textContent = label; node.disabled = busy || !!businessPending;
    node.addEventListener('click', () => action(async () => {
      if (businessCard !== result || !(expense ? submissionEnabled : bookingEnabled) || result[field] !== state || businessPending) return '';
      const generation = workspaceGeneration;
      const current = () => generation === workspaceGeneration && businessCard === result;
      let failure;
      if (op) {
        const ref = state.ref;
        const body = ref ? {id:ref.id,version:ref.version,snapshot:ref.snapshot} : {};
        try { await api(`/api/v1/travel/${base}/${runID}/${op}`, 'POST', body, {'X-CSRF-Token':csrf}); }
        catch (e) {
          if (!current()) return '';
          if (e.status === 401 || e.status === 403) throw e;
          if (expense && e.status === 404) { businessCard = revokedExpense(); return ''; }
          failure = e;
        }
      }
      if (!current()) return '';
      try {
        const latest = expense ? await readSubmission(result) : await readBooking(runID);
        if (!current()) return '';
        result[field] = latest;
      } catch (e) {
        if (!current()) return '';
        if (expense) businessCard = e.status === 404 ? revokedExpense() : {kind:'read_error'};
        else result.booking = null;
        if (e.status === 401 || e.status === 403) throw e;
        if (expense) return '报销状态未确认，请刷新核对。';
        return '预订状态未确认，请稍后查询。';
      }
      if (expense && failure?.status === 409) return '材料可能已提交或状态已变化，请核对原报销记录。';
      if (expense) return failure ? '未收到操作确认，已重新查询报销状态。' : '';
      if (failure?.status === 409) return '报价或预订状态已变化，请核对最新信息。';
      return failure ? '未收到操作确认，已重新查询预订状态。' : '';
    }));
    card.append(node);
  };
}
function renderSubmission(card, result) {
  const button = mockButton(card, result, 'submission');
  switch (result.submission.status) {
    case 'unavailable': appendText(card, '缺少提交依据。'); break;
    case 'not_prepared': button('准备 Mock 报销','prepare'); break;
    case 'awaiting_confirmation': appendText(card, '待确认 · 尚未提交'); button('确认以上报销信息','confirm'); break;
    case 'confirmed': appendText(card, '已确认 · 尚未提交'); button('提交 Mock 报销','submit'); break;
    case 'submission_unknown': appendText(card, '提交结果未知 · 不会再次提交'); button('核对原报销记录','reconcile'); break;
    case 'mock_submitted': appendText(card, `Mock 报销提交成功 · 编号：${result.submission.number}`, 'section-note'); break;
  }
}
function renderBooking(card, result) {
  const {booking} = result;
  const button = mockButton(card, result, 'booking');
  if (booking?.guests) appendText(card, `入住人数：${booking.guests} 人`);
  switch (booking?.status) {
    case 'unavailable': appendText(card, '该推荐缺少预订依据。'); break;
    case 'not_prepared': button('准备 Mock 预订','prepare'); break;
    case 'awaiting_confirmation':
      appendText(card, '待确认 · 尚未提交'); button('确认以上预订信息','confirm'); break;
    case 'confirmed':
      appendText(card, '已确认 · 尚未提交'); button('提交 Mock 预订','submit'); break;
    case 'submission_unknown':
      appendText(card, '提交结果未知 · 不会再次下单'); button('核对原订单','reconcile'); break;
    case 'mock_booked': appendText(card, `Mock 预订成功 · 订单号：${booking.number}`, 'section-note'); break;
    default: appendText(card, '预订状态暂不可用。'); button('查询预订状态');
  }
}

function renderBusinessCard() {
  const card = el('business-card');
  card.hidden = !businessMode || !businessCard; card.replaceChildren();
  if (card.hidden) return;
  const {kind} = businessCard;
  const data = businessCard.booking?.offer || businessCard.data;
  appendText(card, '差旅 Mock · 仅供演示', 'section-note');
  switch (kind) {
    case 'needs_input': {
      if (businessCard.capability === 'expense') {
        appendText(card, '请选择报销单，再发送“预审报销单”。');
        break;
      }
      const fields = {city:'城市', check_in:'入住日期', check_out:'离店日期', guests:'人数', nightly_budget_fen:'每晚预算'};
      const missing = Array.isArray(data?.missing) ? data.missing.map(k => Object.hasOwn(fields,k) ? fields[k] : '').filter(Boolean) : [];
      appendText(card, `请在同一个输入框补充：${missing.join('、') || '所缺条件'}`); break;
    }
    case 'hotel_recommendation':
      for (const [label, value] of [['酒店',data.hotel],['房型',data.room],['地点',[data.city,data.area].filter(x => typeof x === 'string').join(' ')],['入住',data.check_in],['离店',data.check_out],[businessCard.booking?.offer ? '含税总价' : '价格',Number.isSafeInteger(data.total_fen) && data.currency === 'CNY' ? `¥${(data.total_fen / 100).toFixed(2)}` : ''],['取消条件',data.cancel_terms],['免费取消截止',formatTime(data.free_cancel_until)],['报价有效期',formatTime(data.expires_at)]]) {
        if (typeof value === 'string' && value) appendText(card, `${label}：${value}`);
      }
      if (businessCard.data.partial === true) appendText(card, '仅返回部分报价。');
      if (bookingEnabled && businessCard.runID) renderBooking(card, businessCard);
      break;
    case 'hotel_no_offers': appendText(card, '没有满足条件的 Mock 报价。'); break;
    case 'terminal': appendText(card, safeReason(data.reason) || '任务未完成。'); break;
    case 'waiting': appendText(card, '正在等待已接受的只读查询。'); break;
    case 'read_error': appendText(card, '暂无法读取业务结果，请刷新页面；不会重新运行。'); break;
    case 'expense_precheck': renderExpense(card, businessCard); break;
    default: appendText(card, data?.reason === 'authorization_changed' ? '所选资料不可用，请刷新后重新选择。' : data?.reason === 'canceled' ? '请求已停止，不展示业务结果。' : '没有可展示的业务结果。');
  }
}
async function submitBusiness() {
  if (!businessEnabled) return '此部署未开启差旅 Mock。';
  const prompt = el('prompt').value;
  if (!businessPending) {
    if (!businessReady || !prompt.trim()) return '请等待本轮处理完成，并输入条件。';
    if (new TextEncoder().encode(prompt).length > 2048) return '业务正文最多 2048 字节。';
    const ref = el('expense-case').value;
    if (ref && !expenseRefs.has(ref)) return '请刷新单据后重新选择。';
    if (businessContext && businessCard?.capability === 'expense' && !ref) return '请先选择报销单。';
    if (businessContext && businessCard?.capability === 'hotel' && ref) return '酒店补问不能选择报销单。';
    businessPending = {create:crypto.randomUUID(), submit:crypto.randomUUID(), conversation:businessConversation,
      body:{mode:'business_auto',prompt,...(businessContext ? {context_version:businessContext} : {}),...(ref ? {selection_ref:ref} : {})}};
  }
  const request = businessPending;
  const headers = key => ({'X-CSRF-Token':csrf,'Idempotency-Key':key});
  try {
    if (!request.session) {
      const row = await api('/api/v1/sessions','POST',{mode:'business_auto',...(request.conversation ? {conversation_id:request.conversation} : {})},headers(request.create));
      if (row?.mode !== 'business_auto' || !sessionPattern.test(row.id) || !conversationPattern.test(row.conversation_id) || request.conversation && row.conversation_id !== request.conversation) throw new Error('invalid business session');
      request.session = row.id; businessConversation = row.conversation_id; rememberSession('');
    }
    const accepted = await api(`/api/v1/sessions/${request.session}/runs`,'POST',request.body,headers(request.submit));
    if (!runPattern.test(accepted?.id) || accepted.session_id !== request.session || accepted.status !== 'queued') throw new Error('invalid accepted business run');
    businessPending = null; businessReady = false; el('prompt').value = '';
    el('expense-case').value = '';
    await readSessionPage(); await selectSession(request.session, false);
    return '差旅 Mock 请求已持久接收。';
  } catch (error) {
    if (!businessPending) {
      if (error.status === 401 || error.status === 403) throw error;
      return '任务已接收，但对话加载失败。请刷新核对，不要重复提交。';
    }
    if (error.code === 'business_context_stale') {
      businessPending = null; businessContext = ''; businessReady = false; businessCard = null;
      return '补问已失效；请刷新核对，或另开新的差旅 Mock 对话。';
    }
    if (error.status === 409 || error.status === 404) {
      businessPending = null; businessReady = false;
      return '未确认接收，请核对业务对话，不要重复提交。';
    }
    throw error;
  }
}
async function submitRun() {
  if (businessMode) return submitBusiness();
  if (!selectedSessionID || !selectedSession) return '请先选择会话。';
  if (selectedSession.recovery_required) return '该会话已中断，不能提交新任务。';
  const prompt = el('prompt').value;
  let request = currentPendingRun();
  if (!request) {
    request = {sessionID:selectedSessionID, key:crypto.randomUUID(), body:{prompt}, since:Date.now(), blocked:false};
    pendingRuns.set(selectedSessionID, request);
  }
  if (request.blocked || Date.now() - request.since >= 24 * 3600 * 1000) {
    request.blocked = true; return '原幂等键已不能安全重试，请先核对任务列表。';
  }
  try {
    const accepted = await api(`/api/v1/sessions/${request.sessionID}/runs`, 'POST', request.body, {'X-CSRF-Token':csrf, 'Idempotency-Key':request.key});
    if (!accepted || !runPattern.test(accepted.id) || accepted.session_id !== request.sessionID || accepted.status !== 'queued') throw new Error('invalid accepted run');
    mergeRun(accepted); pendingRuns.delete(request.sessionID); el('prompt').value = '';
    await loadRuns(workspaceGeneration);
    return '任务已持久接收，等待实时输出。';
  } catch (error) {
    if (error.status === 404 || error.code === 'recovery_required' || error.code === 'corpus_unavailable' || error.code === 'idempotency_conflict') {
      request.blocked = true;
      return error.code === 'recovery_required' ? '会话已中断，任务未提交。' : '任务未提交，请先核对会话或幂等键状态。';
    }
    throw error;
  }
}
async function cancelRun(id) {
  const run = runsByID.get(id);
  if (!run || !['queued', 'running', 'cancel_requested'].includes(run.status)) return '任务已经结束。';
  const snapshot = await api(`/api/v1/runs/${id}/cancel`, 'POST', {}, {'X-CSRF-Token':csrf});
  mergeRun(snapshot); renderConversation();
  if (businessMode) await refreshBusiness(workspaceGeneration);
  return snapshot.status === 'cancel_requested' ? '停止请求已持久化，等待任务最终状态。' : '停止请求已持久化。';
}
function renderConversation() {
  const active = !!selectedSession || businessMode;
  el('conversation').hidden = !active;
  renderBusinessCard();
  el('expense-picker').hidden = !businessMode || !businessEnabled;
  if (!active) {
    el('messages').replaceChildren();
    el('runs').replaceChildren();
    return;
  }
  const mockActions = [bookingEnabled && '模拟预订', submissionEnabled && '模拟报销'].filter(Boolean);
  const source = businessMode ? `差旅 Mock · ${mockActions.join('、') || '只读'}` : selectedSession.corpus ? `${selectedSession.corpus.name} · ${selectedSession.corpus.version}` : '空工作区';
  el('conversation-session').textContent = selectedSession ? `${selectedSession.id} · ${source}${selectedSession.recovery_required ? ' · 中断待处理' : ''}` : source;
  el('stream-status').textContent = streamStatus;
  el('conversation-error').textContent = streamError;
  renderMessages(); renderRuns();
  const blocked = businessMode ? !businessEnabled || !businessReady || !!businessPending : selectedSession.recovery_required;
  el('prompt').disabled = busy || blocked;
  el('submit-prompt').disabled = busy || blocked || (!businessMode && !selectedSessionID);
  const hotelFollowup = !!businessContext && businessCard?.capability === 'hotel';
  el('refresh-expenses').disabled = !businessMode || busy || blocked || hotelFollowup;
  el('expense-case').disabled = el('refresh-expenses').disabled || !expenseRefs.size;
  const expense = el('expense-case').value || (businessContext && businessCard?.capability === 'expense');
  el('prompt').placeholder = !businessMode ? '告诉模型你想完成什么…' : expense ? '预审选中的报销单' :
    '北京国贸酒店，明天入住后天离店，两人，每晚600元以内';
  const request = businessMode ? businessPending : currentPendingRun();
  el('pending-run').hidden = !request;
  el('pending-run').textContent = request ? '上一次任务提交结果尚未确认。请核对任务列表后，再使用原请求重试。' : '';
  el('retry-run').hidden = !request;
  el('retry-run').disabled = busy || !!request?.blocked;
}
async function action(fn) {
  if (busy) return;
  busy = true; display('正在处理…'); let message;
  try { message = await fn(); }
  catch (e) {
    if (e.status === 401 || e.status === 403) { clearSession(); message = '请重新登录；不会自动重发之前的操作。'; }
    else if (currentPendingRun() || businessPending) message = '任务提交结果尚未确认。请稍后用原请求重试，不要刷新后换键提交。';
    else if (pending) message = '创建结果尚未确认。请稍后用原请求重试，不要刷新后重新创建。';
    else message = '操作未完成，请检查服务或授权后重试。';
  } finally { busy = false; display(message); }
}
el('start-business').addEventListener('click', () => action(async () => {
  if (!businessEnabled || pending || pendingRuns.size) return '';
  businessMode = true; businessConversation = ''; resetWorkspace(); rememberSession('');
  await readSessionPage(); await loadExpenses(); businessReady = true;
  if (submissionEnabled) return '差旅 Mock · 报销模拟提交已开启。';
  return bookingEnabled ? '差旅 Mock · 酒店模拟预订与报销预审。' : '差旅 Mock · 仅查询酒店或预审报销单。';
}));
el('refresh-expenses').addEventListener('click', () => action(async () => {
  const generation = workspaceGeneration;
  await loadExpenses();
  if (generation === workspaceGeneration && !businessPending && businessCard?.kind === 'expense_precheck') {
    await refreshBusiness(generation);
  }
}));
el('expense-case').addEventListener('change', renderConversation);
el('back-to-chat').addEventListener('click', () => action(async () => {
  if (businessPending) return '请先核对业务提交。';
  businessMode = false; businessConversation = ''; resetWorkspace(); rememberSession('');
  return readSessionPage();
}));
el('first-sessions').addEventListener('click', () => action(() => readSessionPage()));
el('next-sessions').addEventListener('click', () => action(() => readSessionPage(nextSessions)));
el('sessions').addEventListener('change', () => action(() => selectSession(el('sessions').value)));
el('session-nav-list').addEventListener('click', event => {
  const remove = event.target.closest('button[data-delete-session-id]');
  if (remove) {
    event.preventDefault();
    event.stopPropagation();
    action(() => deleteSession(remove.dataset.deleteSessionId));
    return;
  }
  const button = event.target.closest('button[data-session-id]');
  if (button) action(() => selectSession(button.dataset.sessionId));
});
el('load-runs').addEventListener('click', () => action(() => loadRuns(workspaceGeneration, runsCursor).then(() => '任务列表已更新。')));
el('runs').addEventListener('click', event => {
  const button = event.target.closest('button[data-cancel-run]');
  if (button) action(() => cancelRun(button.dataset.cancelRun));
});
el('retry-run').addEventListener('click', () => action(() => submitRun()));
el('prompt').addEventListener('keydown', event => {
  // Some IMEs end composition before the final keydown but still report 229.
  if (event.key !== 'Enter' || event.shiftKey || event.isComposing || event.keyCode === 229) return;
  event.preventDefault();
  const submit = el('submit-prompt');
  if (!event.repeat && !submit.disabled) el('prompt-form').requestSubmit(submit);
});
el('prompt-form').addEventListener('submit', event => {
  event.preventDefault(); action(submitRun);
});
el('login-form').addEventListener('submit', event => {
  event.preventDefault(); action(async () => {
    const token = el('token').value; el('token').value = '';
    csrf = (await api('/auth/local/login','POST',{login_token:token})).csrf_token;
    return loadWorkspace();
  });
});
el('refresh').addEventListener('click', () => action(listCorpora));
el('logout').addEventListener('click', () => action(async () => {
  closeStream(); await api('/auth/logout','POST',{}, {'X-CSRF-Token':csrf}); clearSession(); return '已退出登录。';
}));
el('create-form').addEventListener('submit', event => {
  event.preventDefault(); action(async () => {
    if (businessMode) return '请先返回普通聊天，再创建私有会话。';
    if (!csrf || !listed) return '请先登录并读取语料。';
    if (!pending) {
      const id = el('corpus').value;
      pending = {key:crypto.randomUUID(), body:id ? {corpus_id:id} : {}, since:Date.now()};
    }
    if (pending.blocked || Date.now() - pending.since >= 24 * 3600 * 1000) {
      pending.blocked = true; return '不能再安全地重试，请先核对已有会话，不要重复创建。';
    }
    let created;
    try { created = await api('/api/v1/sessions','POST',pending.body,{'X-CSRF-Token':csrf,'Idempotency-Key':pending.key}); }
    catch (e) {
      if (e.status === 404 || e.code === 'corpus_unavailable') {
        pending = null; listed = false; return '所选快照不可用，请刷新语料。若之前未收到响应，请先核对已有会话。';
      }
      if (e.status === 429) return '工作区额度不足。额度恢复后可用原请求重试。';
      if (e.status && ![401, 403, 503].includes(e.status) && e.code !== 'idempotency_in_progress') {
        pending.blocked = true; return '创建请求未获确认。请核对已有会话或联系管理员，不要重新创建。';
      }
      throw e;
    }
    if (!created || !sessionPattern.test(created.id)) throw new Error('invalid create response');
    pending = null;
    try { await readSessionPage(); }
    catch (e) {
      if (e.status === 401 || e.status === 403) throw e;
      el('created').textContent = ''; return '创建已成功，但未能更新列表，请刷新会话列表，不要重复创建。';
    }
    el('created').textContent = `已创建私有会话：${created.id}`;
    return '会话已创建，没有提交任何任务。';
  });
});
async function boot() {
  clearSession(false); await action(async () => { csrf = (await api('/auth/session')).csrf_token; return loadWorkspace(); });
}
window.addEventListener('pageshow', e => { if (e.persisted) location.reload(); });
window.addEventListener('pagehide', closeStream);
boot();
