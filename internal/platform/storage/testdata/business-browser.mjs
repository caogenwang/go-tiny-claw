// Real process only. Observe Chrome's network events without replacing fetch or SSE.
import assert from 'node:assert/strict';
import {readFile} from 'node:fs/promises';
import {once} from 'node:events';
import {createRequire} from 'node:module';
const {chromium} = createRequire(import.meta.url)('playwright-core');
const [executablePath, origin, loginFile, scenario, group] = process.argv.slice(2);
assert.match(origin, /^http:\/\/127\.0\.0\.1:\d+$/);
let stage = 'launch', browser;
const bootStatus = new Map(['/', '/assets/workspace.js', '/assets/workspace.css', '/auth/session'].map(path => [origin + path, 0]));
try {
  browser = await chromium.launch({executablePath, headless:true, args:[
    '--no-proxy-server', '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1'
  ]});
  const page = await browser.newPage();
  page.setDefaultTimeout(8000);
  const network = await page.context().newCDPSession(page);
  await network.send('Network.enable');
  const synced = Promise.withResolvers();
  let leaked = false, pageError = false, creates = 0, submits = 0;
  let streams = 0, expired = 0, gone = 0;
  const booking = scenario.startsWith('booking');
  const bookingPosts = [];
  const submission = scenario.startsWith('submission');
  const submissionPosts = [];
  const archived = scenario.startsWith('archived');
  const offline = scenario === 'offline';
  let expiredHandshakes = 0;
  page.on('response', r => {
    if (r.status() === 410 && r.url().includes('/events?')) gone++;
    if (r.status() === 410 && r.url().includes('/stream?')) expiredHandshakes++;
  });
  network.on('Network.eventSourceMessageReceived', ({eventName, data}) => {
    if (/business_result|TR-4107|128560|selection_ref/.test(data)) leaked = true;
    if (eventName === 'stream_error' && JSON.parse(data).error.code === 'evidence_expired') expired++;
    if (eventName === 'run_sync') synced.resolve(JSON.parse(data));
  });
  page.on('pageerror', () => { pageError = true; });
  page.on('request', request => {
    if (request.url().includes('/stream?')) streams++;
    if (request.method() !== 'POST') return;
    const path = new URL(request.url()).pathname;
    if (path.startsWith('/api/v1/travel/hotel-bookings/')) bookingPosts.push(path.split('/').pop());
    if (path.startsWith('/api/v1/travel/expense-submissions/')) submissionPosts.push(path.split('/').pop());
    if (path === '/api/v1/sessions') creates++;
    if (path.endsWith('/runs')) submits++;
  });
  const observeBoot = response => {
    if (bootStatus.has(response.url())) bootStatus.set(response.url(), response.status());
  };
  page.on('response', observeBoot);
  stage = 'load sign-in page';
  const initial = await page.goto(origin + '/', {waitUntil:'domcontentloaded'});
  assert.equal(initial.status(), 200);
  stage = 'wait for sign-in form';
  // The deferred workspace script sets busy synchronously before DOMContentLoaded.
  await page.locator('#signin #token:enabled').waitFor();
  page.off('response', observeBoot);
  stage = 'initial session status';
  assert.equal(bootStatus.get(origin + '/auth/session'), 401);
  stage = 'login';
  const [owner] = JSON.parse(await readFile(loginFile, 'utf8'));
  await page.locator('#token').fill(owner.login_token);
  const [login] = await Promise.all([
    page.waitForResponse(r => r.url() === origin + '/auth/local/login'),
    page.locator('#login-form button').click()
  ]);
  stage = 'login HTTP ' + login.status();
  assert.equal(login.status(), 200);
  stage = 'load workspace';
  await page.locator('#start-business').waitFor();
  const card = page.locator('#business-card');
  const show = async text => {
    stage = 'card: ' + scenario;
    await card.filter({hasText:text}).waitFor();
  };
  let result = {};
  const retry = Promise.withResolvers();
  if (group) {
    stage = 'restore conversation';
    // A hash-only navigation would not boot the workspace again.
    await page.goto('about:blank');
    // Fail the first handshake, then hold the actual retry until the archive
    // commits. Both the 410 and the history probe come from the real server.
    if (offline) {
      let first = true;
      await page.route('**/stream?*', route => {
        if (first) { first = false; return route.abort('failed'); }
        retry.resolve(route);
      }, {times:2});
    }
    await page.goto(origin + '/#conversation=' + encodeURIComponent(group));
  } else {
    stage = 'choose business';
    await page.locator('#start-business').click();
    const expense = submission || scenario === 'expense' || scenario === 'stale';
    if (expense) await page.locator('#expense-case').selectOption({index:1});
    const date = days => new Date(Date.now() + (days*24+8)*3600000).toISOString().slice(0,10);
    const span = booking ? `${date(3)}到${date(4)}` : '明天到后天';
    await page.locator('#prompt').fill(expense ? '帮我预审选中的报销单' : `北京国贸酒店，${span}，两个人，每晚预算600元`);
    stage = 'submit';
    const [response] = await Promise.all([
      page.waitForResponse(r => r.request().method() === 'POST' && r.url().endsWith('/runs')),
      page.locator('#submit-prompt').click()
    ]);
    assert.equal(response.status(), 202);
    const {id, session_id, status} = await response.json();
    assert.equal(status, 'queued');
    result = {id, session:session_id, group:new URLSearchParams(new URL(page.url()).hash.slice(1)).get('conversation')};
    if (scenario !== 'expense' && !booking && !submission) {
      stage = 'queued task';
      await page.locator('.runs-panel summary').click();
      const stop = page.locator(`[data-cancel-run="${id}"]`);
      await stop.waitFor();
      if (scenario === 'cancel') await stop.click();
    }
  }
  switch (scenario) {
    case 'offline':
    case 'archive':
    case 'archived':
    case 'expense':
      await show('TR-4107');
      assert.match(await card.innerText(), /¥1285\.60/);
      break;
    case 'submission':
    case 'submission-source':
    case 'submission-restored':
    case 'submission-reconcile': {
      const click = async name => {
        stage = name;
        await card.getByRole('button',{name,exact:true}).click();
      };
      if (!group) await show('准备 Mock 报销');
      if (scenario === 'submission') {
        await click('准备 Mock 报销');
        await show('冻结金额：¥1285.60');
        assert.match(await card.innerText(), /TR-4107/);
        await click('确认以上报销信息');
        await show('已确认 · 尚未提交');
        await click('提交 Mock 报销');
      } else if (scenario === 'submission-reconcile') {
        await show('提交结果未知');
        assert.doesNotMatch(await card.innerText(), /提交 Mock 报销/);
        await click('核对原报销记录');
      }
      if (scenario !== 'submission-source') await show('Mock 报销提交成功');
      assert.deepEqual(submissionPosts,scenario === 'submission' ? ['prepare','confirm','submit'] : scenario === 'submission-reconcile' ? ['reconcile'] : []);
      break;
    }
    case 'archived-denied':
    case 'denied':
      await show('所选资料不可用');
      assert.doesNotMatch(await page.locator('body').innerText(), /TR-4107|1285\.60/);
      break;
    case 'hotel': await show('模拟国贸酒店'); break;
    case 'booking':
    case 'booking-source':
    case 'booking-restored': {
      const click = async name => {
        stage = name;
        await card.getByRole('button',{name,exact:true}).click();
      };
      await show('模拟国贸酒店');
      if (scenario !== 'booking-restored') await show('准备 Mock 预订');
      if (scenario === 'booking') {
        await click('准备 Mock 预订');
        await show('入住人数：2 人');
        assert.match(await card.innerText(), /含税总价：¥490\.00/);
        await click('确认以上预订信息');
        await show('已确认 · 尚未提交');
        await click('提交 Mock 预订');
      }
      if (scenario !== 'booking-source') await show('Mock 预订成功');
      assert.deepEqual(bookingPosts, scenario === 'booking' ? ['prepare','confirm','submit'] : []);
      break;
    }
    case 'cancel': await show('用户请求停止'); break;
    case 'stale': case 'queued': break;
    default: throw Error('unknown scenario');
  }
  if (!archived && !offline) {
    stage = 'run_sync';
    await page.locator('#stream-status').filter({hasText:'已连接'}).waitFor();
    const sync = await Promise.race([
      synced.promise,
      new Promise(resolve => setTimeout(resolve, 5000).unref())
    ]);
    assert.equal(sync.refresh_runs, true);
    assert.equal(sync.session_id, group ? await page.locator('#sessions').inputValue() : result.session);
  }
  if (scenario === 'archive' || archived || offline) {
    if (offline) {
      stage = 'retry interrupted handshake';
      const route = await Promise.race([
        retry.promise, new Promise((_, reject) => setTimeout(() => reject(Error('no retry')), 8000).unref())
      ]);
      assert.equal(streams, 2);
      const online = once(process.stdin, 'data');
      process.stdout.write('ready\n');
      const [signal] = await online;
      process.stdin.pause();
      assert.equal(signal.toString(), 'online\n');
      await route.continue();
    } else if (!archived) process.stdout.write('ready\n');
    stage = 'archive expiry';
    await page.locator('#stream-status').filter({hasText:'原始记录已过期'}).waitFor({timeout:14000});
    await show(scenario === 'archived-denied' ? '所选资料不可用' : 'TR-4107');
    stage = 'no stale message or reconnect';
    const atExpiry = streams;
    await page.waitForTimeout(800); // exceeds the first two reconnect delays
    assert.doesNotMatch(await page.locator('#messages').innerText(), /预审选中的报销单/);
    assert.equal(streams, atExpiry);
    assert.equal(expiredHandshakes, offline ? 1 : 0);
    assert.equal(streams, offline ? 2 : archived ? 0 : 1);
    assert.equal(expired, archived || offline ? 0 : 1);
    assert.equal(gone, archived || offline ? 1 : 0);
  }
  stage = 'privacy and submission counts';
  assert.ok(!leaked && !pageError);
  assert.equal(creates, group ? 0 : 1);
  assert.equal(submits, group ? 0 : 1);
  process.stdout.write(JSON.stringify(result));
} catch (err) {
  // Never print Playwright call logs, credentials, URLs or page content.
  const failure = err.name === 'TimeoutError' ? 'timeout' : err.code === 'ERR_ASSERTION' ? 'assertion' : 'error';
  process.stderr.write(`${stage}: ${failure}; boot HTTP html/js/css/session=${[...bootStatus.values()].join('/')}`);
  process.exitCode = 1;
} finally {
  await browser?.close();
}
