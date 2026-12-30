import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider, QueryObserver } from '@tanstack/react-query';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

let server;
let createColumns;
let ChannelCellDataContext;
let useQueryChannels, snapshotStatus;
let i18n;

before(async () => {
  server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    // The provider and persona columns use the default (Mono) SVGs. Resolve just
    // those real components, not the icon barrel's avatars, UI and emoji data.
    ssr: { noExternal: ['@lobehub/icons'] },
    plugins: [{
      name: 'channel-test-provider-icon-leaves',
      transform(code) {
        if (!code.includes('@lobehub/icons')) return;
        const icons = this.parse(code).body.find((node) => node.type === 'ImportDeclaration' && node.source.value === '@lobehub/icons');
        if (!icons) return;
        const leaves = icons.specifiers.map(({ imported, local }) =>
          `import ${local.name} from '@lobehub/icons/es/${imported.name}/components/Mono.js';`
        );
        return { code: code.slice(0, icons.start) + leaves.join('\n') + code.slice(icons.end), map: null };
      },
    }],
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  ({ createColumns, ChannelCellDataContext } = await server.ssrLoadModule('/src/features/channels/components/channels-columns.tsx'));
  ({ useQueryChannels } = await server.ssrLoadModule('/src/features/channels/data/channels.ts'));
  ({ snapshotStatus } = await server.ssrLoadModule('/src/features/channels/hooks/use-snapshot-status.ts'));
  i18n = createInstance();
  const resources = {};
  for (const language of ['en', 'zh-CN']) {
    resources[language] = {
      translation: JSON.parse(readFileSync(new URL(`../../../locales/${language}/channels.json`, import.meta.url), 'utf8')),
    };
  }
  await i18n.init({ lng: 'en', keySeparator: false, resources });
});

after(() => server?.close());

const channelID = 'gid://axonhub/Channel/1';
const cellData = {
  probes: new Map([[channelID, [
    { timestamp: 1700000000, totalRequestCount: 4, successRequestCount: 4 },
    { timestamp: 1700000060, totalRequestCount: 0, successRequestCount: 0 },
  ]]]),
  monitorHealth: { 1: { model: 'example', probed_at: 1700000070000, latency_ms: 25, ok: false } },
};

const render = (stats, snapshotStatus = 'fresh') => {
  const healthColumn = createColumns((key, options) => i18n.t(key, options)).find((column) => column.id === 'health');
  const original = { id: channelID };
  if (stats !== undefined) original.liveLimiterStats = stats;
  const element = createElement(healthColumn.cell, { row: { original } });
  const html = renderToStaticMarkup(createElement(I18nextProvider, { i18n },
    createElement(ChannelCellDataContext.Provider, { value: { ...cellData, limiterSnapshotStatus: snapshotStatus } }, element)));

  // The same two history buckets and monitor marker must survive every live state.
  assert.match(html, /<div\b[^>]*\bbg-green-500\b/, 'successful historical bucket');
  assert.match(html, /<div\b[^>]*\bbg-gray-200\b/, 'empty historical bucket');
  assert.match(html, /aria-label="Failed"[^>]*data-health-source="monitor"/, 'last monitor result');
  return html;
};

test('configured limiter shows calling, idle and full/queued badges beside history', () => {
  const active = render({ inFlight: 1, waiting: 0, capacity: 3, queueSize: 2 });
  assert.match(active, /data-testid="channel-limiter" data-status="active"/);
  assert.match(active, />Calling 1\/3</);
  assert.match(active, /data-state="active"/);
  assert.doesNotMatch(active, /Waiting/);

  const idle = render({ inFlight: 0, waiting: 0, capacity: 3, queueSize: 2 });
  assert.match(idle, /data-testid="channel-limiter" data-status="idle"/);
  assert.match(idle, />Idle 0\/3</);
  assert.doesNotMatch(idle, /Calling/);

  const fullAndQueued = render({ inFlight: 3, waiting: 2, capacity: 3, queueSize: 2 });
  assert.match(fullAndQueued, /data-testid="channel-limiter" data-status="full"/);
  assert.match(fullAndQueued, /data-queue-state="full"/);
  assert.match(fullAndQueued, />Calling 3\/3 \(full\)</);
  assert.match(fullAndQueued, />Waiting 2\/2</);
  assert.match(fullAndQueued, /data-testid="channel-limiter-queue" data-state="full"/);
});

test('active attempts without a configured limit show the count, not a capacity or queue', () => {
  const active = render({ inFlight: 2, waiting: 0, capacity: 0, queueSize: 0 });
  assert.match(active, /data-testid="channel-limiter" data-status="active"/);
  assert.match(active, />Calling 2</);
  assert.doesNotMatch(active, /Idle|Waiting|\/0|data-testid="channel-limiter-queue"/);
});

test('missing, null and idle zero-capacity snapshots leave only the historical strip', () => {
  for (const stats of [undefined, null, { inFlight: 0, waiting: 0, capacity: 0, queueSize: 0 }]) {
    assert.doesNotMatch(render(stats), /data-testid="channel-limiter|Calling|Idle|Waiting/);
  }
});

test('old or failed samples are labelled, and previous or denied rows never show their counts', () => {
  const stats = { inFlight: 3, waiting: 2, capacity: 3, queueSize: 2 };
  for (const [status, text] of [['aged', 'Snapshot is over 15s old'], ['failed', 'Refresh failed']]) {
    const html = render(stats, status);
    assert.match(html, /Calling 3\/3/);
    assert.ok(html.includes(text));
  }
  for (const status of ['previous', 'denied', 'loading', 'unavailable']) {
    const html = render(stats, status);
    assert.doesNotMatch(html, /Calling|Idle|Waiting|data-testid="channel-limiter"/);
  }
  assert.doesNotMatch(render(stats), /Snapshot is over|Refresh failed|Previous rows/);
});

test('a pending same-list poll does not flash a healthy sample or extend its lifetime', () => {
  const dataUpdatedAt = 20_000;
  const stats = { capacity: 3, inFlight: 2, waiting: 0, queueSize: 0 };
  const result = { data: {}, dataUpdatedAt };
  const pending = { ...result, isFetching: true };
  const settled = render(stats, snapshotStatus(result, dataUpdatedAt));
  assert.match(settled, />Calling 2\/3</);
  assert.equal(render(stats, snapshotStatus(pending, dataUpdatedAt + 14_999)), settled);
  assert.match(render(stats, snapshotStatus(pending, dataUpdatedAt + 15_000)), /Snapshot is over 15s old/);
  for (const status of [401, 403]) {
    assert.doesNotMatch(render(stats, snapshotStatus({ ...pending, error: { status } }, dataUpdatedAt + 16_000)), /Calling|Idle|Waiting/);
  }
});

test('actual list query retains previous rows during a filter change but never passes their counts off as current', async (t) => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  t.after(() => client.clear());
  const row = (inFlight) => ({ id: channelID, type: 'openai', name: 'Example', createdAt: '', updatedAt: '', baseURL: '',
    defaultTestModel: 'gpt', status: 'enabled', liveLimiterStats: { inFlight, capacity: 3, waiting: 0, queueSize: 0 } });
  const page = (inFlight) => Response.json({ data: { queryChannels: { edges: [{ node: row(inFlight), cursor: 'one' }],
    totalCount: 1, pageInfo: { hasNextPage: false, hasPreviousPage: false } } } });
  let reply = () => page(3), release;
  t.mock.method(globalThis, 'fetch', (_url, init) => reply(JSON.parse(init.body).variables.input));
  function options(model) {
    function Probe() { useQueryChannels({ first: 1, model }); return null; }
    renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(Probe)));
    return client.getQueryCache().getAll().find((query) => query.queryKey[2].model === model).options;
  }
  const observer = new QueryObserver(client, options('gpt'));
  const unsubscribe = observer.subscribe(() => {});
  t.after(unsubscribe);
  const cell = () => { const result = observer.getCurrentResult(); return render(result.data?.edges[0].node.liveLimiterStats, snapshotStatus(result, Date.now())); };
  await observer.refetch();
  assert.match(cell(), /Calling 3\/3/);
  const next = options('kk');
  reply = (input) => { assert.equal(input.model, 'kk'); return new Promise((resolve) => { release = resolve; }); };
  observer.setOptions(next);
  const fetching = observer.refetch();
  assert.equal(observer.getCurrentResult().isPlaceholderData, true);
  assert.match(cell(), /Previous rows/);
  assert.doesNotMatch(cell(), /Calling 3\/3|Idle/);
  release(page(0));
  await fetching;
  assert.match(cell(), /Idle 0\/3/);
  const lastGood = cell();
  const refresh = observer.refetch();
  assert.equal(observer.getCurrentResult().isFetching, true);
  assert.equal(cell(), lastGood, 'same counts, history and accessible label while the poll is in flight');
  release(Response.json({}, { status: 503 }));
  await refresh;
  assert.match(cell(), /Refresh failed/);
  reply = () => page(2);
  await observer.refetch();
  assert.match(cell(), /Calling 2\/3/);
  assert.doesNotMatch(cell(), /Previous rows|Refresh failed|Idle/);
  reply = () => Response.json({ errors: [{ message: 'permission denied' }] }, { status: 403 });
  await observer.refetch();
  assert.match(cell(), /Access denied/);
  assert.doesNotMatch(cell(), /Calling|Idle|Waiting/);
});
