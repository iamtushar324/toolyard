// The notes for agents in the server edit form. Run with: node --test scripts/server-guidance-ui.test.cjs
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const app = fs.readFileSync(path.join(__dirname, '../web/dashboard/app.js'), 'utf8');
const settings = fs.readFileSync(path.join(__dirname, '../web/dashboard/settings.js'), 'utf8');

function harness() {
  const requests = [];
  const context = vm.createContext({
    URLSearchParams, console, crypto: require('node:crypto').webcrypto,
    window: { location: { origin: 'https://stage.example' }, addEventListener() {} },
    document: { addEventListener() {}, getElementById: () => null, querySelector: () => null },
    navigator: {}, sessionStorage: { getItem: () => null, setItem() {} },
    localStorage: { getItem: () => null },
    setTimeout: () => 0, clearTimeout() {}, setInterval: () => 0,
    confirm: () => true,
  });
  vm.runInContext(settings, context);
  vm.runInContext(app.slice(0, app.lastIndexOf('(async () => {')), context);
  context.requests = requests;
  vm.runInContext(`
    el = (tag, attrs = {}, ...children) => ({ tag, attrs, children: children.flat(Infinity).filter(x => x != null && x !== false) });
    uiIcon = name => el('span', {}, name);
    render = () => {};
    toast = () => {};
    reloadServers = async () => {};
    loadOAuthStatus = async () => {};
    api = async (path, opts) => { requests.push({ path, opts }); return {}; };
    state.user = { id: 'test', role: 'admin' };
  `, context);
  return { context, requests, run: code => vm.runInContext(code, context) };
}
const plain = v => JSON.parse(JSON.stringify(v));
function find(node, id) {
  if (!node || typeof node !== 'object') return null;
  if (node.attrs && node.attrs.id === id) return node;
  for (const c of node.children || []) { const hit = find(c, id); if (hit) return hit; }
  return null;
}
const server = `{ name: 'tracker', transport: 'http', url: 'https://tracker.example/mcp', enabled: true,
  guidance: { note: 'Agents write here.', preferred: true, tools: { save_issue: 'Ids: keys like ABC-1.' } } }`;

test('the form shows the saved notes and sends only what changed', async () => {
  const h = harness();
  h.run(`openServerEdit(${server})`);
  const form = h.run('renderServerEditModal()');
  assert.equal(find(form, 'srv-edit-note').attrs.value, 'Agents write here.');
  assert.equal(find(form, 'srv-edit-preferred').attrs.checked, true);
  assert.equal(find(form, 'srv-edit-tool-notes').attrs.value, 'save_issue: Ids: keys like ABC-1.');
  await h.run('saveServerEdit()');
  assert.equal(h.requests.length, 0);

  h.run(`openServerEdit(${server})`);
  find(h.run('renderServerEditModal()'), 'srv-edit-tool-notes').attrs.on.input({ target: { value: 'save_issue: Ids: keys like ABC-1.\n\nget_issue:  One at a time. ' } });
  await h.run('saveServerEdit()');
  assert.deepEqual(plain(h.requests), [{ path: '/v1/servers/tracker/guidance', opts: { method: 'PUT',
    body: { note: 'Agents write here.', preferred: true, tools: { save_issue: 'Ids: keys like ABC-1.', get_issue: 'One at a time.' } } } }]);
});

test('a tool name with a colon or a space, and a saved note, stay as they are', async () => {
  const h = harness();
  const tools = { 'repo:create': 'Ask first.\nThen create.', 'Save Issue': 'Keys: ABC-1', repo: 'x: y' };
  h.context.tools = tools;
  h.run(`openServerEdit({ name: 'tracker', transport: 'http', url: 'https://tracker.example/mcp', enabled: true, guidance: { tools } })`);
  const text = h.run('state.serverEditModal.toolNotes');
  assert.equal(text, 'repo:create: Ask first. Then create.\nSave Issue: Keys: ABC-1\nrepo: x: y');
  // Only the preference changed: the notes go back as they were saved.
  h.run('state.serverEditModal.preferred = true');
  await h.run('saveServerEdit()');
  assert.deepEqual(plain(h.requests[0].opts.body), { preferred: true, tools });

  h.run(`openServerEdit({ name: 'tracker', transport: 'http', url: 'https://tracker.example/mcp', enabled: true, guidance: { tools } })`);
  h.context.notes = text.replace('Keys: ABC-1', 'Keys: ABC-2') + '\nrepo:delete: never\nrun:fast';
  h.run('state.serverEditModal.toolNotes = notes');
  await h.run('saveServerEdit()');
  assert.deepEqual(plain(h.requests[1].opts.body), { tools: { ...tools, 'Save Issue': 'Keys: ABC-2', 'repo:delete': 'never', run: 'fast' } });
});

test('clearing every field clears the notes', async () => {
  const h = harness();
  h.run(`openServerEdit(${server}); Object.assign(state.serverEditModal, { note: ' ', preferred: false, toolNotes: '' })`);
  await h.run('saveServerEdit()');
  assert.deepEqual(plain(h.requests[0].opts.body), {});
});

test('a line that is not a note is refused before anything is sent, with the error in view', async () => {
  const h = harness();
  const shown = [];
  h.context.document.querySelector = q => ({ scrollIntoView() { shown.push(q); } });
  for (const [notes, want] of [['save_issue', /must look like/], ['two words: x', /must look like/], ['a: 1\na: 2', /two notes/], ['a: ' + 'x'.repeat(401), /at most 400/]]) {
    h.run(`openServerEdit(${server})`);
    h.context.notes = notes;
    h.run('state.serverEditModal.toolNotes = notes');
    await h.run('saveServerEdit()');
    assert.match(h.run('state.serverEditModal.error'), want);
  }
  assert.deepEqual(shown, Array(4).fill('.server-edit .err'));
  assert.equal(h.requests.length, 0);
});
