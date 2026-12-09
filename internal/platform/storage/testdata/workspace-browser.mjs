// Run only from the isolated TestPostgresWebOutputProcess fixture. No external
// packages or network debugger: a fresh Chrome profile, CDP over inherited pipes.
import {spawn} from 'node:child_process';
import {readFile} from 'node:fs/promises';
import {once} from 'node:events';
import {setTimeout as sleep} from 'node:timers/promises';

const [chrome, profile, origin, fixtureFile] = process.argv.slice(2);
if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(origin)) throw Error('requires loopback fixture');
const credentials = JSON.parse(await readFile(fixtureFile, 'utf8'));
const child = spawn(chrome, ['--headless', '--remote-debugging-pipe', `--user-data-dir=${profile}`, '--no-first-run',
  '--no-default-browser-check','--disable-background-networking','--disable-component-update','--disable-sync',
  '--disable-extensions','--no-proxy-server','--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1','about:blank'], {stdio:['ignore','ignore','ignore','pipe','pipe']});
const exited = once(child, 'exit');
let buffer = '', serial = 0, sessionId, stage = 'start', creates = 0;
const pending = new Map();
child.stdio[4].setEncoding('utf8').on('data', chunk => {
  buffer += chunk; let i;
  while ((i = buffer.indexOf('\0')) >= 0) {
    const m = JSON.parse(buffer.slice(0, i)); buffer = buffer.slice(i+1);
    if (m.method === 'Network.requestWillBeSent' && m.params.request.url === origin+'/api/v1/sessions' && m.params.request.method === 'POST') creates++;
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
async function waitFor(expr) {
  for (let i=0;i<160;i++) { if (await evaluate(expr)) return; await sleep(50); }
  throw Error('UI condition not reached');
}
async function signIn(index) {
  await waitFor(`document.querySelector('#signin')?.hidden === false && !document.querySelector('#token').disabled`);
  await evaluate(`document.querySelector('#token').value=${JSON.stringify(credentials[index].login_token)};document.querySelector('#login-form').requestSubmit()`);
  await waitFor(`document.querySelector('#workspace')?.hidden === false && !document.querySelector('#create').disabled`);
}
try {
  const target = await cmd('Target.createTarget',{url:'about:blank'});
  ({sessionId} = await cmd('Target.attachToTarget',{targetId:target.targetId,flatten:true}));
  await cmd('Page.enable'); await cmd('Network.enable'); await cmd('Page.navigate',{url:origin+'/'});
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
  stage='reload read-only'; const start=await evaluate('performance.timeOrigin'); await cmd('Page.reload');
  await waitFor(`performance.timeOrigin!==${start} && document.querySelector('#workspace')?.hidden===false && !document.querySelector('#create').disabled`);
  if(creates!==2)throw Error();
  stage='switch user';await evaluate(`document.querySelector('#logout').click()`);await signIn(1);
  if(!await evaluate(`document.querySelector('#corpus').options.length===1 && document.querySelector('#created').textContent===''`))throw Error();
  stage='other user empty workspace';await evaluate(`document.querySelector('#create-form').requestSubmit()`);
  await waitFor(`document.querySelector('#created').textContent.includes('s_')`);if(creates!==3)throw Error();
} catch {
  console.error('workspace browser check failed at: '+stage);process.exitCode=1;
} finally {
  try { await cmd('Browser.close',{},null); } catch { child.kill(); }
  if(child.exitCode===null && child.signalCode===null) child.kill(); await exited;
}
