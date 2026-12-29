import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { QueryClient, QueryClientProvider, QueryObserver } from '@tanstack/react-query';
import { createServer } from 'vite';

let server, report, hook, GraphQLRequestError, i18n;
before(async () => {
  server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  ({ ChannelModelAssociationReport: report } = await server.ssrLoadModule('/src/features/channels/components/channel-model-association-dialog.tsx'));
  ({ useChannelModelAssociationCheck: hook } = await server.ssrLoadModule('/src/features/channels/data/model-associations.ts'));
  ({ GraphQLRequestError } = await server.ssrLoadModule('/src/gql/graphql.ts'));
  i18n = createInstance();
  const resources = {};
  for (const language of ['en', 'zh-CN']) {
    resources[language] = { translation: Object.assign({}, ...['base', 'channels'].map((name) =>
      JSON.parse(readFileSync(new URL(`../../../locales/${language}/${name}.json`, import.meta.url), 'utf8')))) };
  }
  await i18n.init({ lng: 'en', keySeparator: false, resources });
});
after(() => server?.close());

const entry = (requestModel, source = 'direct', actualModel = requestModel) => ({ requestModel, source, actualModel });
const row = (id, name, entries, overrides = {}) => ({
  channel: { id, name, type: 'openai', status: 'enabled', allModelEntries: entries, settings: null, ...overrides },
  models: entries.map(({ requestModel }) => requestModel),
});
const snapshot = () => ({
  queryUnassociatedChannels: [
    row('b', 'Beta disabled', [entry('raw')], { status: 'disabled' }),
    row('a', 'Alpha real channel', [entry('raw'), entry('Alias/Case', 'mapping', 'UPSTREAM/X'), entry('configured'), entry('excluded')],
      { settings: { hideOriginalModels: false, hideMappedModels: true, lowercaseModelId: false, axoExcludedRoutingGroups: ['excluded'] } }),
  ],
  models: { edges: [{ node: { modelID: 'configured' } }] },
  systemModelSettings: { fallbackToChannelsOnModelNotFound: true, queryAllChannelModels: false, modelBlacklistRegex: '', hideUnroutableModelsInList: false },
});
const defaults = () => ({ snapshot: snapshot(), loading: false, refreshing: false, error: null, canRead: true, canReadSettings: true,
  search: '', onSearchChange() {}, onRefresh() {} });
const render = (props = {}) => renderToStaticMarkup(createElement(I18nextProvider, { i18n }, createElement(report, { ...defaults(), ...props })));
const text = (html) => html.replace(/<[^>]*>/g, '');

// Tests use the real React report and the hook's actual QueryObserver/network boundary, not source matching.
test('report groups exact server entries, distinguishes call evidence, and never marks uncovered aliases as failed health', () => {
  const html = render();
  assert.match(text(html), /2 channels · 5 channel–model pairs/);
  assert.match(html, /Alpha real channel/);
  assert.match(html, /Beta disabled/);
  assert.ok(html.indexOf('Alpha real channel') < html.indexOf('Beta disabled'));
  assert.match(html, /Native model ID/);
  assert.match(html, /Channel alias/);
  assert.match(html, /UPSTREAM\/X/);
  assert.match(html, /Only Show Aliases/);
  assert.match(html, /Current policy permits channel fallback/);
  assert.match(html, /enabled model configuration has this exact ID/);
  assert.match(html, /excluded from the routing group/);
  assert.match(html, /channel is disabled/);
  assert.match(html, /not a verified call result/i);
  assert.doesNotMatch(html, /role="alert"/);
  assert.match(html, /href="\/models"[^>]*target="_blank"/);
  assert.equal((html.match(/data-testid="association-channel"/g) ?? []).length, 2);
  assert.match(html, /<details[^>]*open=""/);
});

test('search preserves global totals and filters by channel, request ID or exact upstream target without normalizing copied IDs', () => {
  const byChannel = text(render({ search: '  ALPHA  ' }));
  assert.match(byChannel, /2 channels · 5 channel–model pairs/);
  assert.match(byChannel, /Showing 1 channels · 4 pairs/);
  assert.doesNotMatch(byChannel, /Beta disabled/);
  assert.match(byChannel, /Alias\/Case/);
  const byUpstream = render({ search: 'upstream/x' });
  assert.match(text(byUpstream), /Showing 1 channels · 1 pairs/);
  assert.match(render({ search: 'alias/case' }), /Alias\/Case/);
  const noResults = render({ search: 'does-not-exist' });
  assert.match(noResults, /No channel or model matches/);
  assert.doesNotMatch(noResults, /No uncovered channel/);
});

test('empty, loading, refresh failure and forbidden are distinct; no stale success leaks through failure', () => {
  const empty = render({ snapshot: { ...snapshot(), queryUnassociatedChannels: [] } });
  assert.match(empty, /No uncovered channel–model pairs/);
  assert.match(empty, /not a health test/);
  const pending = render({ snapshot: undefined, loading: true, refreshing: true });
  assert.match(pending, /role="status"/);
  assert.match(pending, /Reading configuration/);
  assert.doesNotMatch(pending, /No uncovered|Alpha real channel/);
  const failed = render({ error: new Error('settings decode failed') });
  assert.match(failed, /role="alert"/);
  assert.match(failed, /settings decode failed/);
  assert.doesNotMatch(failed, /Alpha real channel|No uncovered/);
  const forbidden = render({ error: new GraphQLRequestError('Forbidden', { status: 403 }) });
  assert.match(forbidden, /System-level read_channels permission/);
  assert.doesNotMatch(forbidden, /Alpha real channel|No uncovered/);
  const denied = render({ canRead: false });
  assert.match(denied, /System-level read_channels permission/);
  assert.doesNotMatch(denied, /Alpha real channel|href="\/models"/);
  assert.match(render({ refreshing: true, search: 'Alias/Case' }), /value="Alias\/Case"/);
});

test('fallback off and settings permission unknown never claim a native or alias route works', async () => {
  const off = snapshot();
  off.systemModelSettings.fallbackToChannelsOnModelNotFound = false;
  const offMarkup = render({ snapshot: off });
  assert.match(offMarkup, /current policy disables channel fallback/);
  assert.doesNotMatch(offMarkup, /Current policy permits channel fallback/);
  const unknown = snapshot();
  delete unknown.systemModelSettings;
  const unknownMarkup = render({ snapshot: unknown, canReadSettings: false });
  assert.match(unknownMarkup, /No system-level read_settings permission/);
  assert.match(unknownMarkup, /Fallback policy is unknown/);
  assert.doesNotMatch(unknownMarkup, /Current policy permits channel fallback|current policy disables channel fallback/);
  await i18n.changeLanguage('zh-CN');
  try {
    assert.match(render({ snapshot: unknown, canReadSettings: false }), /回退策略未知/);
    assert.match(render(), /未纳入模型配置/);
    assert.match(render(), /未实测调用/);
  } finally { await i18n.changeLanguage('en'); }
});

function hookFixture(t, { open = true, scopes = ['read_channels'], isOwner = false, projects = [] } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  t.after(() => client.clear());
  client.setQueryData(['me'], { isOwner, scopes, projects });
  let value;
  function Probe() { value = hook(open); return null; }
  renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(Probe)));
  const query = client.getQueryCache().getAll().find(({ queryKey }) => queryKey[0] === 'channelModelAssociationCheck');
  assert.ok(query);
  return { client, query, value };
}

test('real hook is opt-in, system-scoped and manual-refresh only', async (t) => {
  const calls = [];
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    calls.push({ url, init });
    const data = snapshot();
    if (!JSON.parse(init.body).variables.includeSettings) delete data.systemModelSettings;
    return Response.json({ data });
  });
  for (const config of [
    { open: false, scopes: ['read_channels', 'read_settings'] },
    { scopes: ['write_channels'] },
    { scopes: [], projects: [{ projectID: 'p', isOwner: true, scopes: ['read_channels', 'read_settings'] }] },
  ]) {
    const { query, client } = hookFixture(t, config);
    assert.equal(query.options.enabled, false);
    const observer = new QueryObserver(client, query.options);
    const unsubscribe = observer.subscribe(() => {});
    unsubscribe();
  }
  assert.equal(calls.length, 0);
  const active = hookFixture(t);
  assert.equal(active.query.options.enabled, true);
  assert.equal(active.query.options.retry, false);
  assert.equal(active.query.options.refetchOnWindowFocus, false);
  assert.equal(active.query.options.refetchOnReconnect, false);
  const observer = new QueryObserver(active.client, active.query.options);
  const unsubscribe = observer.subscribe(() => {});
  t.after(unsubscribe);
  await observer.refetch();
  assert.equal(calls.length, 1);
  assert.equal(calls[0].url, '/admin/graphql');
  assert.equal(calls[0].init.method, 'POST');
  assert.equal(calls[0].init.headers['X-Project-ID'], undefined);
  const request = JSON.parse(calls[0].init.body);
  assert.equal(request.operationName, 'ChannelModelAssociationCheck');
  assert.equal(request.variables.includeSettings, false);
  assert.equal(observer.getCurrentResult().data.queryUnassociatedChannels[0].channel.name, 'Beta disabled');
  await observer.refetch();
  assert.equal(calls.length, 2);
  const owner = hookFixture(t, { isOwner: true, scopes: [] });
  await owner.client.fetchQuery(owner.query.options);
  assert.equal(JSON.parse(calls[2].init.body).variables.includeSettings, true);
});

test('real hook rejects partial snapshots and surfaces GraphQL permissions rather than returning an empty check', async (t) => {
  let response = Response.json({ data: { queryUnassociatedChannels: [] } });
  t.mock.method(globalThis, 'fetch', async () => response);
  const { query, client } = hookFixture(t);
  await assert.rejects(client.fetchQuery(query.options));
  response = Response.json({ errors: [{ message: 'permission denied', extensions: { code: 'FORBIDDEN' } }], data: null });
  await assert.rejects(client.fetchQuery(query.options), (error) => error.status === 403);
});
