// Offline actual-component regression: node --test src/features/channels/components/channel-status-switch.test.mjs
import assert from 'node:assert/strict';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { Children, Fragment, act, createElement as h, isValidElement } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider, defaultScheduler, notifyManager } from '@tanstack/react-query';
import { I18nextProvider } from 'react-i18next';
import { toast } from 'sonner';
import { createServer } from 'vite';

let vite, createColumns, ChannelsProvider, useChannels, useQueryChannels, ChannelsArchiveDialog, ChannelsBulkEnableDialog, ChannelsBulkDisableDialog, ConfirmDialog, auth, i18n;
const originals = Object.getOwnPropertyDescriptors(globalThis);
const channelID = 'gid://axonhub/Channel/901';
const owner = { id: 'fixture-owner', isOwner: true, scopes: ['*'], projects: [], preferLanguage: 'en' };
const row = (status = 'disabled', id = channelID) => ({ id, name: `Offline channel ${id.split('/').at(-1)}`, status,
  type: 'openai', createdAt: '', updatedAt: '', baseURL: 'https://fixture.invalid', defaultTestModel: 'offline-model', supportedModels: ['offline-model'] });
const connection = (rows) => ({ edges: rows.map((node) => ({ node, cursor: node.id })), totalCount: rows.length,
  pageInfo: { hasNextPage: false, hasPreviousPage: false } });

before(async () => {
  globalThis.fetch = () => { throw new Error('No network outside the offline fixture'); };
  vite = await createServer({
    configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } }, esbuild: { jsx: 'automatic' },
    ssr: { noExternal: ['@lobehub/icons'] },
    plugins: [{ name: 'channel-test-provider-icon-leaves', transform(code) {
      if (!code.includes('@lobehub/icons')) return;
      const icons = this.parse(code).body.find((n) => n.type === 'ImportDeclaration' && n.source.value === '@lobehub/icons');
      if (!icons) return;
      const leaves = icons.specifiers.map(({ imported, local }) => `import ${local.name} from '@lobehub/icons/es/${imported.name}/components/Mono.js';`);
      return { code: code.slice(0, icons.start) + leaves.join('\n') + code.slice(icons.end), map: null };
    } }],
    optimizeDeps: { noDiscovery: true, include: [] }, server: { middlewareMode: true, hmr: false, ws: false, watch: null }, appType: 'custom',
  });
  const load = (path) => vite.ssrLoadModule('/src/' + path);
  ({ createColumns } = await load('features/channels/components/channels-columns.tsx'));
  ({ default: ChannelsProvider, useChannels } = await load('features/channels/context/channels-context.tsx'));
  ({ useQueryChannels } = await load('features/channels/data/channels.ts'));
  ({ ChannelsArchiveDialog } = await load('features/channels/components/channels-archive-dialog.tsx'));
  ({ ChannelsBulkEnableDialog } = await load('features/channels/components/channels-bulk-enable-dialog.tsx'));
  ({ ChannelsBulkDisableDialog } = await load('features/channels/components/channels-bulk-disable-dialog.tsx'));
  ({ ConfirmDialog } = await load('components/confirm-dialog.tsx'));
  ({ useAuthStore: auth } = await load('stores/authStore.ts'));
  ({ default: i18n } = await load('lib/i18n.ts'));
  await i18n.changeLanguage('en');
  notifyManager.setScheduler(queueMicrotask);
});
after(async () => {
  notifyManager.setScheduler(defaultScheduler);
  Object.defineProperty(globalThis, 'fetch', originals.fetch);
  await vite?.close();
});

function* elements(node) {
  if (!isValidElement(node)) return;
  yield node;
  for (const child of Children.toArray(node.props.children)) yield* elements(child);
}
const find = (tree, predicate) => [...elements(tree)].find(predicate);
const text = (node) => isValidElement(node) ? Children.toArray(node.props.children).map(text).join('') : String(node ?? '');
function storage() {
  const values = new Map();
  return { getItem: (k) => values.get(k) ?? null, setItem: (k, v) => values.set(k, String(v)), removeItem: (k) => values.delete(k) };
}

// As in channel-fixed-exit.test: React owns hooks/effects and the real QueryClient/transport.
// Inspect leaf controls rather than replacing a production hook or mounting Radix portals.
async function fixture(t, { rows = [row()], user = owner, copies = 1 } = {}) {
  const document = new EventTarget();
  const window = Object.assign(new EventTarget(), { document, location: { href: '/channels' }, HTMLIFrameElement: class {} });
  document.defaultView = window;
  const globals = { window, localStorage: storage(), sessionStorage: storage(), IS_REACT_ACT_ENVIRONMENT: true };
  for (const [key, value] of Object.entries(globals)) Object.defineProperty(globalThis, key, { configurable: true, value });
  const previousAuth = auth.getState();
  auth.getState().auth.setAccessToken('synthetic-channel-session', false);
  auth.getState().auth.setUser(user);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity, gcTime: Infinity },
    mutations: { retry: 2, onError: () => assert.fail('the status hook must report its specific error, not the generic fallback') } } });
  client.setQueryData(['me'], user);
  client.setQueryData(['provider-quotas'], { fixture: true });
  client.setQueryData(['axo', 'egress', 'state', user.id], { channels: [{ id: 901, enabled: false }] });
  client.setQueryData(['channel', channelID], rows[0]);
  const requests = [], writes = [], reads = [], notices = [], unexpected = [];
  t.mock.method(toast, 'success', (message) => notices.push({ type: 'success', message }));
  t.mock.method(toast, 'error', (message) => notices.push({ type: 'error', message }));
  let firstList = true;
  t.mock.method(globalThis, 'fetch', (url, init) => {
    const body = init?.body && JSON.parse(init.body);
    if (url !== '/admin/graphql' || init.method !== 'POST' || !['QueryChannels', 'UpdateChannelStatus', 'BulkEnableChannels', 'TestChannel'].includes(body?.operationName)) {
      unexpected.push(`${init?.method} ${url} ${body?.operationName}`);
      return Promise.reject(new Error(`Unexpected request ${unexpected.at(-1)}`));
    }
    assert.equal(new Headers(init.headers).get('Authorization'), 'Bearer synthetic-channel-session');
    requests.push(body);
    if (body.operationName === 'QueryChannels' && firstList) {
      firstList = false;
      return Promise.resolve(Response.json({ data: { queryChannels: connection(rows) } }));
    }
    return new Promise((resolve, reject) => {
      const request = { ...body, signal: init.signal, reply: (body, status = 200) => resolve(Response.json(body, { status })), reject };
      (body.operationName === 'QueryChannels' ? reads : writes).push(request);
    });
  });
  const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  const columns = createColumns((key, options) => i18n.t(key, options));
  const Status = columns.find((column) => column.accessorKey === 'status').cell;
  const Action = columns.find((column) => column.id === 'action').cell;
  const view = { cells: new Map(), menus: new Map(), epoch: 0 };
  function StatusProbe({ row, copy }) { view.cells.set(`${row.original.id}:${copy}`, Status.type({ row })); return null; }
  function ActionProbe({ row }) { view.menus.set(row.original.id, Action.type({ row })); return null; }
  function ArchiveProbe() {
    view.archive = ChannelsArchiveDialog({ open: view.context.open === 'archive', currentRow: view.context.currentRow,
      onOpenChange: (open) => { if (!open) view.context.setOpen(null); } });
    return null;
  }
  function BulkProbe() {
    view.bulk = ChannelsBulkEnableDialog();
    view.bulkDisable = ChannelsBulkDisableDialog();
    return null;
  }
  function Entry() {
    view.context = useChannels();
    const { data } = useQueryChannels({ first: 20 });
    view.rows = data?.edges.map(({ node }) => node) ?? [];
    return h(Fragment, null,
      ...view.rows.flatMap((node) => [
        ...Array.from({ length: copies }, (_, copy) => h(StatusProbe, { key: `${view.epoch}:${node.id}:${copy}`, row: { original: node }, copy })),
        h(ActionProbe, { key: `menu:${node.id}`, row: { original: node } }),
      ]),
      view.context.open === 'archive' && view.context.currentRow && h(ArchiveProbe),
      h(BulkProbe));
  }
  const render = () => act(async () => root.render(h(QueryClientProvider, { client }, h(I18nextProvider, { i18n }, h(ChannelsProvider, null, h(Entry))))));
  t.after(async () => {
    try { await act(async () => root.unmount()); } finally {
      client.clear(); auth.setState(previousAuth);
      for (const key of Object.keys(globals)) {
        if (originals[key]) Object.defineProperty(globalThis, key, originals[key]); else delete globalThis[key];
      }
    }
    assert.deepEqual(unexpected, []);
  });
  await render();
  const cell = (id = channelID, copy = 0) => view.cells.get(`${id}:${copy}`);
  const control = (id = channelID, copy = 0) => find(cell(id, copy), (n) => n.props['data-testid'] === 'channel-status-switch');
  return { client, view, cell, control, requests, writes, reads, notices, window,
    confirm: (id = channelID) => find(cell(id), (n) => n.type === ConfirmDialog),
    click: (id = channelID) => act(async () => { const sw = control(id); assert.ok(sw && !sw.props.disabled); sw.props.onCheckedChange(!sw.props.checked); }),
    remount: () => { view.epoch++; return render(); },
    replyWrite: (body, status) => act(async () => writes.at(-1).reply(body, status)),
    replyList: (next) => act(async () => reads.at(-1).reply({ data: { queryChannels: connection(next) } })),
    menu: (label, id = channelID) => find(view.menus.get(id), (n) => n.props.onClick && text(n) === label),
    setUser: (next) => act(async () => client.setQueryData(['me'], next)),
  };
}

test('one click sends only UpdateChannelStatus, waits for acknowledgement, refreshes caches and never opens or tests', async (t) => {
  const f = await fixture(t);
  assert.equal(f.control().props.checked, false);
  assert.equal(f.view.context.open, null);
  await f.click();
  assert.deepEqual(f.writes.map(({ operationName, variables }) => ({ operationName, variables })),
    [{ operationName: 'UpdateChannelStatus', variables: { id: channelID, status: 'enabled' } }]);
  assert.equal(f.control().props.disabled, true);
  assert.equal(f.control().props.checked, false);
  assert.equal(f.confirm(), undefined);
  assert.equal(f.view.context.open, null, 'enable does not open the deferred ChannelsDialogs bundle');
  assert.deepEqual(f.notices, []);
  await f.replyWrite({ data: { updateChannelStatus: { id: channelID, status: 'enabled' } } });
  assert.equal(f.reads.length, 1, 'the actual list query refetches after success');
  assert.equal(f.control().props.disabled, false, 'an acknowledged write does not wait for background reads');
  assert.equal(f.control().props.checked, true);
  assert.deepEqual(f.notices, [{ type: 'success', message: 'Channel status updated to Enabled' }]);
  assert.equal(f.client.getQueryState(['channel', channelID]).isInvalidated, true);
  assert.equal(f.client.getQueryState(['provider-quotas']).isInvalidated, true);
  assert.equal(f.client.getQueryState(['axo', 'egress', 'state', owner.id]).isInvalidated, true);
  await f.replyList([row('enabled')]);
  assert.equal(f.control().props.checked, true);
  assert.equal(f.control().props.disabled, false);
  assert.equal(f.confirm(), undefined);
  assert.equal(f.view.context.open, null);
  assert.equal(f.writes.length, 1);
});

test('an old poll and a failed refresh cannot undo the acknowledged status or strand the switch', async (t) => {
  const f = await fixture(t);
  await act(async () => { void f.client.refetchQueries({ queryKey: ['channels', 'list'] }); });
  const oldPoll = f.reads[0];
  await f.click();
  await f.replyWrite({ data: { updateChannelStatus: { id: channelID, status: 'enabled' } } });
  assert.equal(oldPoll.signal.aborted, true);
  assert.equal(f.control().props.checked, true);
  assert.equal(f.control().props.disabled, false);
  await act(async () => oldPoll.reply({ data: { queryChannels: connection([row()]) } }));
  assert.equal(f.control().props.checked, true, 'a response from before acknowledgement is retired');
  await act(async () => f.reads.at(-1).reply({ errors: [{ message: 'synthetic list temporarily unavailable' }] }, 503));
  assert.equal(f.control().props.checked, true);
  assert.equal(f.control().props.disabled, false);
  assert.equal(f.writes.length, 1);
  assert.equal(f.notices.filter(({ type }) => type === 'success').length, 1);
  await f.click();
  assert.equal(f.confirm(), undefined);
  assert.deepEqual(f.writes.map(({ variables }) => variables.status), ['enabled', 'disabled']);
  await f.replyWrite({ data: { updateChannelStatus: { id: channelID, status: 'disabled' } } });
  assert.equal(f.control().props.checked, false);
});

test('rapid clicks, duplicate cells and remounts share one channel flight; another channel remains usable', async (t) => {
  const other = 'gid://axonhub/Channel/902';
  const f = await fixture(t, { rows: [row(), row('disabled', other)], copies: 2 });
  const click = f.control().props.onCheckedChange;
  const duplicateClick = f.control(channelID, 1).props.onCheckedChange;
  await act(async () => { click(true); duplicateClick(true); click(true); });
  assert.equal(f.writes.length, 1, 'dedupe happens before React has rendered isPending');
  assert.equal(f.control(channelID, 1).props.disabled, true);
  await f.remount();
  assert.equal(f.control().props.disabled, true);
  await act(async () => f.control().props.onCheckedChange(true));
  assert.equal(f.writes.length, 1);
  assert.equal(f.control(other).props.disabled, false);
  await f.click(other);
  assert.deepEqual(f.writes.map(({ variables }) => variables.id), [channelID, other]);
  await act(async () => { for (const write of f.writes) write.reply({ errors: [{ message: 'synthetic busy' }] }); });
  assert.equal(f.control().props.disabled, false);
  assert.equal(f.control(other).props.disabled, false);
  assert.equal(f.notices.filter(({ type }) => type === 'success').length, 0);
});

test('server validation reason is visible, old state remains, and only a new manual click retries', async (t) => {
  const f = await fixture(t);
  await f.click();
  const reason = 'channel cannot be enabled: configured egress runtime is unavailable';
  await f.replyWrite({ errors: [{ message: reason, extensions: { code: 'INVALID_INPUT' } }], data: { updateChannelStatus: null } });
  assert.deepEqual(f.notices, [{ type: 'error', message: reason }]);
  assert.equal(f.control().props.checked, false);
  assert.equal(f.control().props.disabled, false);
  assert.equal(f.confirm(), undefined);
  assert.equal(f.reads.length, 0);
  assert.equal(f.writes.length, 1, 'mutation retry defaults must not replay status writes');
  await f.click();
  assert.equal(f.writes.length, 2);
  await f.replyWrite({ data: { updateChannelStatus: { id: channelID, status: 'enabled' } } });
  await f.replyList([row('enabled')]);
  assert.equal(f.control().props.checked, true);
});

test('missing or mismatched acknowledgement never reports success or changes the switch', async (t) => {
  const f = await fixture(t);
  for (const payload of [null, { id: channelID, status: 'disabled' }, { id: 'other', status: 'enabled' }]) {
    await f.click();
    await f.replyWrite({ data: { updateChannelStatus: payload } });
    assert.equal(f.control().props.checked, false);
    assert.equal(f.control().props.disabled, false);
  }
  assert.equal(f.notices.length, 3);
  assert.ok(f.notices.every((n) => n.type === 'error' && n.message === 'The server did not confirm the requested channel status.'));
  assert.equal(f.reads.length, 0);
});

test('write permission loss removes the switch; forbidden response is visible without clearing the session', async (t) => {
  const f = await fixture(t);
  await f.click();
  await f.replyWrite({ errors: [{ message: 'permission denied' }] }, 403);
  assert.deepEqual(f.notices, [{ type: 'error', message: "You don't have permission to perform this action" }]);
  assert.equal(sessionStorage.getItem('axonhub_access_token'), 'synthetic-channel-session');
  assert.equal(f.window.location.href, '/channels');
  assert.equal(f.control().props.checked, false);
  await f.setUser({ ...owner, isOwner: false, scopes: ['read_channels'] });
  assert.equal(f.control(), undefined);
  assert.equal(text(f.cell()), 'disabled');
  assert.equal(f.writes.length, 1);
});

test('expired session reports once and redirects; a network failure unlocks without a replay or success', async (t) => {
  const f = await fixture(t);
  await f.click();
  await act(async () => f.writes[0].reject(new TypeError('offline')));
  assert.deepEqual(f.notices, [{ type: 'error', message: 'Network error' }]);
  assert.equal(f.control().props.disabled, false);
  assert.equal(f.control().props.checked, false);
  assert.equal(f.writes.length, 1);
  await f.click();
  await f.replyWrite({}, 401);
  assert.equal(f.window.location.href, '/sign-in');
  assert.equal(sessionStorage.getItem('axonhub_access_token'), null);
  assert.deepEqual(f.notices.at(-1), { type: 'error', message: 'Session expired. Please sign in again.' });
  assert.equal(f.notices.length, 2);
});

test('disable submits once without a dialog, keeps the switch on after rejection and waits for a manual retry', async (t) => {
  const f = await fixture(t, { rows: [row('enabled')] });
  const toggle = f.control().props.onCheckedChange;
  await act(async () => { toggle(false); toggle(false); });
  assert.deepEqual(f.writes.map(({ operationName, variables }) => ({ operationName, variables })),
    [{ operationName: 'UpdateChannelStatus', variables: { id: channelID, status: 'disabled' } }]);
  assert.equal(f.confirm(), undefined);
  assert.equal(f.view.context.open, null);
  assert.equal(f.control().props.checked, true);
  assert.equal(f.control().props.disabled, true);
  await f.replyWrite({ errors: [{ message: 'synthetic disable rejected' }] });
  assert.deepEqual(f.notices, [{ type: 'error', message: 'synthetic disable rejected' }]);
  assert.equal(f.control().props.checked, true);
  assert.equal(f.control().props.disabled, false);
  assert.equal(f.writes.length, 1);
  await f.click();
  await f.replyWrite({ data: { updateChannelStatus: { id: channelID, status: 'disabled' } } });
  assert.equal(f.control().props.checked, false);
  await f.replyList([row()]);
  assert.equal(f.control().props.checked, false);
  assert.equal(f.confirm(), undefined);
  assert.deepEqual(f.writes.map(({ operationName }) => operationName), ['UpdateChannelStatus', 'UpdateChannelStatus']);
});

test('bulk disable still requires confirmation and losing write permission hides the single switch', async (t) => {
  const f = await fixture(t, { rows: [row('enabled')] });
  await act(async () => { f.view.context.setSelectedChannels(f.view.rows); f.view.context.setOpen('bulkDisable'); });
  assert.equal(f.view.bulkDisable.props.open, true);
  await act(async () => f.view.bulkDisable.props.onOpenChange(false));
  assert.equal(f.view.context.open, null);
  await f.setUser({ ...owner, isOwner: false, scopes: ['read_channels'] });
  assert.equal(f.control(), undefined);
  assert.equal(text(f.cell()), 'enabled');
  assert.equal(f.writes.length, 0);
});

test('archived restore and bulk enable remain separate confirmations, and the row test remains manual', async (t) => {
  const f = await fixture(t, { rows: [row('archived')] });
  assert.equal(f.control().props.disabled, true);
  await act(async () => f.menu('Restore').props.onClick());
  assert.equal(f.view.context.open, 'archive');
  assert.equal(f.view.archive.props.open, true);
  assert.match(text(f.view.archive.props.title), /Restore Channel/);
  assert.equal(f.writes.length, 0);
  await act(async () => f.view.archive.props.handleConfirm());
  assert.deepEqual(f.writes[0].variables, { id: channelID, status: 'enabled' });
  await f.replyWrite({ errors: [{ message: 'synthetic restore rejected' }] });
  assert.equal(f.view.context.open, 'archive');
  await act(async () => f.view.archive.props.onOpenChange(false));
  await act(async () => { f.view.context.setSelectedChannels(f.view.rows); f.view.context.setOpen('bulkEnable'); });
  assert.equal(f.view.bulk.props.open, true);
  assert.equal(f.writes.length, 1, 'opening bulk enable does not write');
  await act(async () => f.view.bulk.props.onOpenChange(false));
  assert.equal(f.writes.length, 1);
  const testButton = find(f.view.menus.get(channelID), (n) => n.props.onClick && n.props.className === 'h-8 px-3');
  let testing;
  await act(async () => { testing = testButton.props.onClick(); });
  assert.equal(f.writes.at(-1).operationName, 'TestChannel');
  assert.deepEqual(f.writes.at(-1).variables, { input: { channelID, modelID: 'offline-model' } });
  await f.replyWrite({ data: { testChannel: { success: true, latency: 0.2, message: 'offline response' } } });
  await testing;
  assert.equal(f.requests.filter(({ operationName }) => operationName === 'TestChannel').length, 1);
});

test('archive and delete keep their row-menu safety boundary; confirmed restore closes only on success', async (t) => {
  const f = await fixture(t);
  await act(async () => f.menu('Archive').props.onClick());
  assert.equal(f.view.archive.props.open, true);
  assert.match(text(f.view.archive.props.title), /Archive Channel/);
  assert.equal(f.writes.length, 0);
  await act(async () => f.view.archive.props.onOpenChange(false));
  await act(async () => f.menu('Delete').props.onClick());
  assert.equal(f.view.context.open, 'delete');
  assert.equal(f.writes.length, 0, 'delete still opens its independent confirmation, not a mutation');
  await act(async () => f.view.context.setOpen(null));
  await act(async () => f.menu('Archive').props.onClick());
  const confirm = f.view.archive.props.handleConfirm;
  await act(async () => { confirm(); confirm(); });
  assert.equal(f.writes.length, 1);
  assert.deepEqual(f.writes[0].variables, { id: channelID, status: 'archived' });
  await f.replyWrite({ data: { updateChannelStatus: { id: channelID, status: 'archived' } } });
  assert.equal(f.view.context.open, null);
  await f.replyList([row('archived')]);
  assert.equal(f.control().props.disabled, true);
  await act(async () => f.menu('Restore').props.onClick());
  assert.equal(f.writes.length, 1);
  await act(async () => f.view.archive.props.handleConfirm());
  assert.equal(f.view.context.open, 'archive');
  await f.replyWrite({ data: { updateChannelStatus: { id: channelID, status: 'enabled' } } });
  assert.equal(f.view.context.open, null);
  await f.replyList([row('enabled')]);
  assert.equal(f.control().props.checked, true);
  assert.equal(f.writes.length, 2);
});
