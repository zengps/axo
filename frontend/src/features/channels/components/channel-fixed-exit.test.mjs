import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { Children, act, createElement as h, isValidElement, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { I18nextProvider } from 'react-i18next';
import { QueryClient, QueryClientProvider, defaultScheduler, notifyManager, onlineManager } from '@tanstack/react-query';
import { createServer } from 'vite';

const directoryURL = '/admin/axo/channel-exit-options';
const project = 'gid://axonhub/Project/7';
const owner = { id: 'gid://axonhub/User/3', isOwner: true, preferLanguage: 'en', scopes: ['*'], projects: [] };
const writer = { ...owner, id: 'gid://axonhub/User/4', isOwner: false, scopes: ['read_channels', 'write_channels'],
  projects: [{ projectID: project, isOwner: true, scopes: ['*'], roles: [] }] };
const north = { name: 'North', url: 'http://127.0.0.1:38123' };
const south = { name: 'South', url: 'socks5h://127.0.0.1:38123/' }; // Same port, different preset key.
const legacyURL = 'http://legacy.invalid:18111';
const proxy = { type: 'url', url: 'http://ordinary.invalid:18109', username: 'proxy-test-user', password: 'proxy-test-password' };
const account = (id, name, exitURL) => ({ id, name, site: 'fixture.invalid', exitURL, channelIDs: [19],
  bindingCount: 1, revision: `fixture-revision-${id}`, editSupported: true });
const directory = { presets: [north, south], profiles: [{ id: 'fixture-codex', family: 'codex-cli' }], accounts: [
  account(41, 'First account', north.url), account(42, 'Second account', south.url),
  account(43, 'Unconfigured account', null), account(44, 'Legacy account', legacyURL),
] };
const keys = ['sk-offline-fixture-alpha', 'sk-offline-fixture-beta'];
const draft = { name: 'Manual channel', baseURL: 'https://upstream.invalid/v1', model: 'fixture-manual-model' };
function channel(settings = {}, apiKeys = [keys[0]]) {
  return { id: 'gid://axonhub/Channel/19', createdAt: '2025-01-01T00:00:00Z', updatedAt: '2025-01-02T00:00:00Z',
    type: 'openai_responses', name: 'Source channel', baseURL: draft.baseURL, status: 'disabled', policies: { stream: 'require' },
    credentials: { apiKeys }, supportedModels: [draft.model], manualModels: [draft.model], defaultTestModel: draft.model,
    autoSyncSupportedModels: false, autoSyncModelPattern: '', tags: [], settings };
}
function boundChannel(...ids) {
  return channel({ proxy, axoEgress: {
    config: { persona: 'none', profileID: '', gate: 'basic', auth: 'x-api-key', instructions: 'top', isolation: 'strict',
      ompHistoryCompatibility: false, ompToolNameRewrite: false, geminiToolCallCompatibility: false, headerTemplateID: '' },
    bindings: ids.map((accountID, i) => ({ accountID, credentialID: createHash('sha256').update(keys[i]).digest('hex') })),
  } }, keys.slice(0, ids.length));
}

let vite, ChannelsActionDialog, ChannelsModelMappingDialog, ChannelEgressFields, ChannelFixedExitField, ChannelBoundExitEditor, Form, FormField, Select, SelectItem, auth, projects, i18n;
const originals = Object.getOwnPropertyDescriptors(globalThis);
before(async () => {
  globalThis.fetch = () => { throw new Error('No network outside the fixture transport'); };
  vite = await createServer({
    configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } }, esbuild: { jsx: 'automatic' },
    // As in channel-limiter-cell: load the provider SVGs, not the icons barrel and its unrelated UI dependencies.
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
  ({ ChannelsActionDialog } = await load('features/channels/components/channels-action-dialog.tsx'));
  ({ ChannelsModelMappingDialog } = await load('features/channels/components/channels-model-mapping-dialog.tsx'));
  ({ ChannelEgressFields } = await load('features/channels/components/channel-egress-fields.tsx'));
  ({ ChannelFixedExitField } = await load('features/channels/components/channel-fixed-exit-field.tsx'));
  ({ ChannelBoundExitEditor } = await load('features/channels/components/channel-bound-exit-editor.tsx'));
  ({ Form, FormField } = await load('components/ui/form.tsx'));
  ({ Select, SelectItem } = await load('components/ui/select.tsx'));
  ({ useAuthStore: auth } = await load('stores/authStore.ts'));
  ({ useProjectStore: projects } = await load('stores/projectStore.ts'));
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
function find(tree, predicate) {
  for (const element of elements(tree)) if (predicate(element)) return element;
}
const byID = (id) => (node) => node.props['data-testid'] === id;
const text = (node) => isValidElement(node) ? Children.toArray(node.props.children).map(text).join('') : String(node ?? '');
const options = (select) => [...elements(select)].filter((n) => n.type === 'option');
function storage() {
  const values = new Map();
  return { getItem: (k) => values.get(k) ?? null, setItem: (k, v) => values.set(k, String(v)), removeItem: (k) => values.delete(k) };
}

// Headless leaf probes, as in managed-recipients and groups-page. React owns the state and effects;
// RHF registers the actual fields and runs its Zod resolver. Inspect the rendered controls instead of
// mounting the Radix portal or substituting a form, an egress decision, a query or a mutation hook.
function inspectDialog(view, props, closed) {
  function Bound({ element }) { view.bound = ChannelBoundExitEditor(element.props); return null; }
  function Fixed({ element }) {
    view.fixed = ChannelFixedExitField(element.props);
    const bound = find(view.fixed, (n) => n.type === ChannelBoundExitEditor);
    if (!bound) view.bound = null;
    return bound ? h(Bound, { element: bound, key: bound.key }) : null;
  }
  function Egress({ element }) {
    view.egress = ChannelEgressFields(element.props);
    const fixed = find(view.egress, (n) => n.type === ChannelFixedExitField);
    if (!fixed) view.fixed = view.bound = null;
    return fixed ? h(Fixed, { element: fixed }) : null;
  }
  return function Entry() {
    const [open, setOpen] = useState(true);
    view.dialog = ChannelsActionDialog({ ...props, open, onOpenChange(next) { closed.push(next); setOpen(next); } });
    view.fields.clear(); // Only expose controls rendered by this draft, not fields unmounted since the last render.
    if (!open) return null;
    const form = find(view.dialog, (n) => n.type === Form);
    const fields = [];
    for (const n of elements(form)) {
      if (n.type !== FormField) continue;
      fields.push(h(FormField, { ...n.props, key: n.props.name, render: (field) => {
        view.fields.set(n.props.name, n.props.render(field));
        return null;
      } }));
    }
    const egress = find(form, (n) => n.type === ChannelEgressFields);
    return h(Form, form.props, fields, egress && h(Egress, { element: egress }));
  };
}

function inspectMapping(view, currentRow, closed) {
  function Picker({ element, index }) {
    view.pickers[index] = element.type(element.props);
    return null;
  }
  return function Entry() {
    view.dialog = ChannelsModelMappingDialog({ currentRow, open: true, onOpenChange: (value) => closed.push(value) });
    const pickers = [...elements(view.dialog)].filter((node) => Array.isArray(node.props.options) && node.props.onChange);
    view.pickers = [];
    return pickers.map((element, index) => h(Picker, { element, index, key: `${index}:${element.key}` }));
  };
}

async function fixture(t, { user = owner, currentRow, duplicateFromRow, latest = currentRow, allowModelDirectory = false, exitDirectory = directory, mappingSources } = {}) {
  const document = new EventTarget();
  const window = Object.assign(new EventTarget(), { document, HTMLIFrameElement: class {} });
  document.defaultView = window;
  const globals = { window, localStorage: storage(), sessionStorage: storage(), IS_REACT_ACT_ENVIRONMENT: true };
  for (const [k, value] of Object.entries(globals)) Object.defineProperty(globalThis, k, { configurable: true, value });
  const previousAuth = auth.getState(), previousProject = projects.getState();
  const sessionToken = (actor) => `offline-channel-session-${actor.id.split('/').at(-1)}`;
  auth.getState().auth.setAccessToken(sessionToken(user), false);
  auth.getState().auth.setUser(user);
  projects.getState().setSelectedProjectId(project);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity, staleTime: Infinity }, mutations: { retry: false } } });
  const writes = [], reads = [], modelRequests = [], latestIDs = [], closed = [], unexpected = [];
  const replies = { options: () => Response.json(exitDirectory), rejectSave: false, me: user };
  const data = (body) => Response.json({ data: body });
  const connection = (row) => ({ edges: [{ cursor: 'c19', node: row }], totalCount: 1, pageInfo: { hasNextPage: false, hasPreviousPage: false } });
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    const method = init?.method ?? 'GET';
    if (url === directoryURL && method === 'GET') {
      reads.push(new Headers(init.headers).get('Authorization'));
      if (reads.at(-1) !== `Bearer ${sessionToken(replies.me)}`) unexpected.push('directory read used the wrong session');
      return replies.options();
    }
    if (method === 'PUT' && url === '/admin/axo/accounts/41/exit-preset' && replies.put) {
      const input = JSON.parse(init.body);
      if (new Headers(init.headers).get('Authorization') !== `Bearer ${sessionToken(replies.me)}`) unexpected.push('exit write used the wrong session');
      writes.push({ operationName: 'bound-exit', variables: input });
      return replies.put(input);
    }
    let operationName, variables;
    if (method === 'POST' && url === '/admin/graphql') {
      ({ operationName, variables } = JSON.parse(init.body));
      switch (operationName) {
        case 'Me': return data({ me: replies.me });
        case 'ProvidersCatalog': return data({ providersCatalog: { data: { providers: {} }, source: 'fixture', filtered: false } });
        case 'AllChannelTags': return data({ allChannelTags: [] });
        case 'GetChannelCallNames': if (mappingSources) return data({ allChannelSummarys: mappingSources }); break;
        case 'ProxyPresets': if (replies.presets) return data({ proxyPresets: replies.presets }); break;
        case 'QueryChannelNames': if (duplicateFromRow) return data({ queryChannels: connection({ name: duplicateFromRow.name }) }); break;
        case 'QueryChannels':
          if (latest && variables.input.where.id === latest.id) { latestIDs.push(latest.id); return data({ queryChannels: connection(latest) }); }
          break;
        case 'FetchModels': case 'SyncChannelModels':
          modelRequests.push({ operationName, variables });
          if (!allowModelDirectory) break;
          if (operationName === 'FetchModels' && replies.fetchGate) await replies.fetchGate;
          return data(operationName === 'FetchModels' ? { fetchModels: { models: (replies.ids ?? ['remote-fixture-model']).map((id) => ({ id })) } }
            : { syncChannelModels: { channelID: variables.channelID, supportedModels: ['synced-fixture-model'] } });
        case 'CreateChannel': case 'DuplicateChannel': case 'UpdateChannel': {
          writes.push({ operationName, variables });
          if (replies.rejectSave) return Response.json({ errors: [{ message: 'permission denied' }] }, { status: 403 });
          const field = { CreateChannel: 'createChannel', DuplicateChannel: 'duplicateChannel', UpdateChannel: 'updateChannel' }[operationName];
          return data({ [field]: { ...channel(), id: currentRow?.id ?? 'gid://axonhub/Channel/59', name: variables.input.name ?? currentRow?.name } });
        }
      }
    }
    // These failures can be swallowed by a query or by the dialog. Fail the test even if the UI keeps going.
    // In particular: no /state, unsolicited preset read, SaveProxyPreset, account write, probe or real upstream fetch.
    unexpected.push(`${method} ${url} ${operationName ?? ''}`);
    throw new Error(`Unexpected request: ${unexpected.at(-1)}`);
  });
  const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  t.after(async () => {
    try { await act(async () => root.unmount()); } finally {
      client.clear(); auth.setState(previousAuth); projects.setState(previousProject);
      for (const k of Object.keys(globals)) {
        if (originals[k]) Object.defineProperty(globalThis, k, originals[k]); else delete globalThis[k];
      }
    }
    assert.deepEqual(unexpected, []);
  });
  const view = { fields: new Map() };
  const Entry = mappingSources ? inspectMapping(view, currentRow, closed) : inspectDialog(view, { currentRow, duplicateFromRow }, closed);
  await act(async () => root.render(h(QueryClientProvider, { client }, h(I18nextProvider, { i18n }, h(Entry)))));
  const control = (id) => {
    for (const tree of [view.bound, view.fixed, view.egress, view.dialog, ...view.fields.values()]) {
      const node = find(tree, byID(id));
      if (node) return node;
    }
  };
  const change = (node, value) => {
    assert.ok(node && !node.props.disabled && !node.props.readOnly, 'control must be editable');
    const target = { value };
    return act(async () => node.props.onChange({ target, currentTarget: target }));
  };
  const choose = (id, value) => {
    const node = control(id);
    assert.ok(node && !node.props.disabled, id);
    if (node.type === 'select') {
      assert.ok(options(node).some((o) => !o.props.disabled && String(o.props.value) === String(value)), `available native option: ${value}`);
      return change(node, String(value));
    }
    if (node.props.items) {
      assert.ok(node.props.items.some((o) => !o.disabled && o.value === value));
      return act(async () => node.props.onValueChange(value));
    }
    const select = find(view.egress, (n) => n.type === Select && find(n, byID(id)));
    assert.ok(select && !select.props.disabled && find(select, (n) => n.type === SelectItem && n.props.value === value && !n.props.disabled));
    return act(async () => select.props.onValueChange(value));
  };
  const submit = () => {
    const button = control('channel-submit-button');
    assert.equal(button.props.type, 'submit');
    const form = find(view.dialog, (n) => n.type === 'form' && n.props.id === button.props.form);
    return act(async () => form.props.onSubmit({ preventDefault() {} }));
  };
  return { control, choose, change, view, reads, modelRequests, latestIDs, writes, closed, replies, submit,
    // Real session/permission consumers stay mounted on the same QueryClient. Do not clear
    // the old owner's cache for them: observing it as the replacement user would be a leak.
    signIn: (next) => act(async () => {
      replies.me = next;
      auth.getState().auth.setAccessToken(sessionToken(next), false);
      auth.getState().auth.setUser(next);
      client.setQueryData(['me'], next);
    }),
    strict: (on) => choose('channel-strict-egress', on ? 'strict' : 'standard'),
    fixed: () => control('channel-fixed-exit'), feedback: () => text(control('channel-fixed-exit-feedback')),
    reload: () => { const button = control('channel-fixed-exit-reload'); assert.ok(button && !button.props.disabled); return act(async () => button.props.onClick()); },
    async blocked() {
      assert.equal(control('channel-submit-button').props.disabled, true);
      const before = writes.length;
      await submit(); // Enter/programmatic submit must not bypass the disabled footer.
      assert.equal(writes.length, before); assert.deepEqual(closed, []);
    },
    async save(operation) {
      assert.ok(!control('channel-submit-button').props.disabled);
      const before = writes.length;
      await submit();
      assert.deepEqual(writes.slice(before).map((w) => w.operationName), [operation]);
      assert.deepEqual(closed, [false], 'a successfully parsed mutation response closes the dialog');
      return writes.at(-1).variables;
    },
  };
}

async function addManualModel(f, model) {
  const input = () => find(f.view.dialog, (n) => n.props.placeholder === i18n.t('channels.dialogs.fields.supportedModels.description') && n.props.onKeyDown);
  await f.change(input(), model);
  await act(async () => input().props.onKeyDown({ key: 'Enter', preventDefault() {} }));
}

async function fillCreate(f) {
  await f.choose('api-format-select', 'openai/responses');
  await f.change(f.control('channel-name-input'), draft.name);
  await f.change(f.control('channel-base-url-input'), draft.baseURL);
  await f.change(f.control('channel-api-key-input'), keys[0]);
  await f.choose('channel-stream-policy-select', 'require');
  await addManualModel(f, draft.model);
}
async function fillOrdinaryProxy(f) {
  const picker = find(f.view.dialog, (n) => n.type === Select && find(n, (item) => item.type === SelectItem && item.props.value === 'environment'));
  assert.ok(find(picker, (item) => item.type === SelectItem && item.props.value === 'url'));
  await act(async () => picker.props.onValueChange('url'));
  for (const key of ['url', 'username', 'password']) {
    await f.change(find(f.view.dialog, (n) => n.props.placeholder === i18n.t(`channels.dialogs.proxy.fields.${key}.placeholder`)), proxy[key]);
  }
}
function checkDraft(input) {
  assert.equal(input.type, 'openai_responses'); assert.equal(input.name, draft.name); assert.equal(input.baseURL, draft.baseURL);
  assert.deepEqual(input.policies, { stream: 'require' }); assert.deepEqual(input.credentials.apiKeys, [keys[0]]);
  assert.deepEqual(input.supportedModels, [draft.model]); assert.deepEqual(input.manualModels, [draft.model]);
  assert.equal(input.defaultTestModel, draft.model);
}

const fetchID = 'channel-fetch-models', syncID = 'channel-sync-models', autoSyncID = 'auto-sync-supported-models-checkbox';
const fetchedHeading = (f) => find(f.view.dialog, (n) => n.type === 'h3' && text(n) === i18n.t('channels.dialogs.fields.supportedModels.fetchedModelsLabel'));
const syncPatternInput = (f) => find(f.view.fields.get('autoSyncModelPattern'), (n) => n.props.name === 'autoSyncModelPattern');

function assertNoOnlineModels(f) {
  for (const id of [fetchID, syncID, autoSyncID, 'auto-sync-supported-models-tip', 'channel-strict-models-hint']) {
    assert.equal(f.control(id), undefined, `${id} must not be rendered`);
  }
  assert.equal(syncPatternInput(f), undefined);
  assert.equal(fetchedHeading(f), undefined);
}

function modelButton(f, id) {
  const node = f.control(id);
  assert.ok(node && node.props.type === 'button' && !node.props.disabled, `${id} must be an available button`);
  return node;
}

for (const [role, user] of [['channel writer / project owner', writer], ['system owner', owner]]) {
  test(`ordinary create by ${role} needs no exit directory, settings credentials or owner-only egress input`, async (t) => {
    const f = await fixture(t, { user });
    await fillCreate(f);
    assert.equal(f.fixed(), undefined);
    assert.equal(f.control('channel-egress-native-turn-recovery').props.disabled, true, 'save the route before opting in');
    const { input } = await f.save('CreateChannel');
    checkDraft(input);
    assert.ok(!Object.hasOwn(input.settings, 'axoEgress'));
    assert.deepEqual(input.settings.proxy, { type: 'environment' }); assert.equal(f.reads.length, 0);
  });
}

const nativeSwitch = 'channel-egress-native-turn-recovery';
function recoveryChannel(available, saved) {
  const original = channel({ axoEgress: { config: {
    persona: 'none', profileID: '', gate: 'basic', auth: 'x-api-key', instructions: 'top', isolation: 'standard',
    ompHistoryCompatibility: false, ompToolNameRewrite: false, geminiToolCallCompatibility: false, headerTemplateID: '',
    ...(saved === undefined ? {} : { nativeTurnRecovery: saved }),
  }, bindings: [] } });
  return { ...original, nativeTurnRecoveryAvailable: available, defaultEndpoints: [{ apiFormat: 'openai/responses' }],
    endpoints: available ? [{ apiFormat: 'openai/responses_compact' }] : [] };
}
test('editing a declared Responses + compact channel opts in without changing endpoints or other switches', async (t) => {
  const row = recoveryChannel(true);
  const f = await fixture(t, { currentRow: row });
  assert.equal(f.control(nativeSwitch).props.checked, false);
  assert.equal(f.control(nativeSwitch).props.disabled, false);
  await act(async () => f.control(nativeSwitch).props.onCheckedChange(true));
  const { input } = await f.save('UpdateChannel');
  assert.deepEqual(input.settings.axoEgress.config, { ...row.settings.axoEgress.config, nativeTurnRecovery: true });
  assert.equal(input.endpoints, undefined);
  assert.equal(input.credentials, undefined);
});
test('an OMP Responses route without a Compact endpoint can opt in separately', async (t) => {
  const f = await fixture(t, { currentRow: recoveryChannel(false, false) });
  assert.equal(f.control(nativeSwitch).props.disabled, false);
  await act(async () => f.control(nativeSwitch).props.onCheckedChange(true));
  const { input } = await f.save('UpdateChannel');
  assert.equal(input.settings.axoEgress.config.nativeTurnRecovery, true);
  assert.equal(input.endpoints, undefined);
});
test('a copy keeps the source opt-in for the inherited route', async (t) => {
  const row = recoveryChannel(true, true);
  const f = await fixture(t, { duplicateFromRow: row });
  assert.equal(f.control(nativeSwitch).props.checked, true);
  const { input } = await f.save('DuplicateChannel');
  assert.equal(input.settings.axoEgress.config.nativeTurnRecovery, true);
  assert.equal(input.endpoints, undefined, 'duplicateChannel inherits the source endpoints');
});
test('an unsupported channel cannot opt in, and an unrelated edit leaves its stored settings alone', async (t) => {
  const f = await fixture(t, { currentRow: { ...recoveryChannel(false, false), type: 'anthropic', defaultEndpoints: [{ apiFormat: 'anthropic/messages' }] } });
  assert.equal(f.control(nativeSwitch).props.disabled, true);
  await f.change(f.control('channel-name-input'), 'Other name');
  const { input } = await f.save('UpdateChannel');
  assert.equal(input.settings?.axoEgress, undefined);
});
test('a previously enabled channel that lost its route can be explicitly disabled', async (t) => {
  const f = await fixture(t, { currentRow: { ...recoveryChannel(false, true), type: 'anthropic', defaultEndpoints: [{ apiFormat: 'anthropic/messages' }] } });
  assert.equal(f.control(nativeSwitch).props.checked, true);
  await act(async () => f.control(nativeSwitch).props.onCheckedChange(false));
  assert.equal(f.control(nativeSwitch).props.disabled, true);
  const { input } = await f.save('UpdateChannel');
  assert.equal(input.settings.axoEgress.config.nativeTurnRecovery, false);
});
test('a changed destination cannot carry a new recovery opt-in through save', async (t) => {
  const f = await fixture(t, { currentRow: recoveryChannel(true, false) });
  await act(async () => f.control(nativeSwitch).props.onCheckedChange(true));
  await f.change(f.control('channel-base-url-input'), 'https://changed.invalid/v1');
  await f.blocked();
  await act(async () => f.control(nativeSwitch).props.onCheckedChange(false));
  assert.equal(f.control(nativeSwitch).props.disabled, true);
  const { input } = await f.save('UpdateChannel');
  assert.equal(input.baseURL, 'https://changed.invalid/v1');
  assert.equal(input.settings?.axoEgress, undefined);
});

test('manual strict create sends only the last exact preset; denial retains the draft and never retries as an ordinary channel', async (t) => {
  const f = await fixture(t);
  await fillCreate(f); await fillOrdinaryProxy(f);
  assert.equal(f.reads.length, 0);
  await f.strict(true);
  const select = f.fixed();
  assert.equal(select.type, 'select'); assert.equal(select.props.value, '');
  const label = find(f.view.fixed, (n) => n.props.htmlFor === select.props.id);
  assert.equal(text(label), 'Fixed exit');
  assert.equal(select.props['aria-describedby'], f.control('channel-fixed-exit-feedback').props.id);
  assert.deepEqual(options(select).filter((o) => o.props.value).map((o) => [o.props.value, text(o)]).sort(),
    [[north.url, north.name], [south.url, south.name]].sort());
  await f.blocked(); // The already-complete ordinary proxy is not an account exit.
  assertNoOnlineModels(f);
  await f.choose('channel-egress-persona', 'codex-cli');
  await f.choose('channel-fixed-exit', north.url); assert.equal(f.fixed().props.value, north.url);
  await f.choose('channel-fixed-exit', south.url); assert.equal(f.fixed().props.value, south.url);
  await f.choose('channel-fixed-exit', ''); assert.equal(f.fixed().props.value, ''); await f.blocked();
  await f.choose('channel-fixed-exit', south.url);
  assert.equal(f.reads.length, 1, 'choice changes reuse the same verified directory');
  f.replies.rejectSave = true;
  await f.submit();
  assert.deepEqual(f.writes.map((w) => w.operationName), ['CreateChannel']); assert.deepEqual(f.closed, []);
  assert.equal(f.fixed().props.value, south.url); assert.equal(f.control('channel-name-input').props.value, draft.name);
  assert.ok(find(f.control('channel-fixed-exit-feedback'), (n) => n.props.role === 'alert'));
  f.replies.rejectSave = false;
  const { input } = await f.save('CreateChannel');
  assert.deepEqual(f.writes[0].variables.input, input);
  checkDraft(input); assert.deepEqual(input.settings.proxy, proxy);
  const egress = input.settings.axoEgress;
  assert.equal(egress.config.isolation, 'strict'); assert.equal(egress.config.persona, 'codex-cli');
  assert.equal(egress.defaultAccountID, 0); assert.deepEqual(egress.bindings, []); assert.equal(egress.accountExitPresetURL, south.url);
  assert.deepEqual(f.modelRequests, [], 'strict create and retry never fetch or sync models');
});

test('switching strict off drops only the fixed exit and strict-only account, not the client shape or ordinary proxy', async (t) => {
  const f = await fixture(t);
  await fillCreate(f); await fillOrdinaryProxy(f);
  await f.choose('channel-egress-persona', 'codex-cli');
  assert.equal(f.fixed(), undefined, 'client shape alone must not turn on strict isolation');
  await f.strict(true); await f.choose('channel-fixed-exit', north.url);
  await f.strict(false); assert.equal(f.fixed(), undefined);
  await f.strict(true); assert.equal(f.fixed().props.value, ''); await f.blocked();
  await f.choose('channel-egress-account', 42); assert.equal(f.fixed().props.value, south.url);
  await f.strict(false); assert.equal(f.fixed(), undefined);
  const { input } = await f.save('CreateChannel');
  checkDraft(input); assert.deepEqual(input.settings.proxy, proxy);
  const egress = input.settings.axoEgress;
  assert.equal(egress.config.persona, 'codex-cli'); assert.equal(egress.config.isolation, 'standard');
  assert.equal(egress.defaultAccountID, 0); assert.ok(!Object.hasOwn(egress, 'accountExitPresetURL'));
});

test('loading, forbidden, empty, failed and removed choices block submit; manual rereads recover without replacing form values', async (t) => {
  const f = await fixture(t);
  const pending = Promise.withResolvers();
  f.replies.options = () => pending.promise;
  await fillCreate(f); await f.strict(true);
  assert.ok(f.fixed().props.disabled); await f.blocked();
  const loading = f.feedback(); assert.ok(loading);
  await act(async () => pending.resolve(Response.json({ error: 'private-fixture-detail' }, { status: 403 })));
  const denied = f.feedback(); assert.ok(denied && denied !== loading && !denied.includes('private-fixture-detail'));
  assert.ok(f.fixed().props.disabled); await f.blocked();
  f.replies.options = () => Response.json({ profiles: [], accounts: [], presets: [] });
  await f.reload(); assert.ok(f.fixed().props.disabled); assert.notEqual(f.feedback(), denied); await f.blocked();
  f.replies.options = () => Response.json(directory);
  await f.reload(); await f.choose('channel-fixed-exit', north.url);
  f.replies.options = () => Response.json({ error: 'private-reload-failure' }, { status: 503 });
  await f.reload();
  assert.ok(f.fixed().props.disabled); assert.ok(!f.feedback().includes('private-reload-failure'));
  assert.notEqual(f.feedback(), denied);
  assert.ok(!options(f.fixed()).some((o) => o.props.value === north.url), 'a failed reread cannot expose cached choices');
  await f.blocked();
  f.replies.options = () => Response.json({ ...directory, presets: [south] });
  await f.reload();
  assert.ok(!options(f.fixed()).some((o) => !o.props.disabled && o.props.value === north.url)); await f.blocked();
  assert.equal(f.reads.length, 5);
  await f.choose('channel-fixed-exit', south.url);
  const { input } = await f.save('CreateChannel');
  checkDraft(input); assert.equal(input.settings.axoEgress.accountExitPresetURL, south.url);
});

test('a project owner is not a directory owner: strict cannot silently submit, but switching back to ordinary works', async (t) => {
  const f = await fixture(t, { user: writer });
  await fillCreate(f); await f.strict(true);
  assert.ok(f.fixed().props.disabled); assert.ok(f.feedback()); await f.blocked();
  await f.reload(); assert.equal(f.reads.length, 0); await f.blocked();
  await f.strict(false);
  const { input } = await f.save('CreateChannel'); checkDraft(input); assert.ok(!Object.hasOwn(input.settings, 'axoEgress'));
});

test('switching owners on the open form hides old choices; a late reply cannot leak across the new owner or a demotion', async (t) => {
  const f = await fixture(t);
  await fillCreate(f); await f.strict(true); await f.choose('channel-fixed-exit', north.url);
  const oldRead = Promise.withResolvers(), newRead = Promise.withResolvers();
  f.replies.options = () => oldRead.promise;
  await f.reload();
  f.replies.options = () => newRead.promise;
  await f.signIn({ ...owner, id: 'gid://axonhub/User/8' });
  assert.equal(f.reads.length, 3); assert.ok(f.fixed().props.disabled); assert.equal(f.fixed().props.value, '');
  assert.ok(!options(f.fixed()).some((o) => text(o) === north.name));
  const other = { name: 'Other owner only', url: 'http://other.invalid:38011' };
  const overlapping = { name: 'Replacement catalog label', url: north.url };
  await act(async () => newRead.resolve(Response.json({ profiles: [], accounts: [], presets: [other, overlapping] })));
  assert.equal(f.fixed().props.value, '', 'even an identical URL in the next directory is not consent to reuse the previous session draft');
  assert.ok(!options(f.fixed()).some((o) => text(o) === north.name)); await f.blocked();
  await f.choose('channel-fixed-exit', other.url);
  await act(async () => oldRead.resolve(Response.json(directory)));
  assert.equal(f.fixed().props.value, other.url);
  assert.deepEqual(options(f.fixed()).filter((o) => o.props.value && !o.props.disabled).map(text).sort(), [other.name, overlapping.name].sort());
  await f.signIn(writer);
  assert.equal(f.reads.length, 3); assert.ok(f.fixed().props.disabled); assert.equal(f.fixed().props.value, '');
  assert.ok(!options(f.fixed()).some((o) => text(o) === other.name)); await f.blocked();
});

test('equal short names are distinguished by safe address groups; the selected protocol and exact key reach CreateChannel', async (t) => {
  const f = await fixture(t);
  const name = 'Shared label';
  f.replies.options = () => Response.json({ ...directory, presets: [north, south].map((p) => ({ ...p, name })) });
  await fillCreate(f); await f.strict(true);
  const groups = [...elements(f.fixed())].filter((n) => n.type === 'optgroup');
  assert.equal(groups.length, 2);
  for (const preset of [north, south]) {
    const group = groups.find((g) => options(g).some((o) => o.props.value === preset.url));
    assert.ok(group?.props.label.includes(preset.url.replace(/\/$/, '')), 'the group identifies the scheme, host and port');
    assert.deepEqual(options(group).map(text), [name], 'the option itself remains the short name');
    await f.choose('channel-fixed-exit', preset.url); assert.equal(f.fixed().props.value, preset.url);
  }
  const { input } = await f.save('CreateChannel');
  assert.equal(input.settings.axoEgress.accountExitPresetURL, south.url); assert.deepEqual(input.settings.proxy, { type: 'environment' });
});

test('choosing an account without an exit blocks create; an account with an exit displays its own preset read-only', async (t) => {
  const f = await fixture(t);
  await fillCreate(f); await f.strict(true); await f.choose('channel-fixed-exit', south.url);
  await f.choose('channel-egress-account', 43);
  assert.ok(f.fixed().props.disabled); assert.equal(f.fixed().props.value, ''); await f.blocked();
  await f.choose('channel-egress-account', 41);
  assert.ok(f.fixed().props.disabled); assert.equal(f.fixed().props.value, north.url);
  assert.equal(text(options(f.fixed()).find((o) => o.props.value === north.url)), north.name);
  const { input } = await f.save('CreateChannel');
  assert.equal(input.settings.axoEgress.config.isolation, 'strict'); assert.equal(input.settings.axoEgress.defaultAccountID, 41);
  assert.ok(!Object.hasOwn(input.settings.axoEgress, 'accountExitPresetURL')); assert.deepEqual(input.settings.proxy, { type: 'environment' });
});

test('duplicate may retain an unlisted but verified account exit without replaying its address or source credential IDs', async (t) => {
  const source = boundChannel(44);
  const f = await fixture(t, { duplicateFromRow: source });
  assert.ok(f.fixed().props.disabled); assert.equal(f.fixed().props.value, legacyURL);
  assert.ok(f.feedback().includes(legacyURL)); assert.ok(!text(options(f.fixed())[0]).includes(legacyURL));
  f.replies.options = () => Response.json({ ...directory, accounts: [] });
  await f.reload(); await f.blocked();
  assert.equal(f.fixed().props.value, '', 'a vanished account cannot inherit the last successful lookup');
  f.replies.options = () => Response.json(directory);
  await f.reload(); assert.equal(f.fixed().props.value, legacyURL);
  const { sourceID, input } = await f.save('DuplicateChannel');
  assert.equal(sourceID, source.id); assert.notEqual(input.name, source.name); assert.deepEqual(input.credentials.apiKeys, [keys[0]]);
  assert.deepEqual(input.settings.proxy, proxy); assert.equal(input.settings.axoEgress.config.isolation, 'strict');
  assert.equal(input.settings.axoEgress.defaultAccountID, 44);
  assert.ok(!Object.hasOwn(input.settings.axoEgress, 'bindings')); assert.ok(!Object.hasOwn(input.settings.axoEgress, 'accountExitPresetURL'));
});

test('duplicate can explicitly leave source bindings and request a new account on a different fixed exit', async (t) => {
  const source = boundChannel(41);
  const f = await fixture(t, { duplicateFromRow: source });
  assert.ok(f.fixed().props.disabled); assert.equal(f.fixed().props.value, north.url);
  await f.choose('channel-egress-account', 0); assert.equal(f.fixed().props.value, ''); await f.blocked();
  await f.choose('channel-fixed-exit', south.url);
  const { sourceID, input } = await f.save('DuplicateChannel');
  assert.equal(sourceID, source.id); assert.deepEqual(input.settings.proxy, proxy);
  assert.deepEqual(input.settings.axoEgress.bindings, []); assert.equal(input.settings.axoEgress.defaultAccountID, 0);
  assert.equal(input.settings.axoEgress.accountExitPresetURL, south.url);
});

test('edit adds strict exit intent at UpdateChannel, preserving the latest ordinary proxy and unrelated rate limit', async (t) => {
  const source = channel({ proxy: { type: 'disabled' }, rateLimit: { maxConcurrent: 2 } });
  const latest = { ...source, settings: { proxy, rateLimit: { maxConcurrent: 9 } } };
  const f = await fixture(t, { currentRow: source, latest });
  await f.change(f.control('channel-name-input'), 'Edited name'); await f.strict(true); await f.blocked();
  await f.choose('channel-fixed-exit', south.url);
  const { id, input } = await f.save('UpdateChannel');
  assert.deepEqual(f.latestIDs, [source.id]); assert.equal(id, source.id); assert.equal(input.name, 'Edited name');
  assert.deepEqual(input.settings.proxy, proxy); assert.deepEqual(input.settings.rateLimit, latest.settings.rateLimit);
  assert.equal(input.settings.axoEgress.config.isolation, 'strict'); assert.equal(input.settings.axoEgress.accountExitPresetURL, south.url);
  assert.ok(!Object.hasOwn(input, 'credentials'));
});

test('a new concurrent binding blocks a stale exit change instead of overwriting the latest account assignment', async (t) => {
  const source = channel();
  const f = await fixture(t, { currentRow: source, latest: boundChannel(41) });
  await f.strict(true); await f.choose('channel-fixed-exit', south.url);
  assert.ok(!f.control('channel-submit-button').props.disabled);
  await f.submit();
  assert.deepEqual(f.latestIDs, [source.id]); assert.deepEqual(f.writes, []); assert.deepEqual(f.closed, []);
  assert.equal(f.fixed().props.value, south.url);
});

test('mixed bindings display each account and never guess one; losing directory access still permits a name-only edit', async (t) => {
  const source = boundChannel(41, 42);
  const f = await fixture(t, { currentRow: source });
  assert.ok(f.fixed().props.disabled); assert.equal(f.fixed().props.value, '');
  const summaries = [...elements(f.control('channel-fixed-exit-feedback'))].filter((n) => n.type === 'li').map(text);
  for (const [accountName, preset] of [['First account', north], ['Second account', south]]) {
    assert.ok(summaries.some((s) => s.includes(accountName) && s.includes(preset.name)));
  }
  await f.change(f.control('channel-name-input'), 'Keep both accounts');
  f.replies.options = () => Response.json({ error: 'private-fixture-detail' }, { status: 403 });
  await f.reload(); assert.ok(f.fixed().props.disabled);
  assert.ok(!f.feedback().includes(north.name) && !f.feedback().includes(south.name));
  const { id, input } = await f.save('UpdateChannel');
  assert.equal(id, source.id); assert.equal(input.name, 'Keep both accounts');
  assert.ok(!Object.hasOwn(input.settings ?? {}, 'axoEgress')); assert.ok(!Object.hasOwn(input, 'credentials'));
});

test('model lookup outside Quick Add requires a ready ordinary draft and discards a reply across a strict round trip', async (t) => {
  const f = await fixture(t, { allowModelDirectory: true });
  const base = () => f.control('channel-base-url-input');
  assert.equal(f.control(fetchID), undefined, 'ordinary OpenAI create has no key yet');
  await f.change(base(), '');
  await f.change(f.control('channel-api-key-input'), keys[0]);
  assert.equal(f.control(fetchID), undefined, 'a key without an endpoint is not enough');
  await f.change(base(), draft.baseURL);
  assert.ok(f.control('quick-models'));
  assert.equal(find(f.control('quick-models'), byID(fetchID)), undefined);
  assert.equal(fetchedHeading(f), undefined);
  assert.deepEqual(f.modelRequests, [], 'eligibility alone must not start a request');

  const gate = Promise.withResolvers();
  f.replies.fetchGate = gate.promise;
  let lookup;
  await act(async () => { lookup = modelButton(f, fetchID).props.onClick(); });
  const request = { operationName: 'FetchModels', variables: { input: { channelType: 'openai', baseURL: draft.baseURL, apiKey: keys[0] } } };
  assert.deepEqual(f.modelRequests, [request]);
  try {
    await f.strict(true); assertNoOnlineModels(f);
    await f.strict(false);
  } finally {
    await act(async () => { gate.resolve(); await lookup; });
  }
  assert.equal(fetchedHeading(f), undefined, 'returning to the same endpoint cannot revive its old result');
  assert.deepEqual(f.modelRequests, [request]);
  await act(async () => modelButton(f, fetchID).props.onClick());
  assert.ok(fetchedHeading(f), 'a fresh, explicitly requested directory opens the fetched-models panel');
  await f.strict(true); assertNoOnlineModels(f);
  await f.strict(false); assert.equal(fetchedHeading(f), undefined);
  assert.deepEqual(f.modelRequests, [request, request]);
});

for (const savedStrict of [false, true]) {
  test(`model lookup and sync cannot send credentials ${savedStrict ? 'after switching a saved strict channel off without saving' : 'after switching an ordinary draft to strict'}`, async (t) => {
    const source = { ...(savedStrict ? boundChannel(41) : channel()), autoSyncSupportedModels: true, autoSyncModelPattern: '.*fixture.*' };
    const f = await fixture(t, { currentRow: source, allowModelDirectory: true });
    const click = (id) => act(async () => modelButton(f, id).props.onClick());
    assert.deepEqual(f.modelRequests, []);
    if (savedStrict) {
      assertNoOnlineModels(f);
    } else {
      assert.equal(f.control(autoSyncID).props.checked, true);
      assert.equal(syncPatternInput(f).props.value, source.autoSyncModelPattern);
      assert.equal(fetchedHeading(f), undefined);
      await click(fetchID); assert.ok(fetchedHeading(f));
      await click(syncID);
      assert.deepEqual(f.modelRequests, [
        { operationName: 'FetchModels', variables: { input: { channelType: source.type, channelID: source.id, baseURL: draft.baseURL, apiKey: keys[0] } } },
        { operationName: 'SyncChannelModels', variables: { channelID: source.id, pattern: source.autoSyncModelPattern } },
      ], 'ordinary edit can explicitly use both actions at the mocked transport');
    }
    const before = f.modelRequests.slice();
    await f.strict(!savedStrict);
    if (!savedStrict) await f.choose('channel-fixed-exit', south.url);
    assertNoOnlineModels(f);
    const manual = 'offline-manual-addition';
    const suggestion = find(f.control('quick-models'), (n) => n.props['data-testid']?.startsWith('quick-model-'));
    assert.ok(suggestion);
    const suggested = text(suggestion);
    await addManualModel(f, manual);
    await click(suggestion.props['data-testid']);
    await click('add-selected-models-button');
    const { input } = await f.save('UpdateChannel');
    assert.deepEqual(input.manualModels, [...source.manualModels, manual]);
    assert.deepEqual(input.supportedModels, [...(savedStrict ? [] : ['synced-fixture-model']), ...source.manualModels, manual, suggested],
      'a directory response omitting a private manual ID cannot remove it from the supported list');
    assert.ok(!Object.hasOwn(input, 'autoSyncSupportedModels') && !Object.hasOwn(input, 'autoSyncModelPattern'), 'do not overwrite saved preferences');
    assert.deepEqual(f.modelRequests, before, 'local editing and save must not initiate a model fetch or sync');
  });
}

test('model lookup stays absent when copying a strict source as ordinary; the copy retains its models and sync preferences', async (t) => {
  const source = { ...boundChannel(41), autoSyncSupportedModels: true, autoSyncModelPattern: '^fixture-.*' };
  const f = await fixture(t, { duplicateFromRow: source });
  assertNoOnlineModels(f);
  await f.strict(false); assertNoOnlineModels(f);
  const { sourceID, input } = await f.save('DuplicateChannel');
  assert.equal(sourceID, source.id);
  assert.deepEqual(input.supportedModels, source.supportedModels); assert.deepEqual(input.manualModels, source.manualModels);
  assert.equal(input.autoSyncSupportedModels, true); assert.equal(input.autoSyncModelPattern, source.autoSyncModelPattern);
  assert.deepEqual(f.modelRequests, []);
});

test('alias and target menus are independent of the draft; a custom alias survives list mode and saves against latest settings', async (t) => {
  const row = channel({ modelMappings: [{ from: 'own-alias', to: draft.model }] });
  const latest = { ...row, settings: { ...row.settings, proxy, rateLimit: { maxConcurrent: 3 } } };
  const sources = [row, { ...channel({ modelMappings: [{ from: 'other-alias', to: 'other-target' }] }), id: 'gid://axonhub/Channel/20' }];
  const f = await fixture(t, { currentRow: row, latest, mappingSources: sources });
  const items = (index) => [...elements(f.view.pickers[index])].filter((node) => node.type === SelectItem);
  const choices = (index) => items(index).filter((node) => !byID('model-mapping-alias-manual-option')(node)).map((node) => node.props.value);
  assert.deepEqual(choices(0), ['other-alias']);
  assert.deepEqual(choices(1), [draft.model]);
  await act(async () => f.view.pickers[1].props.onValueChange(draft.model));
  const manual = items(0).find(byID('model-mapping-alias-manual-option'));
  await act(async () => f.view.pickers[0].props.onValueChange(manual.props.value));
  const enter = (value) => f.change(find(f.view.pickers[0], byID('model-mapping-alias-input')), value);
  await enter('  own-alias  ');
  await act(async () => f.control('add-model-mapping-button').props.onClick());
  assert.equal(text(find(f.view.dialog, (node) => node.props.role === 'alert')), i18n.t('channels.dialogs.settings.modelMapping.duplicateAlias'));
  await enter('__manual__');
  await act(async () => find(f.view.pickers[0], byID('model-mapping-alias-select-toggle')).props.onClick());
  assert.deepEqual(choices(0), ['other-alias']);
  assert.equal(text(find(f.view.pickers[0], byID('model-mapping-alias-picker'))), '__manual__');
  assert.notEqual(items(0).find(byID('model-mapping-alias-manual-option')).props.value, '__manual__');
  await act(async () => f.control('add-model-mapping-button').props.onClick());
  const edit = find(f.view.dialog, (node) => node.props.onDoubleClick);
  await act(async () => edit.props.onDoubleClick());
  assert.deepEqual(choices(2), ['other-alias']);
  await act(async () => f.view.pickers[2].props.onValueChange('other-alias'));
  const save = () => act(async () => find(f.view.dialog, (node) => node.type === 'form').props.onSubmit({ preventDefault() {} }));
  await save();
  assert.deepEqual(f.writes, [], 'a footer submission cannot silently discard an inline edit');
  await act(async () => find(f.view.dialog, (node) => node.props.type === 'button' && text(node) === i18n.t('common.buttons.save')).props.onClick());
  assert.deepEqual(choices(0), []);
  await save();
  assert.deepEqual(f.closed, [false]);
  const { settings } = f.writes[0].variables.input;
  assert.deepEqual(settings.modelMappings, [{ from: 'other-alias', to: draft.model }, { from: '__manual__', to: draft.model }]);
  assert.deepEqual(settings.proxy, proxy);
  assert.deepEqual(settings.rateLimit, latest.settings.rateLimit);
});

test('directory size does not change free input; refresh cannot erase the draft or turn it into a suggestion', async (t) => {
  const row = { ...channel(), defaultTestModel: 'unlisted-test-id' };
  const f = await fixture(t, { currentRow: row, allowModelDirectory: true });
  const input = () => f.control('channel-model-input');
  const defaults = () => f.control('default-test-model-select').props;
  const fetch = () => act(async () => f.control(fetchID).props.onClick());
  const typed = 'custom/Any，custom/Another,custom/Any';
  await f.change(input(), typed);
  f.replies.ids = [...Array.from({ length: 21 }, (_, i) => `remote-${i}`), ' ', 'remote-0'];
  await fetch();
  assert.equal(input().props.value, typed);
  const list = find(f.view.dialog, (node) => node.type === 'datalist' && node.props.id === input().props.list);
  assert.deepEqual(options(list).map((item) => item.props.value), f.replies.ids.slice(0, 21));
  await act(async () => input().props.onKeyDown({ key: 'Enter', nativeEvent: { isComposing: true } }));
  assert.equal(input().props.value, typed);
  f.replies.ids = [];
  await fetch();
  assert.equal(input().props.list, undefined);
  assert.equal(input().props.value, typed);
  await addManualModel(f, typed);
  assert.deepEqual(defaults().items.map((item) => item.value), [draft.model, 'custom/Any', 'custom/Another']);
  assert.equal(defaults().placeholder, 'unlisted-test-id');
  const { input: update } = await f.save('UpdateChannel');
  assert.deepEqual(update.supportedModels, [draft.model, 'custom/Any', 'custom/Another']);
  assert.deepEqual(update.manualModels, update.supportedModels);
  assert.equal(update.defaultTestModel, undefined, 'the unrelated stored default must not be replaced by the first option');
});

test('adding a model to an empty channel validates the edited list, and removing the selected default chooses a remaining model', async (t) => {
  const row = { ...channel(), supportedModels: [], manualModels: [], defaultTestModel: '' };
  const f = await fixture(t, { currentRow: row });
  await addManualModel(f, 'first,second');
  await f.choose('default-test-model-select', 'second');
  const badge = find(f.view.dialog, (node) => node.props.variant === 'secondary' && text(node) === 'second');
  await act(async () => find(badge, (node) => node.type === 'button').props.onClick());
  const { input } = await f.save('UpdateChannel');
  assert.deepEqual(input.supportedModels, ['first']);
  assert.deepEqual(input.manualModels, ['first']);
  assert.equal(input.defaultTestModel, 'first');
});

test('a delayed directory lookup cannot offer the previous credential’s models, even when the endpoint is unchanged', async (t) => {
  const f = await fixture(t, { allowModelDirectory: true });
  await fillCreate(f);
  const gate = Promise.withResolvers();
  f.replies.fetchGate = gate.promise;
  let lookup;
  await act(async () => { lookup = modelButton(f, fetchID).props.onClick(); });
  try {
    await f.change(f.control('channel-api-key-input'), keys[1]);
    await f.change(f.control('channel-api-key-input'), keys[0]);
  } finally {
    await act(async () => { gate.resolve(); await lookup; });
  }
  assert.equal(fetchedHeading(f), undefined);
  assert.equal(f.control('channel-model-input').props.list, undefined);
  const { input } = await f.save('CreateChannel');
  checkDraft(input);
});

test('only matching profiles are selectable; switching persona back restores the original ID, not another family’s entry', async (t) => {
  const row = boundChannel(41);
  Object.assign(row.settings.axoEgress.config, { persona: 'claude-code', profileID: 'fixture-codex' });
  const f = await fixture(t, { currentRow: row });
  const profile = () => find(f.view.egress, (node) => node.type === Select && find(node, byID('channel-egress-profile_id')));
  const hasCodex = () => !!find(profile(), (node) => node.type === SelectItem && node.props.value === 'fixture-codex');
  assert.equal(hasCodex(), false);
  assert.match(text(f.control('channel-egress-profile_id')), /fixture-codex/);
  await f.choose('channel-egress-persona', 'codex-cli');
  assert.equal(hasCodex(), true);
  await f.choose('channel-egress-profile_id', 'fixture-codex');
  await f.choose('channel-egress-persona', 'claude-code');
  assert.equal(hasCodex(), false);
  assert.equal(profile().props.value, 'fixture-codex');
  await f.change(f.control('channel-name-input'), 'Keep previous shape');
  const { input } = await f.save('UpdateChannel');
  assert.equal(input.settings?.axoEgress, undefined);
});

test('an account disappearing after a directory refresh is not offered as a saved binding or submitted from a draft', async (t) => {
  const f = await fixture(t, { currentRow: boundChannel(41) });
  await f.choose('channel-egress-account', 42);
  f.replies.options = () => Response.json({ ...directory, accounts: [directory.accounts[0]] });
  await f.reload();
  const unavailable = options(f.control('channel-egress-account')).find((item) => item.props.value === 42);
  assert.ok(unavailable.props.disabled);
  assert.equal(text(unavailable), i18n.t('channels.fixedExit.removedOption'));
  await f.blocked();
  await f.choose('channel-egress-account', 41);
  assert.equal(f.fixed().props.value, north.url);
});

test('manual credential edits detach the proxy preset and reselecting restores that exact preset', async (t) => {
  const f = await fixture(t);
  await fillCreate(f);
  await fillOrdinaryProxy(f);
  f.replies.presets = [{ ...north, username: 'fixture', password: 'fixture-password' }];
  const picker = () => find(f.view.dialog, (node) => node.type === Select && find(node, byID('channel-proxy-preset')));
  const field = (key) => find(f.view.dialog, (node) => node.props.placeholder === i18n.t(`channels.dialogs.proxy.fields.${key}.placeholder`));
  await act(async () => picker().props.onOpenChange(true));
  assert.equal(picker().props.value, '');
  const select = () => act(async () => picker().props.onValueChange(north.url));
  await select();
  assert.equal(picker().props.value, north.url);
  await f.change(field('password'), 'custom');
  assert.equal(picker().props.value, '');
  assert.equal(field('password').props.value, 'custom');
  await select();
  assert.equal(field('password').props.value, 'fixture-password');
  await f.change(field('url'), south.url);
  assert.equal(picker().props.value, '');
  const { input } = await f.save('CreateChannel');
  assert.deepEqual(input.settings.proxy, { type: 'url', url: south.url });
});

const changeExit = 'channel-bound-exit-change', pickExit = 'channel-bound-exit-preset', confirmExit = 'channel-bound-exit-confirm';
const exclusiveDirectory = (count = 1) => ({ ...directory, accounts: [{ ...directory.accounts[0], bindingCount: count, channelIDs: [19] }] });
async function selectOtherExit(f, url = south.url) {
  const open = f.control(changeExit);
  assert.equal(open.props.type, 'button');
  await act(async () => open.props.onClick());
  await f.choose(pickExit, url);
  const confirm = f.control(confirmExit);
  assert.equal(confirm.props.type, 'button'); assert.ok(!confirm.props.disabled);
  return confirm.props.onClick;
}

test('one exclusive account, two credentials: only separate confirmation writes, once, and the readback drives the form', async (t) => {
  const data = exclusiveDirectory(2), row = boundChannel(41, 41);
  const f = await fixture(t, { currentRow: row, exitDirectory: data });
  const a = data.accounts[0], before = a.revision;
  await f.change(f.control('channel-name-input'), 'Unsaved channel name');
  const abandoned = await selectOtherExit(f);
  const impact = text(find(f.view.bound, (n) => n.type === 'legend'));
  assert.ok(impact.includes(a.name) && impact.includes('2'));
  await act(async () => f.control('channel-bound-exit-cancel').props.onClick());
  await act(abandoned); assert.deepEqual(f.writes, []);
  const confirm = await selectOtherExit(f);
  assert.equal(f.fixed().props.value, north.url);
  f.replies.put = () => {
    a.exitURL = south.url; a.revision = 'next-opaque-revision';
    return new Response(null, { status: 204 });
  };
  const reads = f.reads.length;
  await act(async () => { await Promise.all([confirm(), confirm()]); });
  assert.deepEqual(f.writes, [{ operationName: 'bound-exit', variables: { channelID: 19, expectedRevision: before, presetURL: south.url, confirmed: true } }]);
  assert.equal(f.reads.length, reads + 1); assert.equal(f.fixed().props.value, south.url);
  assert.deepEqual(f.closed, []); assert.equal(f.control('channel-name-input').props.value, 'Unsaved channel name');
  await selectOtherExit(f, north.url);
  const { input } = await f.save('UpdateChannel');
  assert.equal(input.name, 'Unsaved channel name'); assert.ok(!input.settings?.axoEgress && !input.credentials);
});

test('409 retires the reviewed revision even after a successful reread; only a new explicit choice may use a fresh revision', async (t) => {
  const data = exclusiveDirectory();
  const f = await fixture(t, { currentRow: boundChannel(41), exitDirectory: data });
  const stale = await selectOtherExit(f), reads = f.reads.length;
  f.replies.put = () => Response.json({ error: 'private fixture detail' }, { status: 409 });
  await act(stale);
  assert.equal(f.reads.length, reads + 1); assert.equal(f.fixed().props.value, north.url);
  assert.ok(find(f.view.bound, (n) => n.props.role === 'alert')); assert.ok(!text(f.view.bound).includes('private fixture detail'));
  assert.ok(!f.control(changeExit)); await f.reload(); assert.ok(!f.control(changeExit));
  data.accounts[0].revision = 'different-revision'; await f.reload();
  assert.ok(f.control(changeExit)); assert.ok(!f.control(confirmExit));
  await act(stale); assert.equal(f.writes.length, 1); assert.deepEqual(f.closed, []);
});

test('rebind, policy changes, shared accounts, offline and lost ownership revoke the separate draft', async (t) => {
  const data = exclusiveDirectory();
  data.accounts.push({ ...directory.accounts[1], channelIDs: [], bindingCount: 0 });
  const f = await fixture(t, { currentRow: boundChannel(41), exitDirectory: data });
  const stale = await selectOtherExit(f);
  await f.choose('channel-egress-account', 42); assert.ok(!f.control(changeExit)); await act(stale);
  await f.choose('channel-egress-account', 41); assert.ok(!f.control(confirmExit));
  await f.strict(false); assert.ok(!f.control(changeExit)); await f.strict(true);
  data.accounts[0].channelIDs.push(31); await f.reload(); assert.ok(!f.control(changeExit)); assert.match(f.feedback(), /shared/i);
  data.accounts[0].channelIDs.pop(); await f.reload();
  const offline = await selectOtherExit(f);
  const wasOnline = onlineManager.isOnline();
  try {
    await act(async () => onlineManager.setOnline(false)); await act(offline);
  } finally { await act(async () => onlineManager.setOnline(wasOnline)); }
  assert.ok(!f.control(confirmExit));
  const oldOwner = await selectOtherExit(f);
  await f.signIn(writer); assert.ok(!f.control(changeExit)); await act(oldOwner);
  assert.deepEqual(f.writes, []);
});

test('unexpected success status and unverified 204 never claim a confirmed change or discard the channel draft', async (t) => {
  const data = exclusiveDirectory();
  const f = await fixture(t, { currentRow: boundChannel(41), exitDirectory: data });
  await f.change(f.control('channel-name-input'), 'Not saved yet');
  f.replies.put = () => Response.json({ message: 'private-fixture-error' });
  await act(await selectOtherExit(f));
  assert.ok(find(f.view.bound, (n) => n.props.role === 'alert')); assert.ok(!text(f.view.bound).includes('private-fixture-error'));
  f.replies.put = () => new Response(null, { status: 204 });
  f.replies.options = () => Response.json({ error: 'private read failed' }, { status: 503 });
  await act(await selectOtherExit(f));
  assert.ok(find(f.view.bound, (n) => n.props.role === 'alert')); assert.ok(!f.control(changeExit));
  assert.equal(f.control('channel-name-input').props.value, 'Not saved yet'); assert.deepEqual(f.closed, []);
  assert.deepEqual(f.writes.map((w) => w.operationName), ['bound-exit', 'bound-exit']);
});
