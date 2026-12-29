import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { IsRestoringProvider, onlineManager, QueryClient, QueryClientProvider, QueryObserver, defaultScheduler, notifyManager } from '@tanstack/react-query';
import { createInstance } from 'i18next';
import { Children, act, createElement, isValidElement } from 'react';
import { createRoot } from 'react-dom/client';
import { renderToStaticMarkup } from 'react-dom/server';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

const base = '/admin/axo/exit-ports';
const healthBase = '/admin/axo/proxy-health';
const privateDetail = 'private-controller-diagnostic';
const owner = { id: 'test-user', isOwner: true, scopes: [], projects: [] };
const storedSession = Object.getOwnPropertyDescriptor(globalThis, 'sessionStorage');
let server, feature, settings, editor, presetData, proxyHealth, proxyDisplay, effectiveProxy, egressData, authStore, prepareChange, i18n;

before(async () => {
  // Zustand's SSR snapshot is the initial session, just as on first opening the authenticated app.
  const items = new Map([['axonhub_access_token', 'fixture-token'], ['axonhub_user_info', JSON.stringify(owner)]]);
  Object.defineProperty(globalThis, 'sessionStorage', { configurable: true, value: { getItem: (key) => items.get(key) ?? null } });
  server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  feature = await server.ssrLoadModule('/src/features/axo-egress/components/shared-exit-card.tsx');
  settings = await server.ssrLoadModule('/src/features/system/components/proxy-presets-settings.tsx');
  editor = await server.ssrLoadModule('/src/features/system/components/proxy-preset-edit-dialog.tsx');
  presetData = await server.ssrLoadModule('/src/features/system/data/system.ts');
  proxyHealth = await server.ssrLoadModule('/src/features/system/data/proxy-health.ts');
  proxyDisplay = await server.ssrLoadModule('/src/features/system/components/proxy-display-context.tsx');
  effectiveProxy = await server.ssrLoadModule('/src/features/system/components/effective-proxy.tsx');
  egressData = await server.ssrLoadModule('/src/features/axo-egress/data/egress.ts');
  ({ useAuthStore: authStore } = await server.ssrLoadModule('/src/stores/authStore.ts'));
  ({ preparePresetChange: prepareChange } = await server.ssrLoadModule('/src/features/system/data/proxy-preset-address.ts'));
  i18n = createInstance();
  const loadLocale = (lng) => Object.assign({}, ...['base', 'system', 'axoEgress'].map((file) =>
    JSON.parse(readFileSync(new URL(`../../../locales/${lng}/${file}.json`, import.meta.url), 'utf8'))));
  await i18n.init({
    lng: 'en',
    keySeparator: false,
    resources: { en: { translation: loadLocale('en') }, 'zh-CN': { translation: loadLocale('zh-CN') } },
  });
});
after(async () => {
  await server?.close();
  if (storedSession) Object.defineProperty(globalThis, 'sessionStorage', storedSession);
  else delete globalThis.sessionStorage;
});

const row = (port, overrides = {}) => ({ address: `127.0.0.1:${port}`, port, listener: 'listening', control: 'managed',
  channel_count: 7, enabled_channel_count: 4, account_count: 2, ...overrides });
const snapshot = (port, selected, choices) => ({ available: true, port, selected, choices, diagnostic: privateDetail });
const keyFor = ({ address, port }) => [...feature.activeExitPortQueries.queryKey, address, port];
const options = (html) => [...html.matchAll(/<option\b[^>]*\bvalue="([^"]+)"/g)].map((match) => match[1]);
function region(html, address) {
  const marker = `data-endpoint="${address}"`;
  const markerPos = html.indexOf(marker);
  assert.notEqual(markerPos, -1, `missing region ${address}`);
  const start = html.lastIndexOf('<tbody', markerPos);
  return html.slice(start, html.indexOf('</tbody>', start) + '</tbody>'.length);
}

function find(node, match) {
  if (!isValidElement(node)) return;
  if (match(node)) return node;
  for (const child of Children.toArray(node.props.children)) {
    const result = find(child, match);
    if (result) return result;
  }
}

const render = (client, component) => renderToStaticMarkup(createElement(QueryClientProvider, { client },
  createElement(IsRestoringProvider, { value: true }, createElement(I18nextProvider, { i18n }, createElement(component)))));

async function fixture(t, rows, reply, { presets = [], me = owner, health } = {}) {
  const client = new QueryClient();
  client.setQueryData(['me'], me);
  client.setQueryData(['proxyPresets', 'summaries', me.id], presets);
  const subscriptions = [];
  t.after(() => { subscriptions.forEach((unsubscribe) => unsubscribe()); client.clear(); });
  // SSR reads settled cache state without inventing an extra refetch on every assertion.
  const panel = () => render(client, settings.ProxyPresetsSettings);
  const details = (address) => render(client, () => {
    const inventory = feature.useExitPortInventory();
    const dialog = editor.ProxyPresetEditDialog({ initialAddress: address, inventory, onClose() {} });
    return find(dialog, (node) => node.type === feature.ExitPortDetails) ?? null;
  });
  const calls = [];
  const defaultHealthReply = () => [200, { interval_minutes: 0, running: false, rows: [] }];
  t.mock.method(globalThis, 'fetch', async (url, { method, body } = {}) => {
    const parsedBody = body ? JSON.parse(body) : null;
    calls.push([method, url, parsedBody]);
    let status, data, headers;
    if (url === base && method === 'GET') {
      [status, data, headers] = typeof rows === 'function' ? rows() : [200, { ports: rows }];
    } else if (url === healthBase && method === 'GET') {
      [status, data, headers] = typeof health === 'function' ? health() : health ? [200, health] : defaultHealthReply();
    } else {
      [status, data, headers] = reply(method, url, client, parsedBody);
    }
    return Response.json(data, { status, ...(headers ? { headers } : {}) });
  });
  const listKey = feature.activeExitPortQueries.queryKey;
  const healthKey = [...proxyHealth.proxyHealthQueryKey, me.id];
  const cached = (queryKey) => client.getQueryCache().find({ queryKey, exact: true });
  panel();
  if (cached(listKey)) await client.fetchQuery(cached(listKey).options);
  if (cached(healthKey)) await client.fetchQuery(cached(healthKey).options);
  panel(); // Viewing rows never mounts node controls.
  const hookFor = (port) => {
    let hook;
    function Probe() { hook = feature.useExitPortNode(port); return null; }
    render(client, Probe);
    return hook;
  };
  const healthHook = () => {
    let hook;
    function Probe() { hook = proxyHealth.useProxyHealth(); return null; }
    render(client, Probe);
    return hook;
  };
  // SSR has no subscriptions. Keep the actual queries active as they are on the selected tab.
  const mount = (key) => subscriptions.push(new QueryObserver(client, { ...cached(key).options, refetchOnMount: false }).subscribe(() => {}));
  return { panel, details, hookFor, healthHook, client, calls, mount, listKey, healthKey };
}

test('managed and scoped ports switch independently; a conflict rereads only the affected port without replay', async (t) => {
  const first = row(19081), second = row(18082, { control: 'scoped', account_count: 3 });
  const a = 'First A', b = 'First B', x = 'Second X', y = '节点 / Y', z = 'Second Z';
  const targets = ['alpha.example.net', 'beta.example.org'];
  const initial = snapshot(first.port, a, [a, b]), secondInitial = { ...snapshot(second.port, x, [x, y]), allowed_hosts: targets };
  const firstAfter = snapshot(first.port, b, [b, a]), secondAfter = { ...snapshot(second.port, y, [y, z]), allowed_hosts: targets };
  const replies = [[200, initial], [200, secondInitial], [200, secondAfter], [200, secondAfter], [200, firstAfter], [200, firstAfter],
    [409, { message: privateDetail }], [200, secondInitial], [200, secondInitial], [200, secondInitial]];
  const whenWriting = [];
  const view = await fixture(t, [first, second], (method, _url, client) => {
    if (method === 'POST') whenWriting.push([client.getQueryData(keyFor(first))?.selected, client.getQueryData(keyFor(second))?.selected]);
    return replies.shift();
  });
  const one = view.hookFor(first), two = view.hookFor(second);
  await one.query.refetch({ throwOnError: true });
  await two.query.refetch({ throwOnError: true });
  [view.listKey, keyFor(first), keyFor(second)].forEach(view.mount);
  const unrelated = ['axo', 'egress', 'state'];
  view.client.setQueryData(unrelated, {});

  function visible(selectedA, choicesA, selectedB, choicesB) {
    const html = view.details(first.address) + view.details(second.address);
    for (const [port, selected, choices] of [[first, selectedA, choicesA], [second, selectedB, choicesB]]) {
      const card = view.details(port.address);
      assert.equal(/<dt\b[^>]*>Current node<\/dt><dd\b[^>]*>([^<]*)<\/dd>/.exec(card)?.[1], selected);
      assert.deepEqual(options(card), choices);
      assert.ok(card.includes(` · ${port.address}</span>`), 'picker label identifies its port');
    }
    assert.doesNotMatch(view.details(first.address), /Limited destinations|alpha\.example|beta\.example|Shared exit/);
    const scoped = view.details(second.address);
    assert.match(scoped, /Listening · Limited destinations \(ordinary HTTPS\)/);
    assert.match(scoped, /This does not allow account-specific destinations/);
    for (const host of targets) assert.ok(scoped.includes(host));
    assert.match(scoped, /Account references: 3/);
    assert.ok(!html.includes(privateDetail));
  }
  visible(a, [a, b], x, [x, y]);
  const toY = { expected: x, node: y }, toB = { expected: a, node: b }, toZ = { expected: y, node: z };
  await two.apply.mutateAsync({ ...toY, allowedHosts: targets });
  visible(a, [a, b], y, [y, z]);
  await one.apply.mutateAsync(toB);
  visible(b, [b, a], y, [y, z]);
  await assert.rejects(two.apply.mutateAsync({ ...toZ, allowedHosts: targets }), (error) =>
    error.status === 409 && !`${error.message}${JSON.stringify(error)}`.includes(privateDetail));
  visible(b, [b, a], x, [x, y]);
  await assert.rejects(two.apply.mutateAsync({ expected: 'An old selection', node: y, allowedHosts: targets }), (error) => error.problem === 'conflict');
  await assert.rejects(two.apply.mutateAsync({ expected: x, node: z, allowedHosts: targets }), (error) => error.problem === 'missing');
  const p = `${base}/${first.port}`, q = `${base}/${second.port}`;
  assert.deepEqual(view.calls, [
    ['GET', base, null], ['GET', healthBase, null], ['GET', `${p}/node`, null], ['GET', `${q}/node`, null],
    ['POST', `${q}/select`, toY], ['GET', `${q}/node`, null], ['POST', `${p}/select`, toB], ['GET', `${p}/node`, null],
    ['POST', `${q}/select`, toZ], ['GET', `${q}/node`, null], ['GET', `${q}/node`, null],
    ['GET', `${q}/node`, null], // Stale drafts reread without sending a new POST.
  ]);
  assert.deepEqual(whenWriting, [[a, x], [a, y], [b, y]]); // Neither port was updated optimistically.
  assert.equal(view.client.getQueryState(unrelated).isInvalidated, false);
});

test('inventory shows listener and management independently; fixed, unmanaged and ambiguous endpoints have no node controls', async (t) => {
  const shared = row(7979);
  const blocked = [
    [row(18082, { listener: 'not_listening', control: 'account_fixed' }), 'Not listening', 'Account-fixed exit'],
    [row(7897, { listener: 'not_listening', control: 'unmanaged' }), 'Not listening', 'Managed externally'],
    [row(18083, { control: 'account_fixed' }), 'Listening', 'Account-fixed exit'],
    [row(19082, { control: 'unmanaged' }), 'Listening', 'Managed externally'],
    [row(18084, { listener: 'unknown', control: 'scoped' }), 'Listener status unknown', 'Limited destinations (ordinary HTTPS)'],
    [row(19080, { listener: 'not_listening' }), 'Not listening', 'Managed exit'],
    [row(19081), 'Listening', 'Managed exit'],
    [row(19081, { address: '[::1]:19081' }), 'Listening', 'Managed exit'],
  ];
  const inventory = [shared, ...blocked.map(([port]) => port)];
  let live = snapshot(7979, 'Shared A', ['Shared A', 'Shared B']);
  const view = await fixture(t, inventory, () => [200, live]);
  const hook = view.hookFor(shared);
  await hook.query.refetch({ throwOnError: true });
  assert.deepEqual(options(view.details(shared.address)), ['Shared A', 'Shared B']);
  for (const [port] of blocked) {
    assert.equal(view.details(port.address), '', 'fixed, unmanaged and ambiguous ports have only the name/address editor');
    assert.equal(view.client.getQueryState(keyFor(port)), undefined, 'read-only rows did not mount a node query');
  }
  view.mount(view.listKey);
  view.mount(keyFor(shared));
  inventory[0] = { ...shared, channel_count: 8 };
  live = snapshot(7979, 'New A', ['New A']);
  await view.client.refetchQueries(feature.activeExitPortQueries);
  const refreshed = view.details(shared.address);
  assert.match(refreshed, /Channel references: 8 \(4 enabled\)/);
  assert.match(refreshed, />Current node<\/dt><dd\b[^>]*>New A<\/dd>/);
  assert.match(refreshed, /No other node available/);
  assert.doesNotMatch(refreshed, /<select\b|<button\b|Shared [AB]/);
  assert.deepEqual(view.calls, [['GET', base, null], ['GET', healthBase, null], ['GET', `${base}/7979/node`, null], ['GET', base, null], ['GET', `${base}/7979/node`, null]]);
});

test('wrong-port replies and unreadable nodes never become current; the last confirmed value is historical, not a choice', async (t) => {
  const target = row(19081);
  const verified = snapshot(target.port, 'Verified A', ['Verified A', 'Candidate B']);
  const wrong = snapshot(7979, 'Foreign A', ['Foreign A', 'Foreign B']);
  const replies = [[200, verified], [200, wrong], [200, verified], [200, wrong], [503, { error: privateDetail }]];
  const view = await fixture(t, [target], () => replies.shift());
  const hook = view.hookFor(target);
  await hook.query.refetch({ throwOnError: true });
  view.mount(keyFor(target));
  await assert.rejects(hook.apply.mutateAsync({ expected: 'Verified A', node: 'Candidate B' }), (error) => error.problem === 'portMismatch');
  assert.deepEqual(view.client.getQueryData(keyFor(target)), { selected: 'Verified A', choices: ['Verified A', 'Candidate B'] });
  for (const reason of [/reply did not identify this port/i, /could not read this port/i]) {
    await hook.query.refetch();
    const card = view.details(target.address);
    assert.match(card, reason);
    assert.match(card, />Current node<\/dt><dd\b[^>]*>Unknown<\/dd>/);
    assert.match(card, />Last confirmed node<\/dt><dd\b[^>]*>Verified A<\/dd>/);
    assert.doesNotMatch(card, /<select\b|<button\b|Foreign [AB]|Candidate B|private-controller-diagnostic/);
  }
});

test('a scoped draft needs the current port’s proven host list; a refresh may change or revoke that grant', async (t) => {
  const scoped = row(18083, { control: 'scoped' });
  const inventory = [{ ...scoped, control: 'managed' }];
  const state = snapshot(scoped.port, 'Scoped A', ['Scoped A', 'Scoped B']);
  const previous = ['first.example.org'];
  let live = state;
  const view = await fixture(t, inventory, () => [200, live]);
  await view.hookFor(inventory[0]).query.refetch({ throwOnError: true });
  inventory[0] = scoped;
  view.mount(view.listKey);
  await view.client.refetchQueries({ queryKey: view.listKey, exact: true });
  // Same address and port, but an ordinary snapshot is not evidence for scoped controls.
  const unproven = view.details(scoped.address);
  assert.match(unproven, /Could not verify the approved destinations/);
  assert.doesNotMatch(unproven, /<select\b|<button\b|Scoped B/);
  live = { ...state, allowed_hosts: previous };
  const hook = view.hookFor(scoped);
  await hook.query.refetch({ throwOnError: true });
  const draft = { expected: 'Scoped A', node: 'Scoped B', allowedHosts: previous };
  assert.deepEqual(options(view.details(scoped.address)), ['Scoped A', 'Scoped B']);

  live = { ...state, allowed_hosts: ['changed.example.org'] };
  await hook.query.refetch({ throwOnError: true });
  await assert.rejects(hook.apply.mutateAsync(draft), (error) => error.problem === 'scopeChanged');
  for (const hosts of [undefined, [], ['https://private.example.org/secret']]) {
    live = { ...state, allowed_hosts: hosts };
    await hook.query.refetch();
    const card = view.details(scoped.address);
    assert.match(card, /Could not verify the approved destinations/);
    assert.match(card, />Current node<\/dt><dd\b[^>]*>Unknown<\/dd>/);
    assert.match(card, />Last confirmed node<\/dt><dd\b[^>]*>Scoped A<\/dd>/);
    assert.doesNotMatch(card, /<select\b|<button\b|Scoped B|example\.org|secret/);
    await assert.rejects(hook.apply.mutateAsync(draft));
  }

  live = { ...state, allowed_hosts: previous };
  await hook.query.refetch({ throwOnError: true });
  inventory[0] = { ...scoped, listener: 'not_listening', control: 'account_fixed' };
  await view.client.refetchQueries({ queryKey: view.listKey, exact: true });
  assert.equal(view.details(scoped.address), '', 'a revoked grant removes the dialog node section');
  // Even the old handler with the correct node and hosts cannot submit after revocation.
  await assert.rejects(hook.apply.mutateAsync(draft), (error) => error.problem === 'failed');
  assert.ok(view.calls.every(([method]) => method === 'GET'));
});

test('settings joins by literal host and effective port, never by number; presets and inventory-only ports both survive', async (t) => {
  const shared = row(7979), other = row(18085, { control: 'unmanaged' });
  const presets = [
    { name: 'Local HTTP', url: 'http://127.0.0.1:7979' },
    { name: 'Local SOCKS', url: 'socks5h://secret-user:secret-pass@127.0.0.1:07979/' },
    { name: 'Remote saved', url: 'http://127.0.0.1:secret-pass@remote.example:7979' },
    { name: 'IPv6 saved', url: 'http://[::1]:7979' },
    { name: 'Named loopback', url: 'http://localhost:7979' },
    { name: 'Legacy preset', url: 'https://remote.example/path-private?token=secret-token' },
    { name: 'https://secret-user:secret-pass@legacy.example', url: 'invalid secret-token' },
  ];
  const view = await fixture(t, [shared, other], () => [200, snapshot(shared.port, 'A', ['A', 'B'])], { presets });
  const html = view.panel();
  const localRows = [...html.matchAll(/<tbody\b[^>]*data-endpoint="127\.0\.0\.1:7979"[\s\S]*?<\/tbody>/g)].map(([card]) => card);
  assert.equal(localRows.length, 2);
  assert.match(localRows[0], /Local HTTP/);
  assert.doesNotMatch(localRows[0], /Local SOCKS/);
  assert.match(localRows[1], /Local SOCKS/);
  assert.doesNotMatch(localRows[1], /Local HTTP/);
  for (const name of ['Local HTTP', 'Local SOCKS']) {
    assert.ok(html.includes(`aria-label="Edit · ${name}"`));
    assert.ok(html.includes(`aria-label="Delete · ${name}"`));
  }
  for (const [addr, name] of [['remote.example:7979', 'Remote saved'], ['[::1]:7979', 'IPv6 saved'], ['localhost:7979', 'Named loopback']]) {
    const card = region(html, addr);
    assert.ok(card.includes(name));
    assert.doesNotMatch(card, /exit-port-details|<select\b/);
    assert.equal(view.details(addr), '', 'matching only the port number cannot grant node control');
    assert.ok(localRows.every((local) => !local.includes(name)));
  }
  assert.match(region(html, other.address), /Unsaved/);
  assert.match(region(html, other.address), /aria-label="Edit · 127\.0\.0\.1:18085"/);
  assert.match(html, /Legacy preset/);
  assert.doesNotMatch(html, /secret-(user|pass|token)|path-private|legacy\.example/);
  assert.deepEqual(view.calls, [['GET', base, null], ['GET', healthBase, null]]);
});

test('system read and write scopes govern presets; even a non-owner wildcard never mounts inventory or proxy health', async (t) => {
  const me = { ...owner, isOwner: false, scopes: ['read_settings'], projects: [{ projectID: 'p', isOwner: true, scopes: ['write_settings'] }] };
  const presets = [{ name: 'My preset', url: 'http://localhost:8088' }];
  const view = await fixture(t, [], () => assert.fail('unexpected request'), { me, presets });
  const readOnly = view.panel();
  assert.match(readOnly, /My preset/);
  assert.doesNotMatch(readOnly, /Add proxy preset|aria-label="(?:Edit|Delete) · My preset"|proxy-refresh|proxy-health-schedule|proxy-check-btn|proxy-health-status|exit-port-details/);
  view.client.setQueryData(['me'], { ...me, scopes: ['*'] });
  const writable = view.panel();
  assert.match(writable, /Add proxy preset/);
  assert.match(writable, /aria-label="Edit · My preset"/);
  assert.match(writable, /aria-label="Delete · My preset"/);
  assert.doesNotMatch(writable, /proxy-details-toggle|proxy-row-details|proxy-refresh|proxy-health-schedule|proxy-check-btn|proxy-health-status|exit-port-details/);
  view.client.setQueryData(['me'], { ...me, scopes: [], projects: [{ projectID: 'p', scopes: ['read_settings', 'write_settings'] }] });
  assert.doesNotMatch(view.panel(), /My preset|Add proxy preset|proxy-refresh|proxy-health-schedule/);
  assert.equal(view.client.getQueryState(view.listKey), undefined);
  assert.equal(view.client.getQueryState(view.healthKey), undefined);
  assert.deepEqual(view.calls, []);
});

test('unavailable or forbidden inventory never disables authorized preset CRUD or exposes old node controls', async (t) => {
  const local = row(7979);
  let inventory = [200, { ports: [local] }];
  const view = await fixture(t, () => inventory, () => [200, snapshot(7979, 'A', ['A', 'B'])],
    { presets: [{ name: 'Saved exit', url: 'http://127.0.0.1:7979' }] });
  await view.hookFor(local).query.refetch({ throwOnError: true });
  const list = view.client.getQueryCache().find({ queryKey: view.listKey, exact: true });
  for (const status of [503, 403, 401]) {
    inventory = [status, { error: privateDetail }];
    await assert.rejects(view.client.fetchQuery(list.options));
    const html = view.panel();
    assert.match(html, /role="alert"/);
    assert.match(html, /Add proxy preset/);
    assert.match(html, /aria-label="Edit · Saved exit"/);
    assert.match(html, /aria-label="Delete · Saved exit"/);
    assert.doesNotMatch(region(html, local.address), /<select\b/, 'a stale or denied port inventory cannot authorize node selection');
    assert.equal(view.details(local.address), '', 'the open editor also loses its stale inventory grant');
    assert.doesNotMatch(html, /private-controller-diagnostic/);
    if (status !== 503) assert.doesNotMatch(html, /exit-port-details|Last confirmed node|Channel references/);
  }
});

test('management reads only name/url and saves the dialog payload in one instance-scoped mutation without forwarding credentials', async (t) => {
  const client = new QueryClient();
  t.after(() => client.clear());
  client.setQueryData(['me'], owner);
  const previous = { name: 'Old name', url: 'socks5://secret-user:secret-pass@localhost:1080' };
  const requests = [];
  let collision = false;
  t.mock.method(globalThis, 'fetch', async (url, { body, headers }) => {
    assert.equal(url, '/admin/graphql');
    assert.equal(headers['X-Project-ID'], undefined);
    const payload = JSON.parse(body);
    requests.push(payload);
    if (payload.operationName === 'ProxyPresetSummaries') return Response.json({ data: { proxyPresets: [previous] } });
    if (collision) return Response.json({ errors: [{ message: previous.url, extensions: { code: 'ALREADY_EXISTS', value: previous.url } }] });
    return Response.json({ data: { saveProxyPreset: true, deleteProxyPreset: true } });
  });
  let summaries, save, deletion;
  function Probe() {
    summaries = presetData.useProxyPresetSummaries(); save = presetData.useManageProxyPreset(); deletion = presetData.useDeleteProxyPreset();
    return null;
  }
  render(client, Probe);
  await summaries.refetch({ throwOnError: true });
  assert.match(requests[0].query, /proxyPresets\s*\{\s*name\s+url\s*\}/);
  assert.doesNotMatch(requests[0].query, /username|password/);
  await save.mutateAsync(prepareChange(' New local ', '127.0.0.1:8888'));
  await save.mutateAsync(prepareChange('New name', '', previous)); // hidden original address unchanged
  const move = prepareChange('New server', 'https://proxy.example:8443', previous);
  await save.mutateAsync(move);
  await deletion.mutateAsync(previous.url);
  assert.deepEqual(requests.slice(1).map(({ operationName, variables }) => [operationName, variables]), [
    ['ManageProxyPreset', { input: { name: 'New local', url: 'http://127.0.0.1:8888' }, createOnly: true }],
    ['ManageProxyPreset', { input: { name: 'New name', url: previous.url }, originalURL: previous.url }],
    ['ManageProxyPreset', { input: { name: 'New server', url: 'https://proxy.example:8443' }, originalURL: previous.url }],
    ['DeleteProxyPreset', { url: previous.url }],
  ]);
  assert.equal(prepareChange('Invalid', 'http://u:p@127.0.0.1:8888'), null);
  assert.equal(prepareChange('Invalid', 'http://localhost:8080?token=private'), null);
  collision = true;
  await assert.rejects(save.mutateAsync(move), (err) => err.message === 'system.proxy.duplicate' && !JSON.stringify(err).includes('secret-'));
  assert.equal(requests.length, 6, 'a rejected edit never retries or falls back to delete+save');
});

test('compact rows offer direct editing, never equate listening with available, and derive region solely from health trace', async (t) => {
  const now = new Date().toISOString();
  const listeningUnchecked = row(7979, { listener: 'listening', control: 'managed', channel_count: 5, enabled_channel_count: 3, account_count: 2 });
  const availablePort = row(19081, { listener: 'listening', control: 'managed', channel_count: 4, enabled_channel_count: 2, account_count: 1 });
  const unavailablePort = row(19082, { listener: 'not_listening', control: 'unmanaged', channel_count: 1, enabled_channel_count: 0, account_count: 1 });
  const health = {
    interval_minutes: 0,
    running: false,
    rows: [
      { id: 'tok-7979', address: listeningUnchecked.address, status: 'unchecked' },
      { id: 'tok-19081', address: availablePort.address, status: 'available', ip: '198.51.100.7', region: 'JP', checked_at: now, latency_ms: 142 },
      { id: 'tok-19082', address: unavailablePort.address, status: 'unavailable', checked_at: now, latency_ms: 5000 },
    ],
  };
  const presets = [
    { name: 'Japan Node', url: `http://${listeningUnchecked.address}` },
    { name: 'US Named Proxy', url: `http://${availablePort.address}` },
  ];
  const view = await fixture(t, [listeningUnchecked, availablePort, unavailablePort], () => assert.fail('no implicit probes'), {
    presets,
    health,
  });
  // Reading the directory makes zero /node requests and zero POST/PUT probe requests.
  assert.deepEqual(view.calls, [['GET', base, null], ['GET', healthBase, null]]);

  const html = view.panel();
  assert.match(html, /aria-label="Edit · Japan Node"/);
  assert.match(html, /aria-label="Delete · Japan Node"/);
  assert.doesNotMatch(html, /data-testid="proxy-row-details"|data-testid="proxy-details-toggle"|data-testid="exit-port-details"/);
  assert.doesNotMatch(html, /These presets belong to|Switching a node affects/);

  // Listening + unchecked is NEVER green/available, NEVER failure, and NEVER borrows region from preset name "Japan Node".
  const r7979 = region(html, listeningUnchecked.address);
  assert.match(r7979, /data-status="unchecked"/);
  assert.doesNotMatch(r7979, /emerald|text-destructive|Japan \(JP\)/);
  assert.doesNotMatch(r7979, /tok-7979/);

  // Available shows IP, localized region from trace field (JP, NOT "US Named Proxy"), and sample time.
  const r19081 = region(html, availablePort.address);
  assert.match(r19081, /data-status="available"/);
  assert.match(r19081, /198\.51\.100\.7/);
  assert.match(r19081, /Japan \(JP\)/);
  assert.match(r19081, /<time\b/);

  // Unavailable shows red status, no IP/region.
  const r19082 = region(html, unavailablePort.address);
  assert.match(r19082, /data-status="unavailable"/);
  assert.match(r19082, /data-testid="proxy-health-ip"[^>]*>(?:<span[^>]*>)?—/);

  assert.doesNotMatch(html, /data-testid="proxy-check-btn"|data-testid="proxy-refs"/);

  // Verify clear Chinese aria-labels and localized Intl.DisplayNames region in zh-CN.
  await i18n.changeLanguage('zh-CN');
  t.after(() => i18n.changeLanguage('en'));
  const zhHtml = view.panel();
  assert.match(zhHtml, /aria-label="自动检测周期"/);
  assert.match(zhHtml, /aria-label="刷新端口与检测状态（仅读取，不触发检测）"/);
  const zhAvail = region(zhHtml, availablePort.address);
  assert.match(zhAvail, /日本 \(JP\)/);
  assert.match(zhAvail, /aria-label="127\.0\.0\.1:19081 状态：可用"/);
  assert.match(zhAvail, /aria-label="编辑 · US Named Proxy"/);
  assert.doesNotMatch(zhHtml, /详情/);
});

test('stale samples, 403, load failure and offline never show cached green available badges or leak upstream errors', async (t) => {
  const target = row(19081);
  const now = new Date().toISOString();
  let healthReply = [200, {
    interval_minutes: 15,
    running: false,
    rows: [{ id: 'tok-1', address: target.address, status: 'available', ip: '203.0.113.42', region: 'SG', checked_at: now, latency_ms: 88 }],
  }];
  const view = await fixture(t, [target], () => [500, { error: privateDetail }], { health: () => healthReply });
  const healthCache = view.client.getQueryCache().find({ queryKey: view.healthKey, exact: true });

  // Fresh verified sample is green.
  assert.match(region(view.panel(), target.address), /data-status="available"[^>]*emerald|emerald[^>]*data-status="available"|data-status="available"/);
  assert.match(region(view.panel(), target.address), /203\.0\.113\.42/);

  // 503 load failure: cached green disappears, downgraded to stale (never green), no live IP, no raw error leaked.
  healthReply = [503, { error: privateDetail }];
  await assert.rejects(view.client.fetchQuery(healthCache.options));
  const after503 = view.panel();
  assert.match(after503, /data-testid="proxy-health-alert"/);
  assert.doesNotMatch(after503, /private-controller-diagnostic/);
  const row503 = region(after503, target.address);
  assert.match(row503, /data-status="stale"/);
  assert.doesNotMatch(row503, /emerald|203\.0\.113\.42|Singapore/);

  // 403/401 denied: cached health rows completely cleared to unknown, never green, no IP/region/time.
  for (const status of [403, 401]) {
    healthReply = [status, { error: privateDetail }];
    await assert.rejects(view.client.fetchQuery(healthCache.options));
    const deniedHtml = view.panel();
    assert.match(deniedHtml, /data-testid="proxy-health-alert"/);
    assert.doesNotMatch(deniedHtml, /private-controller-diagnostic|203\.0\.113\.42|Singapore|emerald/);
    assert.match(region(deniedHtml, target.address), /data-status="unknown"/);
    assert.match(deniedHtml, /data-testid="proxy-health-schedule"[^>]*disabled/);
  }

  // Restore fresh sample, then go offline -> cached green downgraded to stale and actions disabled.
  healthReply = [200, {
    interval_minutes: 15,
    running: false,
    rows: [{ id: 'tok-1', address: target.address, status: 'available', ip: '203.0.113.42', region: 'SG', checked_at: now, latency_ms: 88 }],
  }];
  await view.client.fetchQuery(healthCache.options);
  try {
    onlineManager.setOnline(false);
    const offlineHtml = view.panel();
    const offlineRow = region(offlineHtml, target.address);
    assert.match(offlineRow, /data-status="stale"/);
    assert.doesNotMatch(offlineRow, /emerald|203\.0\.113\.42/);
    assert.match(offlineHtml, /data-testid="proxy-health-schedule"[^>]*disabled/);
  } finally {
    onlineManager.setOnline(true);
  }

  // Overdue sample (>2 intervals old on 15m schedule) -> downgraded to stale, never green.
  const oldTimestamp = new Date(Date.now() - 45 * 60_000).toISOString();
  healthReply = [200, {
    interval_minutes: 15,
    running: false,
    rows: [{ id: 'tok-1', address: target.address, status: 'available', ip: '203.0.113.42', region: 'SG', checked_at: oldTimestamp, latency_ms: 88 }],
  }];
  await view.client.fetchQuery(healthCache.options);
  const overdueRow = region(view.panel(), target.address);
  assert.match(overdueRow, /data-status="stale"/);
  assert.doesNotMatch(overdueRow, /emerald|203\.0\.113\.42/);

  // Missing checked_at on available -> never green (treated as unchecked).
  healthReply = [200, {
    interval_minutes: 0,
    running: false,
    rows: [{ id: 'tok-1', address: target.address, status: 'available', ip: '203.0.113.42', region: 'SG' }],
  }];
  await view.client.fetchQuery(healthCache.options);
  const unmeasuredRow = region(view.panel(), target.address);
  assert.match(unmeasuredRow, /data-status="unchecked"/);
  assert.doesNotMatch(unmeasuredRow, /emerald|203\.0\.113\.42/);
});

test('saved schedule displays background progress and node-switch invalidation discards the old measured exit', async (t) => {
  const target = row(19081);
  const now = new Date().toISOString();
  let currentHealth = {
    interval_minutes: 0,
    running: false,
    rows: [{ id: 'opaque-1', address: target.address, status: 'unchecked' }],
  };
  const view = await fixture(t, [target], (method, url, _client, body) => {
    if (url === `${healthBase}/schedule` && method === 'PUT') {
      currentHealth = { interval_minutes: body.interval_minutes, running: true, rows: [{ id: 'opaque-1', address: target.address, status: 'unchecked', checking: true }] };
      return [200, currentHealth];
    }
    if (url === `${base}/${target.port}/node` && method === 'GET') {
      return [200, snapshot(target.port, 'Node A', ['Node A', 'Node B'])];
    }
    if (url === `${base}/${target.port}/select` && method === 'POST') {
      currentHealth = { interval_minutes: 15, running: false, rows: [{ id: 'opaque-2', address: target.address, status: 'unchecked' }] };
      return [200, snapshot(target.port, 'Node B', ['Node A', 'Node B'])];
    }
    return [500, { error: privateDetail }];
  }, { health: () => [200, currentHealth] });

  view.mount(view.listKey);
  view.mount(view.healthKey);
  const hook = view.healthHook();

  // PUT /schedule -> 200 full snapshot updates schedule cleanly.
  await hook.scheduleMutation.mutateAsync({ userId: owner.id, intervalMinutes: 15 });
  assert.equal(view.client.getQueryData(view.healthKey).interval_minutes, 15);

  const pendingHtml = view.panel();
  assert.match(pendingHtml, /data-testid="proxy-health-running"/);
  assert.match(region(pendingHtml, target.address), /data-status="checking"/);

  currentHealth = {
    interval_minutes: 15,
    running: false,
    rows: [{ id: 'opaque-1', address: target.address, status: 'available', ip: '198.51.100.99', region: 'US', checked_at: now, latency_ms: 95 }],
  };
  await view.client.refetchQueries(proxyHealth.activeProxyHealthQueries);
  const settledRow = region(view.panel(), target.address);
  assert.match(settledRow, /data-status="available"/);
  assert.match(settledRow, /198\.51\.100\.99/);
  assert.match(settledRow, /United States|>US</);

  // Switching the port's node invalidates active proxy-health (GET-only) so old green IP/region resets to unchecked.
  const nodeHook = view.hookFor(target);
  await nodeHook.query.refetch({ throwOnError: true });
  view.mount(keyFor(target));
  await nodeHook.apply.mutateAsync({ expected: 'Node A', node: 'Node B' });
  await view.client.refetchQueries(proxyHealth.activeProxyHealthQueries);
  const afterSwitch = region(view.panel(), target.address);
  assert.match(afterSwitch, /data-status="unchecked"/);
  assert.doesNotMatch(afterSwitch, /198\.51\.100\.99|emerald/);
});

test('channel proxy summary preserves multiple credentials and unnamed routes without borrowing a preset by port', async (t) => {
  const presets = [
    { name: 'Exit 2', url: 'http://127.0.0.1:18082' },
    { name: 'Same socket SOCKS', url: 'socks5://127.0.0.1:18082' },
    { name: 'Other machine', url: 'http://remote.example:18083' },
    { name: '', url: 'http://127.0.0.1:18083' },
  ];
  const view = await fixture(t, [], () => assert.fail('no probe'), { presets });
  const credentials = [
    { id: 'a', label: 'Account A', effective_proxy: 'http://user:secret@127.0.0.1:18082', proxy_source: 'account' },
    { id: 'b', label: 'Account B', effective_proxy: 'http://127.0.0.1:18083', proxy_source: 'channel' },
    { id: 'c', label: 'Bypass', effective_proxy: 'direct', proxy_source: 'environment' },
    { id: 'd', label: 'Conflict', effective_proxy: 'http://127.0.0.1:18082', proxy_source: 'direct' },
  ];
  const html = render(view.client, () => createElement(proxyDisplay.ProxyDisplayProvider, null,
    createElement(effectiveProxy.CredentialProxySummary, { credentials })));
  assert.match(html, /Multiple credential exits/);
  assert.match(html, /Exit 2/);
  assert.match(html, /127\.0\.0\.1:18083/);
  assert.match(html, /Direct/);
  assert.match(html, /Conflicting exit source/);
  assert.match(html, /Unchecked/);
  assert.doesNotMatch(html, /secret|Same socket SOCKS|Other machine|iplocation\.net/);
});

test('channel location only exposes current measured metadata and never fetches owner health for scoped readers', async (t) => {
  let health = { interval_minutes: 30, running: false, rows: [{ id: 'a', address: '127.0.0.1:18082', status: 'available',
    ip: '2001:db8::1', region: 'JP', checked_at: new Date().toISOString(), latency_ms: 135 }] };
  let healthStatus = 200;
  const view = await fixture(t, [], () => assert.fail('unexpected request'), { health: () => [healthStatus, health], presets: [{ name: 'Exit 2', url: 'http://127.0.0.1:18082' }] });
  const summary = () => render(view.client, () => createElement(proxyDisplay.ProxyDisplayProvider, null,
    createElement(effectiveProxy.CredentialProxySummary, { credentials: [{ id: 'a', label: 'A', effective_proxy: 'http://127.0.0.1:18082', proxy_source: 'account' }] })));
  const html = summary();
  assert.match(html, /Japan \(JP\)/);
  assert.match(html, /fi-jp/);
  assert.match(html, /href="https:\/\/www\.iplocation\.net\/ip-lookup\?query=2001%3Adb8%3A%3A1"/);
  const cache = view.client.getQueryCache().find({ queryKey: view.healthKey, exact: true });
  for (const patch of [{ status: 'unavailable' }, { status: 'unchecked' }, { checked_at: new Date(Date.now() - 3_600_000 * 2).toISOString() }]) {
    health = { ...health, rows: [{ ...health.rows[0], status: 'available', checked_at: new Date().toISOString(), ...patch }] };
    await view.client.fetchQuery(cache.options);
    assert.doesNotMatch(summary(), /Tokyo|2001:db8|fi-jp|iplocation\.net/);
  }
  health = { ...health, rows: [{ ...health.rows[0], status: 'available', checked_at: new Date().toISOString(), region: undefined }] };
  await view.client.fetchQuery(cache.options);
  assert.match(summary(), /Location unknown/);
  assert.doesNotMatch(summary(), /Tokyo|fi-jp/);
  health = { ...health, rows: [{ ...health.rows[0], checking: true }] };
  await view.client.fetchQuery(cache.options);
  assert.match(summary(), /Checking/);
  healthStatus = 503;
  await assert.rejects(view.client.fetchQuery(cache.options));
  assert.match(summary(), /Stale/);
  assert.doesNotMatch(summary(), /Checking/);
  healthStatus = 200;
  await view.client.fetchQuery(cache.options);
  onlineManager.setOnline(false);
  try {
    assert.match(summary(), /Stale/);
    assert.doesNotMatch(summary(), /Checking/);
  } finally {
    onlineManager.setOnline(true);
  }
  view.client.removeQueries({ queryKey: view.healthKey });
  view.client.setQueryData(['me'], { ...owner, isOwner: false, scopes: ['read_settings'] });
  const calls = view.calls.length;
  const scoped = summary();
  assert.match(scoped, /Exit 2/);
  assert.match(scoped, /Measured information unavailable/);
  assert.doesNotMatch(scoped, /2001:db8|iplocation\.net/);
  assert.equal(view.client.getQueryState(view.healthKey), undefined);
  assert.equal(view.calls.length, calls);
});


test('non-owner channel readers cannot fetch or display the owner-only egress snapshot', (t) => {
  const client = new QueryClient();
  t.after(() => client.clear());
  const member = { ...owner, isOwner: false, scopes: ['read_channels'] };
  client.setQueryData(['me'], member);
  client.setQueryData(['axo', 'egress', 'state', member.id], { channels: [{ name: 'Private cached channel' }] });
  let state;
  render(client, () => { state = egressData.useEgressState(); return null; });
  assert.equal(state.data, undefined);
  const query = client.getQueryCache().find({ queryKey: ['axo', 'egress', 'state', member.id], exact: true });
  assert.equal(query.options.enabled, false);
});

test('a client profile save wins over an earlier refresh and updates only the submitting owner', async (t) => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const auth = authStore.getState().auth;
  t.after(() => { authStore.setState({ auth }); client.clear(); });
  const original = { id: 7, name: 'Local key', client_profile: 'default' };
  const updated = { ...original, client_profile: 'omp' };
  const otherKey = { ...original, id: 8 };
  const otherOwner = { ...owner, id: 'other-owner' };
  const key = (id) => ['axo', 'egress', 'api-key-profiles', id];
  client.setQueryData(['me'], owner);
  client.setQueryData(key(owner.id), [original, otherKey]);
  client.setQueryData(key(otherOwner.id), [original]);
  let save, read, finish;
  render(client, () => {
    read = egressData.useClientProfiles(true);
    save = egressData.useSaveClientProfile();
    return null;
  });
  assert.deepEqual(read.data, [original, otherKey]);
  const started = new Promise((resolve) => {
    t.mock.method(globalThis, 'fetch', (url, init) => {
      if (init.method === 'GET') return new Promise((_, reject) => {
        init.signal.addEventListener('abort', () => reject(new DOMException('stale', 'AbortError')), { once: true });
      });
      assert.equal(url, '/admin/axo/api-key-profiles/7');
      return new Promise((done) => { finish = () => done(Response.json(updated)); resolve(); });
    });
  });
  const refresh = read.refetch();
  const pending = save.mutateAsync({ id: original.id, client_profile: 'omp' });
  await started;
  authStore.setState({ auth: { ...auth, user: otherOwner } });
  finish();
  await Promise.all([refresh, pending]);
  assert.deepEqual(client.getQueryData(key(owner.id)), [updated, otherKey]);
  assert.deepEqual(client.getQueryData(key(otherOwner.id)), [original]);
});

test('switching owners hides previous proxy health and a late schedule response stays with its requesting owner', async (t) => {
  const client = new QueryClient();
  const originalAuth = authStore.getState().auth;
  // Server rendering reads Zustand's initial snapshot, so move that fixture alongside the live session.
  const initialState = authStore.getInitialState();
  const originalInitialAuth = initialState.auth;
  t.after(() => { initialState.auth = originalInitialAuth; authStore.setState({ auth: originalAuth }); client.clear(); });
  const otherOwner = { ...owner, id: 'second-owner' };
  const sample = (ip, interval_minutes) => ({ interval_minutes, running: false, rows: [{ id: ip, address: '127.0.0.1:18082',
    status: 'available', ip, region: 'JP', checked_at: new Date().toISOString() }] });
  const first = sample('198.51.100.1', 15);
  const second = sample('203.0.113.2', 60);
  const firstKey = [...proxyHealth.proxyHealthQueryKey, owner.id];
  const secondKey = [...proxyHealth.proxyHealthQueryKey, otherOwner.id];
  client.setQueryData(['me'], owner);
  client.setQueryData(firstKey, first);
  let hook;
  const panel = () => render(client, () => {
    hook = proxyHealth.useProxyHealth();
    return createElement('span', null, hook.rows?.[0]?.ip ?? 'No current sample');
  });
  assert.match(panel(), /198\.51\.100\.1/);
  let completeSchedule, started;
  const scheduleStarted = new Promise((resolve) => { started = resolve; });
  t.mock.method(globalThis, 'fetch', async (url, { method } = {}) => {
    if (url === `${healthBase}/schedule` && method === 'PUT') {
      started();
      return new Promise((resolve) => { completeSchedule = () => resolve(Response.json({ ...first, interval_minutes: 30 })); });
    }
    assert.equal(url, healthBase);
    assert.equal(method, 'GET');
    return Response.json(second);
  });
  const pending = hook.scheduleMutation.mutateAsync({ userId: owner.id, intervalMinutes: 30 });
  await scheduleStarted;
  const nextAuth = { ...originalAuth, user: otherOwner };
  initialState.auth = nextAuth;
  authStore.setState({ auth: nextAuth });
  client.setQueryData(['me'], otherOwner);
  assert.match(panel(), /No current sample/);
  assert.equal(hook.verified, false);
  assert.equal(hook.schedulePending, false);
  const query = client.getQueryCache().find({ queryKey: secondKey, exact: true });
  await client.fetchQuery(query.options);
  assert.match(panel(), /203\.0\.113\.2/);
  completeSchedule();
  await pending;
  assert.match(panel(), /203\.0\.113\.2/);
  assert.equal(hook.intervalMinutes, 60);
  assert.equal(client.getQueryData(firstKey).interval_minutes, 30);
  assert.equal(client.getQueryData(proxyHealth.proxyHealthQueryKey), undefined);
});

// Exercise the real component callbacks and hooks without mounting portals or requiring a browser.
// Leaf UI controls are inspected, not replaced; state and mutations belong to the actual components.
function inspectSettings(parts) {
  const components = new Set(['PresetManager', 'OwnerEndpoints', 'EndpointTable', 'ProxyPresetEditDialog', 'ExitPortDetails', 'ManagedNode']);
  function Component({ element }) {
    const tree = element.type(element.props);
    parts.set(element.type.name, tree);
    return createElement(Walk, { node: tree });
  }
  function Walk({ node }) {
    if (!isValidElement(node)) return null;
    if (components.has(node.type.name)) return createElement(Component, { key: node.type.name, element: node });
    return Children.map(node.props.children, (child) => createElement(Walk, { node: child }));
  }
  return function Entry() {
    return createElement(Walk, { node: settings.ProxyPresetsSettings() });
  };
}

test('row Edit enters the exact preset directly; cancel, independent same-port saves/deletes and live node grants stay safe', async (t) => {
  const http = { name: 'HTTP exit', url: 'http://127.0.0.1:38081' };
  const socks = { name: 'SOCKS exit', url: 'SOCKS5h://127.0.0.1:038081/' };
  const remote = { name: 'Remote exit', url: 'http://remote.example:19081' };
  let presets = [http, socks, remote];
  const fixed = row(38081, { control: 'account_fixed' });
  const unsaved = row(38082, { control: 'unmanaged' });
  const managed = row(19081);
  let inventory = [fixed, unsaved, managed];
  const writes = [];
  const view = await fixture(t, () => [200, { ports: inventory }], (method, url, _client, payload) => {
    if (method === 'GET' && url === `${base}/${managed.port}/node`) return [200, snapshot(managed.port, 'Node A', ['Node A', 'Node B'])];
    assert.equal(url, '/admin/graphql', 'editing must not probe or write a controller');
    const { operationName, variables } = payload;
    if (operationName === 'Me') return [200, { data: { me: _client.getQueryData(['me']) } }];
    if (operationName === 'ProxyPresetSummaries') return [200, { data: { proxyPresets: presets } }];
    writes.push([operationName, variables]);
    if (operationName === 'ManageProxyPreset') {
      if (variables.createOnly) presets = [...presets, variables.input];
      else presets = presets.map((preset) => preset.url === variables.originalURL ? variables.input : preset);
      return [200, { data: { saveProxyPreset: true } }];
    }
    assert.equal(operationName, 'DeleteProxyPreset');
    presets = presets.filter((preset) => preset.url !== variables.url);
    return [200, { data: { deleteProxyPreset: true } }];
  }, { presets });
  const globals = Object.getOwnPropertyDescriptors(globalThis);
  const document = new EventTarget();
  const window = Object.assign(new EventTarget(), { document, HTMLIFrameElement: class {} });
  document.defaultView = window;
  for (const [key, value] of Object.entries({ window, IS_REACT_ACT_ENVIRONMENT: true })) {
    Object.defineProperty(globalThis, key, { configurable: true, value });
  }
  notifyManager.setScheduler(queueMicrotask);
  const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  const parts = new Map(), Entry = inspectSettings(parts);
  const table = () => parts.get('EndpointTable');
  const dialog = () => parts.get('ProxyPresetEditDialog');
  const input = (name) => find(dialog(), (node) => node.props.name === name);
  const button = (label) => find(table(), (node) => node.props['aria-label'] === label);
  const click = (control) => { assert.ok(control && !control.props.disabled); return act(async () => control.props.onClick()); };
  const change = (name, value) => act(async () => input(name).props.onChange({ target: { value } }));
  const cancel = () => click(find(dialog(), (node) => node.props.children === 'Cancel'));
  const save = () => act(async () => find(dialog(), (node) => node.type === 'form').props.onSubmit({ preventDefault() {} }));
  const confirmation = () => find(parts.get('PresetManager'), (node) => typeof node.props.handleConfirm === 'function');
  const nodeSection = () => find(dialog(), (node) => node.type === feature.ExitPortDetails);
  const hasDialog = () => ['PresetManager', 'OwnerEndpoints'].some((name) => find(parts.get(name), (node) => node.type === editor.ProxyPresetEditDialog));
  try {
    await act(async () => root.render(createElement(QueryClientProvider, { client: view.client },
      createElement(I18nextProvider, { i18n }, createElement(Entry)))));
    assert.equal(find(table(), (node) => 'aria-expanded' in node.props), undefined);
    assert.equal(view.calls.some(([, url]) => url.endsWith('/node')), false, 'viewing does not read node controllers');
    for (const preset of [http, socks, remote]) {
      await click(button(`Edit · ${preset.name}`));
      assert.equal(input('name').props.value, preset.name);
      assert.equal(input('url').props.value, preset.url, 'the exact saved URL, not the first same-port preset, enters the form');
      assert.equal(nodeSection(), undefined, 'fixed/unmanaged or a remote same-number endpoint gets a simple editor');
      await change('name', 'Cancelled draft');
      await cancel();
      assert.equal(hasDialog(), false);
    }
    assert.deepEqual(writes, []);
    await click(button('Edit · SOCKS exit'));
    await change('name', 'Renamed SOCKS');
    await change('url', 'socks5://127.0.0.1:38081');
    await save();
    assert.deepEqual(writes, [['ManageProxyPreset', { input: { name: 'Renamed SOCKS', url: 'socks5://127.0.0.1:38081' }, originalURL: socks.url }]]);
    assert.deepEqual(presets[0], http);
    assert.equal(hasDialog(), false);
    await click(button('Edit · HTTP exit'));
    assert.equal(input('url').props.value, http.url);
    await cancel();
    await click(button('Delete · HTTP exit'));
    assert.ok(confirmation());
    assert.equal(writes.length, 1, 'delete still requires confirmation');
    await act(async () => confirmation().props.onOpenChange(false));
    assert.equal(confirmation(), undefined);
    await click(button('Delete · HTTP exit'));
    await act(async () => confirmation().props.handleConfirm());
    assert.deepEqual(writes[1], ['DeleteProxyPreset', { url: http.url }]);
    assert.ok(button('Edit · Renamed SOCKS'), 'deleting HTTP retains the independently saved SOCKS preset');
    assert.equal(button('Edit · HTTP exit'), undefined);

    await click(button(`Edit · ${unsaved.address}`));
    assert.equal(input('name').props.value, '');
    assert.equal(input('url').props.value, unsaved.address);
    assert.equal(nodeSection(), undefined);
    await change('name', 'Registered exit');
    await save();
    assert.deepEqual(writes[2], ['ManageProxyPreset', { input: { name: 'Registered exit', url: `http://${unsaved.address}` }, createOnly: true }]);

    await click(button(`Edit · ${managed.address}`));
    assert.ok(nodeSection(), 'a verified controllable local endpoint retains node switching in its editor');
    assert.ok(view.calls.some(([method, url]) => method === 'GET' && url === `${base}/${managed.port}/node`));
    await change('url', 'remote.example:19081');
    assert.equal(nodeSection(), undefined, 'an unsaved URL cannot borrow the previous node grant');
    await change('url', managed.address);
    assert.ok(nodeSection());
    inventory = [fixed, unsaved, { ...managed, control: 'account_fixed' }];
    await act(async () => view.client.refetchQueries({ queryKey: view.listKey, exact: true }));
    assert.equal(nodeSection(), undefined, 'inventory revocation reaches an already open dialog');
    await cancel();
    assert.equal(writes.length, 3);
    assert.ok(view.calls.every(([method, url]) => method === 'GET' || url === '/admin/graphql'), 'no automatic upstream probes or node writes');

    await act(async () => view.client.setQueryData(['me'], { ...owner, isOwner: false, scopes: ['read_settings'] }));
    assert.equal(find(table(), (node) => /^(Edit|Delete) · /.test(node.props['aria-label'] ?? '')), undefined);
    assert.equal(find(parts.get('PresetManager'), (node) => node.props['data-testid'] === 'proxy-create'), undefined);
  } finally {
    await act(async () => root.unmount());
    notifyManager.setScheduler(defaultScheduler);
    for (const key of ['window', 'IS_REACT_ACT_ENVIRONMENT']) {
      if (globals[key]) Object.defineProperty(globalThis, key, globals[key]); else delete globalThis[key];
    }
  }
});
