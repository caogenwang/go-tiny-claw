'use strict';
// Session credentials, results and a pending creation key live only in this
// page. Boot and refresh are read-only; a POST always requires a user action.
const el = id => document.getElementById(id);
let csrf = '', busy = false, listed = false, pending = null;

function display(message) {
  el('notice').textContent = message;
  el('signin').hidden = !!csrf;
  el('workspace').hidden = !csrf;
  el('token').disabled = busy;
  el('login-form').querySelector('button').disabled = busy;
  el('corpus').disabled = busy || !listed || !!pending;
  el('refresh').disabled = busy || !!pending;
  el('create').disabled = busy || !listed || !!pending?.blocked;
  el('create').textContent = pending?.blocked ? '请先核对创建结果' : pending ? '用原请求重试创建' : '创建私有会话';
  el('logout').disabled = busy;
}
function clearSession() {
  csrf = ''; pending = null; listed = false;
  el('created').textContent = ''; el('token').value = '';
  el('corpus').replaceChildren(new Option('空工作区', ''));
}
async function api(path, method = 'GET', body, headers = {}) {
  const res = await fetch(path, {method, credentials:'same-origin', mode:'same-origin', redirect:'error', cache:'no-store',
    headers:body === undefined ? headers : {'Content-Type':'application/json', ...headers},
    body:body === undefined ? undefined : JSON.stringify(body)});
  if (!res.ok) {
    const envelope = await res.json().catch(() => ({}));
    throw Object.assign(new Error('request failed'), {status:res.status, code:envelope.error?.code});
  }
  return res.status === 204 ? null : res.json();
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
      if (!/^c_[A-Za-z0-9_-]{8,64}$/.test(item.id) || item.id <= previous) throw new Error('invalid order');
      previous = item.id; options.push(new Option(`${item.name} · ${item.version}`, item.id));
    }
    if (page.next_cursor === null) {
      // A different tab may have switched the login during pagination.
      if ((await api('/auth/session')).csrf_token !== csrf) throw Object.assign(new Error(),{status:401});
      el('corpus').append(...options); listed = true;
      return options.length ? '请选择语料快照，或创建空工作区。' : '没有获授权的语料，仍可创建空工作区。';
    }
    if (typeof page.next_cursor !== 'string' || !page.next_cursor || page.next_cursor === cursor) break;
    cursor = page.next_cursor;
  }
  throw new Error('invalid catalog pagination');
}
async function action(fn) {
  if (busy) return;
  busy = true; display('正在处理…'); let message;
  try { message = await fn(); }
  catch (e) {
    if (e.status === 401 || e.status === 403) { clearSession(); message = '请重新登录；不会自动重发之前的操作。'; }
    else if (pending) { message = '创建结果尚未确认。请稍后用原请求重试，不要刷新后重新创建。'; }
    else { message = '操作未完成，请检查服务或授权后重试。'; }
  } finally { busy = false; display(message); }
}
el('login-form').addEventListener('submit', event => {
  event.preventDefault(); action(async () => {
    const token = el('token').value; el('token').value = '';
    csrf = (await api('/auth/local/login','POST',{login_token:token})).csrf_token;
    return listCorpora();
  });
});
el('refresh').addEventListener('click', () => action(listCorpora));
el('logout').addEventListener('click', () => action(async () => {
  await api('/auth/logout','POST',{}, {'X-CSRF-Token':csrf}); clearSession(); return '已退出登录。';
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
    if (!/^s_[A-Za-z0-9_-]{8,64}$/.test(created.id)) throw new Error('invalid create response');
    pending = null; el('created').textContent = `已创建私有会话：${created.id}`;
    return '会话已创建，没有提交任何任务。';
  });
});
async function boot() {
  clearSession(); await action(async () => { csrf = (await api('/auth/session')).csrf_token; return listCorpora(); });
}
window.addEventListener('pageshow', e => { if (e.persisted) location.reload(); });
boot();
