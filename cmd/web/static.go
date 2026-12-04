package main

// chatPage 是单文件聊天界面：消息列表 + 输入框 + 发送/停止按钮。
// 通过 SSE(/api/stream) 接收运行过程，通过 /api/session 在刷新后重放历史。
const chatPage = `<!DOCTYPE html>
<html lang="zh">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>go-tiny-claw</title>
<style>
  * { box-sizing: border-box; }
  body { margin: 0; font: 14px/1.6 -apple-system, system-ui, sans-serif;
         background: #0d1117; color: #e6edf3; height: 100vh; display: flex; flex-direction: column; }
  #list { flex: 1; overflow-y: auto; padding: 16px; }
  .msg { margin: 8px 0; padding: 10px 12px; border-radius: 8px; white-space: pre-wrap; word-break: break-word; }
  .user { background: #1f6feb33; margin-left: 20%; }
  .assistant { background: #21262d; margin-right: 10%; }
  .tool { background: #1a1f26; color: #8b949e; font-family: ui-monospace, monospace; font-size: 12px; margin-right: 10%; }
  .thinking { color: #d29922; background: #d2992214; border-left: 3px solid #d2992280; margin-right: 10%; }
  .thinking.pending { font-style: italic; }
  .thinking summary { cursor: pointer; font-style: italic; user-select: none; }
  .thinking .body { margin-top: 6px; color: #b9a56b; }
  .status { color: #8b949e; font-size: 12px; margin: 4px 0; }
  #bar { display: flex; gap: 8px; padding: 12px; border-top: 1px solid #21262d; }
  textarea { flex: 1; resize: none; height: 52px; background: #0d1117; color: #e6edf3;
             border: 1px solid #30363d; border-radius: 8px; padding: 8px; font: inherit; }
  button { background: #238636; color: #fff; border: 0; border-radius: 8px; padding: 0 16px; cursor: pointer; }
  button:disabled { opacity: .5; cursor: default; }
  #stop { background: #da3633; }
</style>
</head>
<body>
<div id="list"></div>
<div id="bar">
  <textarea id="input" placeholder="输入任务，Enter 发送，Shift+Enter 换行"></textarea>
  <button id="send">发送</button>
  <button id="stop" disabled>停止</button>
</div>
<script>
const list = document.getElementById('list');
const input = document.getElementById('input');
const sendBtn = document.getElementById('send');
const stopBtn = document.getElementById('stop');
let busy = false;

function add(kind, text) {
  const d = document.createElement('div');
  d.className = 'msg ' + kind;
  d.textContent = text;
  list.appendChild(d);
  list.scrollTop = list.scrollHeight;
  return d;
}
function setBusy(v) { busy = v; sendBtn.disabled = v; stopBtn.disabled = !v; }

// 思考过程：运行中先放一条「思考中…」占位，正文到达后换成可折叠的思考块。
let pendingThought = null;
function clearPending() {
  if (pendingThought) { pendingThought.remove(); pendingThought = null; }
}
function addThought(text, open) {
  const d = document.createElement('details');
  d.className = 'msg thinking';
  d.open = open;
  const s = document.createElement('summary');
  s.textContent = '💭 思考过程';
  const b = document.createElement('div');
  b.className = 'body';
  b.textContent = text;
  d.appendChild(s);
  d.appendChild(b);
  list.appendChild(d);
  list.scrollTop = list.scrollHeight;
  return d;
}

// 刷新后重放历史：从事件日志渲染 user/assistant 消息；思考阶段的消息渲染成折叠块。
async function replay() {
  const res = await fetch('/api/session');
  const events = await res.json();
  for (const ev of events) {
    const d = ev.data || {};
    if (ev.type === 'user/message') add('user', d.content || '');
    else if (ev.type === 'assistant/message' && d.content) {
      if (d.phase === 'thinking') addThought(d.content, false);
      else add('assistant', d.content);
    }
  }
}

async function send() {
  const text = input.value.trim();
  if (!text) return;
  add('user', text);
  input.value = '';
  setBusy(true);
  await fetch('/api/message', { method: 'POST', headers: { 'Content-Type': 'application/json' },
                                 body: JSON.stringify({ text }) });
  input.focus();
}

sendBtn.onclick = send;
stopBtn.onclick = () => fetch('/api/cancel', { method: 'POST' });
input.onkeydown = (e) => {
  if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); send(); }
};

// 运行过程走 SSE：开始思考 / 思考正文 / 助手消息 / 工具调用与结果 / 结束。
const es = new EventSource('/api/stream');
es.onmessage = (e) => {
  const m = JSON.parse(e.data);
  // 任何后续事件都说明上一段思考已结束：占位要么被正文替换，要么（无正文或失败）撤掉。
  clearPending();
  switch (m.type) {
    case 'thinking': pendingThought = add('thinking pending', '💭 思考中…'); break;
    case 'thought': addThought(m.content, true); break;
    case 'message': add('assistant', m.content); break;
    case 'tool_call': add('tool', '🔧 ' + m.name + ' ' + (m.args || '')); break;
    case 'tool_result': add('tool', (m.is_error ? '❌ ' : '✅ ') + m.name + ': ' + (m.result || '')); break;
    case 'done':
      if (m.error) add('status', '结束: ' + m.error); else add('status', '完成');
      setBusy(false);
      break;
  }
};

replay();
</script>
</body>
</html>
`
