'use strict';
// Session credentials, results and pending idempotency keys live only in this page.
// Boot and refresh are read-only. A POST always requires a user action.
const el = id => document.getElementById(id);
let csrf = '', busy = false, listed = false, pending = null;
let sessionPage = new Map(), currentPageCursor = null, nextSessions = null;

let selectedSessionID = '', selectedSession = null;
let workspaceGeneration = 0;
let historyAfterSeq = '0';
let runsByID = new Map(), runsCursor = null, runsLoading = false;
let eventSource = null, reconnectTimer = null, reconnectAttempt = 0;
let streamStatus = '未连接', streamError = '';
let preview = null;
let businessEnabled = false, businessMode = false, businessConversation = '';
let businessPending = null, businessContext = '', businessCard = null, businessReady = false;
let businessFetch = 0;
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
  selectedSessionID = '';
  selectedSession = null;
  preview = null; queuedMessages.length = 0; toolStates.clear(); el('messages').replaceChildren();
  runsLoading = false;
  historyAfterSeq = '0';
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
    const source = session.mode === 'business_auto' ? '酒店 Mock' : session.corpus ? `${session.corpus.name} · ${session.corpus.version}` : '空工作区';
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
  el('corpus').disabled = busy || !listed || !!pending;
  el('refresh').disabled = busy || !!pending;
  el('create').disabled = busy || !listed || !!pending?.blocked;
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
    const source = businessMode ? '酒店 Mock' : s.corpus ? `${s.corpus.name} · ${s.corpus.version}` : '空工作区';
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
}
async function loadWorkspace() {
  const notice = await listCorpora();
  const group = location.hash.slice('#conversation='.length);
  if (location.hash.startsWith('#conversation=') && conversationPattern.test(group)) {
    businessMode = true; businessConversation = group;
    await readSessionPage();
    const newest = sessionPage.keys().next().value;
    if (newest) await selectSession(newest, false);
    return '已读取酒店 Mock 对话，不会重新提交任务。';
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
    const time = String(b.created_at).localeCompare(String(a.created_at));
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
    if (businessMode) refreshBusiness(generation);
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

async function loadHistory(generation) {
  for (let attempts = 0; attempts < 200; attempts++) {
    if (generation !== workspaceGeneration || !selectedSessionID) return;
    const after = historyAfterSeq;
    const q = new URLSearchParams({after_seq:after, limit:'100'});
    const page = await api(`/api/v1/sessions/${selectedSessionID}/events?${q}`);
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
  if (generation !== workspaceGeneration || reconnectTimer !== null || !selectedSessionID) return;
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
  streamError = message; closeStream(); scheduleReconnect(generation);
}
function connectStream(generation) {
  if (generation !== workspaceGeneration || !selectedSessionID) return;
  closeStream();
  const q = new URLSearchParams({after_seq:historyAfterSeq});
  const source = new EventSource(`/api/v1/sessions/${selectedSessionID}/stream?${q}`, {withCredentials:true});
  eventSource = source; streamStatus = '连接中'; streamError = ''; renderConversation();
  source.onopen = () => { if (generation === workspaceGeneration) { reconnectAttempt = 0; streamStatus = selectedSession?.recovery_required ? '已连接（会话中断）' : '已连接'; renderConversation(); } };
  source.onerror = () => {
    if (generation !== workspaceGeneration || eventSource !== source) return;
    source.close(); eventSource = null; scheduleReconnect(generation);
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
  selectedSessionID = id; selectedSession = selected; rememberSession(id);
  businessFetch++; businessContext = ''; businessCard = null; businessReady = false;
  preview = null; queuedMessages.length = 0; toolStates.clear(); el('messages').replaceChildren();
  runsLoading = false;
  historyAfterSeq = '0';
  runsByID = new Map(); runsCursor = null; streamError = ''; streamStatus = '加载中';
  el('sessions').value = id;
  renderSessionNav();
  el('selection').textContent = `当前会话：${selected.id}。${selected.recovery_required ? '该会话已中断，不会自动继续。' : ''}`;
  const generation = workspaceGeneration;
  renderConversation();
  await Promise.all([loadHistory(generation), loadRuns(generation)]);
  if (generation !== workspaceGeneration) return '';
  connectStream(generation);
  return selected.recovery_required ? '会话已加载。该会话已中断，不能提交新任务。' : '会话已加载，可以提交任务。';
}
async function refreshBusiness(generation) {
  const serial = ++businessFetch;
  const current = () => businessMode && generation === workspaceGeneration && serial === businessFetch;
  const terminal = new Set(['succeeded', 'failed', 'interrupted', 'canceled']);
  const [parent] = [...runsByID.values()].sort((a,b) => a.created_at.localeCompare(b.created_at) || a.id.localeCompare(b.id));
  businessReady = !parent; businessContext = ''; businessCard = null;
  if (!parent || !terminal.has(parent.status)) { renderConversation(); return; }
  try {
    let detail = validateRun(await api(`/api/v1/runs/${parent.id}`));
    if (!current()) return;
    if (detail.id !== parent.id) throw new Error('wrong route');
    let result = detail.status === 'succeeded' ? detail.business_result : null;
    if (result?.kind === 'routed' && result.schema_version === 1 && result.capability === 'hotel' && result.capability_version === 1) {
      const child = result.data?.child_run_id;
      if (!runPattern.test(child) || child === parent.id) throw new Error('wrong derived run');
      detail = validateRun(await api(`/api/v1/runs/${child}`));
      if (!current()) return;
      if (detail.id !== child) throw new Error('wrong run');
      result = detail.status === 'succeeded' ? detail.business_result : null;
    }
    businessReady = terminal.has(detail.status);
    if (result?.schema_version === 1) {
      const hotel = result.capability === 'hotel' && result.capability_version === 1;
      if (hotel && result.kind === 'needs_input' && contextPattern.test(result.data?.context_version)) {
        businessContext = result.data.context_version; businessCard = result;
      } else if ((hotel && result.data?.mock === true && ['hotel_recommendation','hotel_no_offers'].includes(result.kind)) || result.kind === 'unavailable') {
        businessCard = result;
      }
    }
    if (businessReady && !businessCard) businessCard = {kind:'unavailable'};
    if (!businessReady) businessCard = {kind:'waiting'};
  } catch (_) {
    if (!current()) return;
    businessCard = {kind:'read_error'};
  }
  renderConversation();
}
function renderBusinessCard() {
  const card = el('business-card');
  card.hidden = !businessMode || !businessCard; card.replaceChildren();
  if (card.hidden) return;
  const {kind, data} = businessCard;
  appendText(card, '酒店 Mock · 仅供演示', 'section-note');
  switch (kind) {
    case 'needs_input': {
      const fields = {city:'城市', check_in:'入住日期', check_out:'离店日期', guests:'人数', nightly_budget_fen:'每晚预算'};
      const missing = Array.isArray(data?.missing) ? data.missing.map(k => Object.hasOwn(fields,k) ? fields[k] : '').filter(Boolean) : [];
      appendText(card, `请在同一个输入框补充：${missing.join('、') || '所缺条件'}`); break;
    }
    case 'hotel_recommendation':
      for (const [label, value] of [['酒店',data.hotel],['房型',data.room],['地点',[data.city,data.area].filter(x => typeof x === 'string').join(' ')],['入住',data.check_in],['离店',data.check_out],['价格',Number.isSafeInteger(data.total_fen) && data.currency === 'CNY' ? `¥${(data.total_fen / 100).toFixed(2)}` : ''],['取消条件',data.cancel_terms],['免费取消截止',formatTime(data.free_cancel_until)],['报价有效期',formatTime(data.expires_at)]]) {
        if (typeof value === 'string' && value) appendText(card, `${label}：${value}`);
      }
      if (data.partial === true) appendText(card, '仅返回部分报价。');
      break;
    case 'hotel_no_offers': appendText(card, '没有满足条件的 Mock 报价。'); break;
    case 'waiting': appendText(card, '正在等待已接受的只读查询。'); break;
    case 'read_error': appendText(card, '暂无法读取业务结果，请刷新页面；不会重新运行。'); break;
    default: appendText(card, data?.reason === 'authorization_changed' ? '所选资料不可用，请刷新后重新选择。' : data?.reason === 'canceled' ? '请求已停止，不展示业务结果。' : '没有可展示的业务结果。');
  }
}
async function submitBusiness() {
  if (!businessEnabled) return '此部署未开启酒店 Mock。';
  const prompt = el('prompt').value;
  if (!businessPending) {
    if (!businessReady || !prompt.trim()) return '请等待本轮处理完成，并输入条件。';
    if (new TextEncoder().encode(prompt).length > 2048) return '业务正文最多 2048 字节。';
    businessPending = {create:crypto.randomUUID(), submit:crypto.randomUUID(), conversation:businessConversation,
      body:{mode:'business_auto',prompt,...(businessContext ? {context_version:businessContext} : {})}};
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
    await readSessionPage(); await selectSession(request.session, false);
    return '酒店 Mock 请求已持久接收。';
  } catch (error) {
    if (error.code === 'business_context_stale') {
      businessPending = null; businessContext = ''; businessReady = false;
      return '补问已失效；请刷新核对，或另开新的酒店 Mock 对话。';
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
  return snapshot.status === 'cancel_requested' ? '停止请求已持久化，等待任务最终状态。' : '停止请求已持久化。';
}
function renderConversation() {
  const active = !!selectedSession || businessMode;
  el('conversation').hidden = !active;
  renderBusinessCard();
  if (!active) {
    el('messages').replaceChildren();
    el('runs').replaceChildren();
    return;
  }
  const source = businessMode ? '酒店 Mock · 只读' : selectedSession.corpus ? `${selectedSession.corpus.name} · ${selectedSession.corpus.version}` : '空工作区';
  el('conversation-session').textContent = selectedSession ? `${selectedSession.id} · ${source}${selectedSession.recovery_required ? ' · 中断待处理' : ''}` : source;
  el('stream-status').textContent = streamStatus;
  el('conversation-error').textContent = streamError;
  renderMessages(); renderRuns();
  const blocked = businessMode ? !businessEnabled || !businessReady || !!businessPending : selectedSession.recovery_required;
  el('prompt').disabled = busy || blocked;
  el('submit-prompt').disabled = busy || blocked || (!businessMode && !selectedSessionID);
  el('prompt').placeholder = businessMode ? '例如：北京国贸酒店，明天入住后天离店，两人，每晚600元以内' : '告诉模型你想完成什么…';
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
  await readSessionPage(); businessReady = true;
  return '请在原输入框填写酒店条件。不会产生真实预订。';
}));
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
