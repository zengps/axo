import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { Children, act, createElement as h, isValidElement } from 'react';
import { createRoot } from 'react-dom/client';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider, defaultScheduler, notifyManager } from '@tanstack/react-query';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

const owner = { id: 'gid://axonhub/User/8', isOwner: true, preferLanguage: 'en', projects: [], scopes: ['*'] };
const project = 'gid://axonhub/Project/42', other = 'gid://axonhub/Project/25';
const endpoint = '/admin/axo/access-recipients', token = 'fixture-owner-session';
const local = new Map([['axonhub_selected_project_id', project]]);
const session = new Map([['axonhub_access_token', token], ['axonhub_user_info', JSON.stringify(owner)]]);
const globals = Object.getOwnPropertyDescriptors(globalThis);
let server, ui, RecipientEditor, projects, auth, keyColumn, KeysProvider;
const i18n = createInstance();

before(async () => {
  for (const [key, store] of [['localStorage', local], ['sessionStorage', session]]) {
    Object.defineProperty(globalThis, key, { configurable: true, value: {
      getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: (k) => store.delete(k),
    } });
  }
  server = await createServer({
    configFile: false, root: fileURLToPath(new URL('../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../', import.meta.url)) } }, esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] }, server: { middlewareMode: true, hmr: false, watch: null }, appType: 'custom',
  });
  const load = (file) => server.ssrLoadModule('/src/features/apikeys/' + file);
  ui = await load('components/managed-recipients.tsx');
  ({ RecipientEditor } = await load('components/managed-recipient-editor.tsx'));
  ({ useProjectStore: projects } = await server.ssrLoadModule('/src/stores/projectStore.ts'));
  ({ useAuthStore: auth } = await server.ssrLoadModule('/src/stores/authStore.ts'));
  ({ default: KeysProvider } = await load('context/apikeys-context.tsx'));
  const { createColumns } = await load('components/apikeys-columns.tsx');
  const resources = {};
  for (const language of ['en', 'zh-CN']) {
    resources[language] = { translation: Object.assign({}, ...['base', 'apikeys'].map((file) =>
      JSON.parse(readFileSync(new URL(`../../locales/${language}/${file}.json`, import.meta.url), 'utf8')))) };
  }
  await i18n.init({ lng: 'en', keySeparator: false, resources });
  keyColumn = createColumns(i18n.t, true).find((c) => c.accessorKey === 'key');
});
after(async () => {
  await server?.close();
  for (const key of ['localStorage', 'sessionStorage']) {
    if (globals[key]) Object.defineProperty(globalThis, key, globals[key]); else delete globalThis[key];
  }
});
const wrap = (client, node) => h(QueryClientProvider, { client }, h(I18nextProvider, { i18n }, node));

test('entry requires an explicitly capable instance, authenticated system owner and selected project; ordinary labelled keys keep copy/view', async (t) => {
  const client = new QueryClient();
  t.after(() => client.clear());
  t.mock.method(globalThis, 'fetch', () => { throw new Error('No network allowed'); });
  const entry = () => renderToStaticMarkup(wrap(client, h(ui.ManagedRecipientsEntry)));
  client.setQueryData(['me'], owner);
  assert.equal(entry(), '');
  for (const capabilities of [undefined, {}, { managedRecipients: false }, { managedRecipients: 'true' }]) {
    client.setQueryData(['systemStatus'], { isInitialized: true, capabilities });
    assert.equal(entry(), '');
  }
  client.setQueryData(['systemStatus'], { isInitialized: true, capabilities: { managedRecipients: true } });
  assert.equal(entry(), '', 'a global cached /me is not proof for this session/project');
  const proof = ['managedRecipientOwner', owner.id, project, 0];
  client.setQueryData(proof, false);
  assert.equal(entry(), '');
  client.setQueryData(proof, true);
  assert.match(entry(), /data-testid="managed-recipients-open"/);
  session.delete('axonhub_access_token');
  try { assert.equal(entry(), '', 'a stale successful /me without this session is not an owner'); }
  finally { session.set('axonhub_access_token', token); }
  assert.equal(client.getQueryCache().findAll({ queryKey: ['managedRecipients'] }).length, 0);
  assert.equal(globalThis.fetch.mock.callCount(), 0);

  const cell = (key) => renderToStaticMarkup(wrap(client, h(KeysProvider, null,
    keyColumn.cell({ row: { original: { key, recipientLabel: 'Same display name' }, getValue: () => key } }))));
  const reference = 'axo-recipient-hash-v1:' + 'ab'.repeat(32);
  assert.match(cell(reference), /Managed key · visible only at issuance/);
  assert.doesNotMatch(cell(reference), /title="Copy"|axo-recipient-hash-v1/);
  assert.match(cell(reference), /View key details \(no secret\)/);
  assert.match(cell('fixture-ordinary-key'), /title="Copy"/);
  assert.match(cell('fixture-ordinary-key'), /title="View"/);
});

function find(node, match) {
  if (!isValidElement(node)) return;
  if (match(node)) return node;
  for (const child of Children.toArray(node.props.children)) {
    const result = find(child, match);
    if (result) return result;
  }
}

// Mount the actual entry -> keyed dialog -> panel -> list/form/receipt. Like the channel sorting
// consumer test, probe the React elements and invoke their real control callbacks, without a
// browser, portal, app server or real fetch. No component, store or query hook is replaced.
function inspectEntry(view) {
  function Entry() {
    const element = ui.ManagedRecipientsEntry();
    view.entry = element;
    return element && h(Launcher, { key: element.key, element });
  }
  function Launcher({ element }) {
    view.dialog = element.type(element.props);
    const panel = find(view.dialog, (n) => n.type === ui.ManagedRecipientPanel);
    if (!panel) view.body = null;
    return panel ? h(Panel, panel.props) : null;
  }
  function Panel(props) {
    view.panel = ui.ManagedRecipientPanel(props);
    const body = find(view.panel, (n) => n.type === ui.RecipientList || n.type === RecipientEditor || n.props.receipt);
    if (!body) view.body = null;
    return body ? h(Body, { key: body.key ?? body.type.name, element: body }) : null;
  }
  function Body({ element }) {
    view.body = element.type(element.props);
    const picker = find(view.body, (n) => typeof n.props.setIds === 'function');
    return picker ? h(Picker, { element: picker }) : null;
  }
  function Picker({ element }) { view.picker = element.type(element.props); return null; }
  return Entry;
}

test('selected project owner manages independent same-name people: cancel, zero access, edit, conflict, issue once and discard', async (t) => {
  const a = '00000000-0000-4000-8000-00000000000a', b = '00000000-0000-4000-8000-00000000000b';
  const first = { id: a, name: '同名', enabled: true, revision: '1', channel_ids: [7], keys: [{ id: 3, name: 'Existing', status: 'enabled', key: 'must-not-cache' }] };
  const second = { id: b, name: '同名', enabled: true, revision: '8', channel_ids: [], keys: [] };
  const channels = [7, 19].map((id) => ({ id, name: 'Matching names', status: id === 7 ? 'enabled' : 'disabled' }));
  let snapshot = { channels, recipients: [first, second] }, readStatus = 200, writeReply = () => Response.json({});
  let remoteOwner = { ...owner, isOwner: false, projects: [{ projectID: project, isOwner: true, scopes: ['*'] }] };
  const proofs = [], clipboard = [];
  const calls = [], secret = 'fixture-once-only-key', call = (method, path, body = null, gid = project) => [method, path, body, gid];
  t.mock.method(globalThis, 'fetch', async (url, { headers, method, body }) => {
    if (url === '/admin/graphql') {
      assert.equal(JSON.parse(body).operationName, 'ManagedRecipientOwner');
      assert.equal(headers.Authorization, `Bearer ${token}`);
      proofs.push(headers['X-Project-ID']);
      return Response.json({ data: { me: remoteOwner } });
    }
    calls.push(call(method, url, body ? JSON.parse(body) : null, headers['X-Project-ID']));
    assert.equal(headers.Authorization, `Bearer ${token}`);
    if (url === endpoint && method === 'GET') return Response.json(readStatus === 200 ? snapshot : { error: 'private denial detail' }, { status: readStatus });
    if (url.startsWith(endpoint) && (method === 'POST' || method === 'PUT')) return writeReply();
    throw new Error('Unexpected request');
  });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(['systemStatus'], { capabilities: {} });
  client.setQueryData(['me'], owner);
  client.setQueryData(['myProjects', owner.id], [{ id: project, name: 'Current project' }, { id: other, name: 'Other' }]);
  const document = new EventTarget();
  const window = Object.assign(new EventTarget(), { document, HTMLIFrameElement: class {} });
  document.defaultView = window;
  const navigator = { clipboard: { writeText: async (value) => { clipboard.push(value); } } };
  for (const [key, value] of Object.entries({ window, navigator, IS_REACT_ACT_ENVIRONMENT: true })) {
    Object.defineProperty(globalThis, key, { configurable: true, value });
  }
  notifyManager.setScheduler(queueMicrotask);
  const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  const view = {}, Entry = inspectEntry(view);
  const control = (id, from = view.body) => find(from, (n) => n.props['data-testid'] === id);
  const row = (id) => find(view.body, (n) => n.props['data-recipient-id'] === id);
  const click = (button) => { assert.ok(button && !button.props.disabled); return act(async () => button.props.onClick()); };
  const open = (value) => act(async () => view.dialog.props.onOpenChange(value));
  const name = (value) => act(async () => find(view.body, (n) => n.props.name === 'name').props.onChange({ target: { value } }));
  const save = () => {
    assert.equal(control('managed-recipient-submit').props.disabled, false);
    return act(async () => view.body.props.onSubmit({ preventDefault() {} }));
  };
  const html = (element) => renderToStaticMarkup(wrap(client, element));
  const read = call('GET', endpoint);
  const key = (gid = project, id = owner.id) => ['managedRecipients', id, gid];
  const cached = () => JSON.stringify([client.getQueryCache().getAll().map((q) => [q.queryKey, q.state]),
    client.getMutationCache().getAll().map((m) => m.state), [...local], [...session]]);
  try {
    await act(async () => root.render(wrap(client, h(Entry))));
    assert.equal(view.entry, null);
    assert.deepEqual(proofs, [], 'ordinary mode makes no feature request');
    await act(async () => client.setQueryData(['systemStatus'], { capabilities: { managedRecipients: true } }));
    assert.deepEqual(proofs, [project]);
    assert.equal(view.entry, null, 'a project owner is not the authenticated system owner');
    remoteOwner = owner;
    await act(async () => client.invalidateQueries({ queryKey: ['managedRecipientOwner'] }));
    assert.ok(control('managed-recipients-open', view.dialog));
    assert.deepEqual(calls, []);
    await open(true);
    assert.deepEqual(calls, [read]);
    assert.ok(row(a) && row(b));
    assert.match(html(row(a)), /Matching names.*#7/s);
    assert.match(html(row(b)), /No access · no authorized channels/);
    assert.equal(control('managed-recipient-issue', row(b)).props.disabled, true);
    assert.doesNotMatch(cached(), /must-not-cache/);

    await click(control('managed-recipient-add'));
    await name('Not saved');
    await click(find(view.body, (n) => n.props.type === 'button' && n.props.children === 'Cancel'));
    assert.deepEqual(calls, [read]);
    await click(control('managed-recipient-add'));
    await name('  New recipient  ');
    snapshot = { ...snapshot, recipients: [...snapshot.recipients, { ...second, id: 'new-id', name: 'New recipient' }] };
    await save();
    assert.deepEqual(calls.slice(1), [call('POST', endpoint, { name: 'New recipient', channel_ids: [] }), read]);
    assert.ok(row('new-id'));

    await click(control('managed-recipient-edit', row(b)));
    await act(async () => find(view.picker, (n) => n.props['data-channel-id'] === 19).props.onCheckedChange(true));
    await act(async () => find(view.body, (n) => n.props.onCheckedChange && n.props.id?.endsWith('-enabled')).props.onCheckedChange(false));
    const changed = { ...second, channel_ids: [19], enabled: false, revision: '9' };
    snapshot = { ...snapshot, recipients: [first, changed] };
    await save();
    assert.deepEqual(calls.slice(-2), [call('PUT', `${endpoint}/${b}`, { channel_ids: [19], enabled: false, revision: '8' }), read]);
    assert.equal(control('managed-recipient-issue', row(a)).props.disabled, false);
    assert.equal(control('managed-recipient-issue', row(b)).props.disabled, true);

    await click(control('managed-recipient-edit', row(a)));
    await act(async () => find(view.picker, (n) => n.props['data-channel-id'] === 7).props.onCheckedChange(false));
    writeReply = () => Response.json({ error: 'private revision detail' }, { status: 409 });
    snapshot = { ...snapshot, recipients: [{ ...first, channel_ids: [19], revision: '2' }, changed] };
    await save();
    assert.deepEqual(calls.slice(-2), [call('PUT', `${endpoint}/${a}`, { channel_ids: [], enabled: true, revision: '1' }), read]);
    assert.match(html(view.panel), /target or its access changed/);
    assert.match(html(row(a)), /Matching names.*#19/s);
    assert.doesNotMatch(html(view.panel), /private revision detail/);

    await click(control('managed-recipient-issue', row(a)));
    await name('Additional key');
    writeReply = () => Response.json({ id: 12, name: 'Additional key', key: secret }, { status: 201 });
    snapshot = { ...snapshot, recipients: [{ ...snapshot.recipients[0], revision: '3', keys: [...first.keys, { id: 12, name: 'Additional key', status: 'enabled' }] }, changed] };
    await save();
    assert.deepEqual(calls.slice(-2), [call('POST', `${endpoint}/${a}/keys`, { name: 'Additional key' }), read]);
    assert.equal(control('managed-recipient-secret').props.children, secret);
    assert.match(html(view.body), new RegExp(a), 'a duplicate display name cannot obscure which recipient was issued this key');
    await click(find(view.body, (n) => n.props.onClick && Children.toArray(n.props.children).includes('Copy')));
    assert.deepEqual(clipboard, [secret]);
    assert.equal(client.getMutationCache().getAll().length, 0);
    assert.ok(!cached().includes(secret));
    await act(async () => projects.getState().setSelectedProjectId(other));
    assert.equal(view.dialog.props.open, false);
    assert.equal(view.body, null, 'project change discards the receipt');
    assert.equal(client.getQueryData(key(other)), undefined);
    await act(async () => projects.getState().setSelectedProjectId(project));
    await open(true);
    assert.match(html(row(a)), /Issued keys \(2\)/);
    assert.doesNotMatch(html(view.panel), /fixture-once-only-key/);

    // Closing before a successful response must not resurrect a secret, even if the same dialog has reopened.
    await click(control('managed-recipient-issue', row(a)));
    await name('Late');
    let release;
    writeReply = () => new Promise((resolve) => { release = resolve; });
    await save();
    assert.equal(typeof release, 'function');
    await open(false);
    await open(true);
    await act(async () => release(Response.json({ id: 13, name: 'Late', key: 'delayed-credential' }, { status: 201 })));
    assert.ok(row(a));
    assert.equal(control('managed-key-receipt'), undefined);
    assert.ok(!cached().includes('delayed-credential'));

    // Same tick as a project switch: invoke the previously rendered, valid submit handler before React commits.
    await click(control('managed-recipient-issue', row(a)));
    await name('Stale');
    const stale = view.body.props.onSubmit, beforeSwitch = calls.length;
    await act(async () => { projects.getState().setSelectedProjectId(other); stale({ preventDefault() {} }); });
    assert.equal(calls.length, beforeSwitch, 'not even a POST to the old project');
    snapshot = { recipients: [], channels: [] };
    await open(true);
    assert.deepEqual(calls.at(-1), call('GET', endpoint, null, other));
    assert.ok(!html(view.panel).includes('Existing'));
    assert.ok(client.getQueryData(key()).recipients.length > 0);
    assert.deepEqual(client.getQueryData(key(other)).recipients, []);

    // A write denial plus a failed readback must not leave writable old rows behind. Retry reads only.
    await click(control('managed-recipient-add'));
    await name('Denied');
    writeReply = () => Response.json({ error: 'private denial detail' }, { status: 403 });
    readStatus = 403;
    await save();
    assert.deepEqual(calls.slice(-2), [call('POST', endpoint, { name: 'Denied', channel_ids: [] }, other), call('GET', endpoint, null, other)]);
    assert.match(html(view.panel), /cannot read recipients/);
    assert.doesNotMatch(html(view.panel), /managed-recipient-add|private denial detail/);
    const writes = calls.filter(([method]) => method !== 'GET').length;
    readStatus = 200;
    await click(find(view.panel, (n) => n.props.onClick && n.props.children === 'Retry'));
    assert.equal(calls.filter(([method]) => method !== 'GET').length, writes);
    assert.ok(!cached().includes('private denial detail'));

    const anotherOwner = { ...owner, id: 'gid://axonhub/User/12' };
    remoteOwner = anotherOwner;
    client.setQueryData(['myProjects', anotherOwner.id], []);
    await act(async () => { auth.getState().auth.setUser(anotherOwner); client.setQueryData(['me'], anotherOwner); });
    assert.equal(view.dialog.props.open, false);
    assert.equal(client.getQueryData(key(other, anotherOwner.id)), undefined);
    await open(true);
    assert.ok(client.getQueryData(key(other, anotherOwner.id)));
    await act(async () => projects.getState().clearSelectedProjectId());
    assert.equal(view.entry, null);
  } finally {
    await act(async () => root.unmount());
    client.clear();
    notifyManager.setScheduler(defaultScheduler);
    for (const key of ['window', 'navigator', 'IS_REACT_ACT_ENVIRONMENT']) {
      if (globals[key]) Object.defineProperty(globalThis, key, globals[key]); else delete globalThis[key];
    }
  }
});
