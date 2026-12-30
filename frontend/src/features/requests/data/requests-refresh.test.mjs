import assert from 'node:assert/strict';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider, QueryObserver, defaultScheduler, notifyManager } from '@tanstack/react-query';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

test('leaving a slow request list aborts the HTTP read; another project can refresh independently', async (t) => {
  const vite = await createServer({
    configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' }, optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null }, appType: 'custom',
  });
  t.after(() => vite.close());
  await t.test('only a matching processing row shows a live wait; stale and unknown stages cannot mask a final status', async () => {
    const { requestDisplayStatus } = await vite.ssrLoadModule('/src/features/requests/components/requests-columns.tsx');
    const row = { id: 'gid://axonhub/Request/40924', status: 'processing' };
    const waits = { 40924: 'recovering' };
    assert.equal(requestDisplayStatus(row, waits), 'recovering');
    assert.equal(requestDisplayStatus({ ...row, id: 'gid://axonhub/Request/40931' }, waits), 'processing');
    assert.equal(requestDisplayStatus({ ...row, status: 'failed' }, waits), 'failed');
    assert.equal(requestDisplayStatus(row, { 40924: 'unknown' }), 'processing');
    assert.equal(requestDisplayStatus(row), 'processing');
  });
  const { useRequests } = await vite.ssrLoadModule('/src/features/requests/data/requests.ts');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  t.after(() => client.clear());
  const i18n = createInstance();
  await i18n.init({ lng: 'en', resources: {} });
  await t.test('a processing request stays behind newer rows on refresh and completion, even across digit widths', async () => {
    const { RequestsTable } = await vite.ssrLoadModule('/src/features/requests/components/requests-table.tsx');
    const { TooltipProvider } = await vite.ssrLoadModule('/src/components/ui/tooltip.tsx');
    const { createMemoryHistory, createRootRoute, createRoute, createRouter, RouterContextProvider } = await import('@tanstack/react-router');
    const root = createRootRoute();
    const router = createRouter({
      history: createMemoryHistory({ initialEntries: ['/project/requests'] }),
      routeTree: root.addChildren([createRoute({ getParentRoute: () => root, path: '/project/requests' })]),
    });
    await router.load();
    const row = (id, status) => ({ id: `gid://axonhub/Request/${id}`, status, modelID: 'model', source: 'api', createdAt: new Date(0) });
    function render(data) {
      const table = createElement(RequestsTable, {
        data, pageSize: 3, showRefresh: true, statusFilter: [], channelFilter: [], sourceFilter: ['api'], apiKeyFilter: [],
        modelIDFilter: '', columnVisibility: { status: false, source: false }, waitingRequests: { 99: 'recovering' },
      });
      const html = renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(I18nextProvider, { i18n },
        createElement(RouterContextProvider, { router }, createElement(TooltipProvider, null, table)))));
      assert.match(html, /aria-sort="descending"[^]*?common.columns.id/);
      return [...html.matchAll(/#(\d+)<\/button>/g)].map((m) => Number(m[1]));
    }
    const slow = row(99, 'processing');
    const latest = row(100, 'completed');
    assert.deepEqual(render([latest, slow, row(98, 'failed')]), [100, 99, 98]);
    for (const status of ['processing', 'completed']) {
      assert.deepEqual(render([row(101, 'completed'), latest, { ...slow, status }]), [101, 100, 99]);
    }
  });
  const prior = 'gid://axonhub/Project/1', next = 'gid://axonhub/Project/2';
  function options(projectId) {
    function Probe() { useRequests({ first: 50 }, { projectId, enabled: false }); return null; }
    renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(I18nextProvider, { i18n }, createElement(Probe))));
    const query = client.getQueryCache().findAll({ queryKey: ['requests'] }).find(q => q.queryKey.includes(projectId));
    return { ...query.options, enabled: true };
  }
  const pending = [], calls = [];
  t.mock.method(globalThis, 'fetch', (_url, init) => {
    const project = init.headers['X-Project-ID'];
    calls.push(project);
    if (project === prior) return new Promise((resolve, reject) => {
      pending.push(init.signal);
      init.signal?.addEventListener('abort', () => reject(new DOMException('left page', 'AbortError')), { once: true });
    });
    return Promise.resolve(Response.json({ data: { requests: { edges: [], pageInfo: { hasNextPage: false, hasPreviousPage: false }, totalCount: 0 } } }));
  });
  const old = new QueryObserver(client, options(prior));
  const leave = old.subscribe(() => {});
  try {
    assert.equal(pending.length, 1);
    assert.equal(pending[0]?.aborted, false);
    leave();
    assert.equal(pending[0].aborted, true);
    const page = await client.fetchQuery(options(next));
    assert.equal(page.totalCount, 0);
    assert.deepEqual(calls, [prior, next]);
    assert.equal(old.getCurrentResult().data, undefined);
  } finally { leave(); }
});

test('a mounted detail refreshes finished attempts and usage without polling heavy bodies on every update', async (t) => {
  const server = await createServer({
    configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    ssr: { noExternal: [/^@lobehub\//] },
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' }, optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null }, appType: 'custom',
  });
  t.after(() => server.close());
  const { RequestDetailContent } = await server.ssrLoadModule('/src/features/requests/components/request-detail-content.tsx');
  const i18n = createInstance();
  await i18n.init({ lng: 'en', resources: {} });
  const projectId = 'gid://axonhub/Project/1';
  const requestId = 'gid://axonhub/Request/5';
  const request = { id: requestId, source: 'api', status: 'processing', stream: true, modelID: 'fixture', createdAt: 1, updatedAt: 2 };
  const attempt = { id: 'attempt', modelID: 'fixture', createdAt: 1, updatedAt: 2, requestBody: {}, responseBody: null, responseChunks: null, errorMessage: null };
  const pageInfo = { hasNextPage: false, hasPreviousPage: false };
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false, gcTime: Infinity } } });
  client.setQueryData(['me'], { id: 'reader', scopes: [], projects: [] });
  client.setQueryData(['generalSettings'], {});
  const deferred = new Map();
  const document = new EventTarget();
  const window = Object.assign(new EventTarget(), { document, HTMLIFrameElement: class {},
    setTimeout: (fn, ms) => { deferred.set(fn, ms); return fn; }, clearTimeout: (fn) => deferred.delete(fn),
  });
  document.defaultView = window;
  const originals = Object.getOwnPropertyDescriptors(globalThis);
  for (const [key, value] of Object.entries({ window, IS_REACT_ACT_ENVIRONMENT: true })) {
    Object.defineProperty(globalThis, key, { configurable: true, value });
  }
  notifyManager.setScheduler(queueMicrotask);
  const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  t.after(async () => {
    await act(async () => root.unmount());
    client.clear();
    notifyManager.setScheduler(defaultScheduler);
    for (const key of ['window', 'IS_REACT_ACT_ENVIRONMENT']) {
      if (originals[key]) Object.defineProperty(globalThis, key, originals[key]); else delete globalThis[key];
    }
  });
  let attempts = 0, usage = 0;
  t.mock.method(globalThis, 'fetch', async (_url, init) => {
    assert.equal(init.headers['X-Project-ID'], projectId);
    const { operationName } = JSON.parse(init.body);
    if (operationName === 'GetRequestDetail') return Response.json({ data: { node: request } });
    if (operationName === 'GetRequestExecutions') {
      const status = ++attempts < 3 ? 'processing' : 'canceled';
      const executions = { edges: [{ node: { ...attempt, status }, cursor: '1' }], pageInfo, totalCount: 1 };
      return Response.json({ data: { node: { executions } } });
    }
    assert.equal(operationName, 'GetUsageLogs');
    usage++;
    return Response.json({ data: { usageLogs: { edges: [], pageInfo, totalCount: 0 } } });
  });
  function Probe() {
    RequestDetailContent({ requestId, projectId });
    return null;
  }
  await act(async () => root.render(createElement(QueryClientProvider, { client },
    createElement(I18nextProvider, { i18n }, createElement(Probe)))));
  const update = (status) => act(async () => {
    client.setQueriesData({ queryKey: ['request', requestId] }, { ...request, status, updatedAt: 3 });
  });
  await update('processing');
  assert.deepEqual([attempts, usage], [1, 0]);
  await update('canceled');
  assert.deepEqual([attempts, usage], [2, 1]);
  assert.equal(deferred.size, 1);
  const [finish] = deferred.keys();
  deferred.delete(finish);
  await act(async () => finish());
  const result = client.getQueriesData({ queryKey: ['request-executions'] })[0][1];
  assert.equal(result.pages[0].edges[0].node.status, 'canceled');
  assert.equal(deferred.size, 0, 'no polling after all attempts settle');
  assert.equal(usage, 2);
});
