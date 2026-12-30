// The Slack cards of the dashboard. Run with: node --test scripts/inbox-slack-ui.test.cjs
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const app = fs.readFileSync(path.join(__dirname, '../web/dashboard/app.js'), 'utf8');
const settings = fs.readFileSync(path.join(__dirname, '../web/dashboard/settings.js'), 'utf8');

function harness(responses = {}) {
  const calls = [], toasts = [], timers = [], stored = [];
  const context = vm.createContext({
    URLSearchParams, console, crypto: require('node:crypto').webcrypto,
    window: { location: { origin: 'https://toolyard.example' }, addEventListener() {} },
    document: { addEventListener() {}, getElementById: () => null, querySelector: () => null, querySelectorAll: () => [] },
    navigator: {}, sessionStorage: { getItem: () => null, setItem: (...a) => stored.push(a), removeItem() {} },
    localStorage: { getItem: () => null, setItem: (...a) => stored.push(a) },
    setTimeout: (fn, ms) => { timers.push({ fn, ms }); return timers.length; }, clearTimeout: (id) => { if (timers[id - 1]) timers[id - 1].fn = null; },
    setInterval: () => 0, clearInterval() {}, confirm: () => true,
  });
  vm.runInContext(settings, context);
  vm.runInContext(app.slice(0, app.lastIndexOf('(async () => {')), context);
  Object.assign(context, { calls, toasts, responses });
  vm.runInContext(`
    el = (tag, attrs = {}, ...children) => ({ tag, attrs, children: children.flat(Infinity).filter(x => x != null && x !== false) });
    render = () => {};
    toast = (m) => { toasts.push(m); };
    api = async (path, opts = {}) => {
      calls.push({ path, method: opts.method || 'GET', body: opts.body });
      const r = responses[path];
      if (r && r.stack) throw r;
      return typeof r === 'function' ? r(opts.body || {}) : (r || {});
    };
    state.user = { id: 'u1', role: 'member', email: 'ada@example.com' };
    state.route = 'inbox'; state.inbox.loaded = true;
  `, context);
  return { calls, toasts, timers, stored, run: code => vm.runInContext(code, context) };
}
function text(node) {
  if (!node || typeof node !== 'object') return String(node == null ? '' : node);
  return (node.children || []).map(text).join(' ');
}
function nodes(node, tag) {
  if (!node || typeof node !== 'object') return [];
  return [...(node.tag === tag ? [node] : []), ...(node.children || []).flatMap(child => nodes(child, tag))];
}
const labels = tree => nodes(tree, 'button').map(n => text(n).trim());
function button(tree, label) {
  const b = nodes(tree, 'button').find(n => text(n).trim() === label);
  assert.ok(b, `no "${label}" button in: ${labels(tree).join(' | ')}`);
  return b;
}
// Objects made inside the page's context have another prototype.
const same = (got, want) => assert.deepEqual(JSON.parse(JSON.stringify(got)), want);
const tick = () => new Promise(resolve => setImmediate(resolve));

test('the Inbox offers Slack to a member only when the workspace has it', async () => {
  const off = harness({ '/v1/me/slack': { available: false, state: '' } });
  off.run('viewInbox()'); await tick();
  assert.equal(labels(off.run('viewInbox()')).some(l => /Slack/.test(l)), false);

  const h = harness({ '/v1/me/slack': { available: true, state: '', team: 'Acme' }, '/v1/me/slack/connect': { available: true, state: 'pending', team: 'Acme', account: 'ada.l' } });
  h.run('viewInbox()'); await tick();
  button(h.run('viewInbox()'), 'Connect Slack').attrs.on.click();
  const buttons = nodes(h.run('viewInbox()'), 'button').filter(n => text(n).trim() === 'Connect Slack');
  assert.equal(buttons.length, 2, 'the header button and the panel button');
  await buttons[1].attrs.on.click();
  same(h.calls.at(-1), { path: '/v1/me/slack/connect', method: 'POST', body: {} });
  const panel = h.run('viewInbox()');
  button(panel, 'Confirm in Slack');
  assert.match(text(panel), /We sent a message to ada\.l in Acme/);
});

test('the page notices when the person confirms in Slack, and stops asking', async () => {
  const answers = [{ available: true, state: 'pending', account: 'ada.l' }, { available: true, state: 'active', account: 'ada.l', has_passkey: false }];
  const h = harness({ '/v1/me/slack': () => answers.shift() });
  await h.run('loadMySlack()');
  const waiting = h.timers.filter(t => t.fn && t.ms === 4000);
  assert.equal(waiting.length, 1);
  await waiting[0].fn(); await tick();
  same(h.toasts, ['Slack is connected.']);
  assert.equal(h.timers.filter(t => t.fn && t !== waiting[0]).length, 0);
  assert.equal(nodes(h.run('renderMySlackPanel()'), 'input').length, 0, 'no passkey choice without a passkey');
});

test('while toolyard connects a person by itself, the page says so, waits a while, and lets them say no', async () => {
  const soon = { available: true, state: '', team: 'Acme', auto: true };
  let answer = soon;
  const h = harness({ '/v1/me/slack': () => answer, '/v1/me/slack/disconnect': { available: true, state: '', team: 'Acme', auto: false },
    '/v1/me/slack/connect': { available: true, state: 'pending', team: 'Acme', account: 'ada.l' } });
  await h.run('loadMySlack()');
  const panel = h.run('renderMySlackPanel()');
  assert.match(text(panel), /connects your Slack account in Acme by itself/);
  button(panel, 'Connect now');
  for (let i = 0; i < 12; i++) {
    const next = h.timers.filter(t => t.fn && t.ms === 15000).at(-1);
    if (!next) break;
    const ask = next.fn; next.fn = null;
    await ask();
  }
  assert.equal(h.calls.filter(c => c.path === '/v1/me/slack').length, 9, 'it stops asking');
  answer = { available: true, state: 'active', account: 'ada.l' };
  await h.run('loadMySlack()');
  same(h.toasts, ['Slack is connected.']);

  answer = soon;
  await h.run('loadMySlack()');
  // A guest of the workspace has the same address and is not connected
  // without a press: the page names no wrong cause and leads to the question.
  assert.match(text(h.run('renderMySlackPanel()')), /press Connect now: it says what is missing, or asks you to confirm in Slack/);
  await button(h.run('renderMySlackPanel()'), 'Connect now').attrs.on.click();
  assert.match(text(h.run('renderMySlackPanel()')), /Press Connect in that message/);

  await h.run('loadMySlack()');
  await button(h.run('renderMySlackPanel()'), 'Do not connect').attrs.on.click();
  assert.equal(h.calls.at(-1).path, '/v1/me/slack/disconnect');
  button(h.run('renderMySlackPanel()'), 'Connect Slack');
});

test('an admin chooses if people are connected automatically', async () => {
  const slack = { configured: false, enabled: false, connection: 'off', manifest_url: 'https://api.slack.com/apps?new_app=1' };
  const on = { ...slack, configured: true, enabled: true, team: 'Acme', connection: 'connected', people: 3, auto_connect: true, waiting: 1 };
  const h = harness({ '/v1/chat/status': { slack }, '/v1/chat/slack/configure': b => ({ slack: { ...on, auto_connect: b.auto_connect, waiting: 0 } }),
    '/v1/chat/slack/auto_on': { slack: on }, '/v1/chat/slack/auto_off': { slack: { ...on, auto_connect: false, waiting: 0 } }, '/v1/me/slack': { available: true, state: '' } });
  await h.run('loadChatStatus()');
  const box = () => nodes(h.run('renderSlackCard()'), 'input').find(n => n.attrs.type === 'checkbox');
  assert.equal(box().attrs.checked, true, 'on in the setup form');
  h.run(`slackUI.bot = 'xoxb-1'; slackUI.app = 'xapp-1'`);
  const card = h.run('renderSlackCard()');
  nodes(card, 'input').find(n => n.attrs.type === 'checkbox').attrs.on.change({ target: { checked: false } });
  await button(card, 'Save and turn on').attrs.on.click();
  same(h.calls.find(c => c.path === '/v1/chat/slack/configure').body, { bot_token: 'xoxb-1', app_token: 'xapp-1', auto_connect: false });
  assert.equal(box().attrs.checked, false);
  await box().attrs.on.change({ target: { checked: true } });
  assert.equal(h.calls.filter(c => c.method === 'POST').at(-1).path, '/v1/chat/slack/auto_on');
  assert.equal(box().attrs.checked, true);
  assert.match(text(h.run('renderSlackCard()')), /3 connected accounts · 1 member not connected yet/);
  // Another app keeps the choice.
  await button(h.run('renderSlackCard()'), 'Replace tokens').attrs.on.click();
  assert.equal(box().attrs.checked, true);
  button(h.run('renderSlackCard()'), 'Cancel').attrs.on.click();
  await box().attrs.on.change({ target: { checked: false } });
  assert.equal(h.calls.filter(c => c.method === 'POST').at(-1).path, '/v1/chat/slack/auto_off');
});

test('a first question that fails is asked again, without a reload', async () => {
  const answers = [() => { throw Object.assign(new Error('the gateway restarts'), { status: 502 }); }, () => ({ available: true, state: '', team: 'Acme' })];
  const h = harness({ '/v1/me/slack': () => answers.shift()() });
  h.run('viewInbox()'); await tick();
  assert.equal(labels(h.run('viewInbox()')).some(l => /Slack/.test(l)), false);
  const again = h.timers.filter(t => t.fn === h.run('loadMySlack'));
  assert.equal(again.length, 1);
  await again[0].fn(); await tick();
  button(h.run('viewInbox()'), 'Connect Slack');
  assert.equal(h.calls.filter(c => c.path === '/v1/me/slack').length, 2);
});

test('a person with a passkey chooses if Slack may accept high-risk calls', async () => {
  const h = harness({ '/v1/me/slack': { available: true, state: 'active', account: 'ada.l', has_passkey: true, skip_passkey: false },
    '/v1/me/slack/passkey': b => ({ available: true, state: 'active', has_passkey: true, skip_passkey: b.skip }) });
  await h.run('loadMySlack()');
  const box = nodes(h.run('renderMySlackPanel()'), 'input')[0];
  assert.equal(box.attrs.checked, false);
  await box.attrs.on.change({ target: { checked: true } });
  same(h.calls.at(-1).body, { skip: true });
  assert.equal(nodes(h.run('renderMySlackPanel()'), 'input')[0].attrs.checked, true);
});

test('an admin saves the two tokens; they stay out of storage and go away after the save and at sign-out', async () => {
  const slack = { configured: false, enabled: false, connection: 'off', manifest_url: 'https://api.slack.com/apps?new_app=1' };
  const h = harness({ '/v1/chat/status': { slack }, '/v1/chat/slack/configure': { ok: true, slack: { ...slack, configured: true, enabled: true, team: 'Acme', connection: 'connected', people: 1 } },
    '/v1/me/slack': { available: true, state: '' } });
  await h.run('loadChatStatus()');
  let card = h.run('renderSlackCard()');
  assert.equal(nodes(card, 'a')[0].attrs.href, slack.manifest_url);
  await button(card, 'Save and turn on').attrs.on.click();
  assert.equal(h.calls.some(c => c.path === '/v1/chat/slack/configure'), false, 'empty tokens are not sent');
  const [bot, appToken] = nodes(card, 'input').filter(n => n.attrs.type === 'password');
  assert.equal(bot.attrs.type, 'password'); assert.equal(appToken.attrs.type, 'password');
  bot.attrs.on.input({ target: { value: ' xoxb-secret ' } });
  appToken.attrs.on.input({ target: { value: 'xapp-secret' } });
  await button(h.run('renderSlackCard()'), 'Save and turn on').attrs.on.click();
  same(h.calls.find(c => c.path === '/v1/chat/slack/configure').body, { bot_token: 'xoxb-secret', app_token: 'xapp-secret', auto_connect: true });
  assert.equal(h.run('slackUI.bot + slackUI.app'), '');
  card = h.run('renderSlackCard()');
  assert.match(text(card), /Workspace: Acme · 1 connected account/);
  for (const label of ['Turn off', 'Replace tokens', 'Remove']) button(card, label);
  h.run(`slackUI.bot = 'xoxb-left'; ibClearDrafts()`);
  assert.equal(h.run('slackUI.bot'), '');
  assert.equal(JSON.stringify(h.stored).includes('xoxb'), false);
});

test('a refused token shows why and keeps what was typed', async () => {
  const h = harness({ '/v1/chat/status': { slack: { configured: false } }, '/v1/chat/slack/configure': new Error('the two tokens belong to different Slack apps') });
  await h.run('loadChatStatus()');
  h.run(`slackUI.bot = 'xoxb-1'; slackUI.app = 'xapp-1'`);
  await button(h.run('renderSlackCard()'), 'Save and turn on').attrs.on.click();
  const card = h.run('renderSlackCard()');
  assert.match(text(card), /different Slack apps/);
  assert.equal(nodes(card, 'input')[0].attrs.value, 'xoxb-1');
});

test('a decision in Slack is named in the history', () => {
  const h = harness();
  assert.equal(h.run('DECIDED_VIA_LABEL.slack'), 'Slack');
});
