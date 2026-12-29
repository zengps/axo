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
  const { useRequests, fetchOlderLiveRequests } = await vite.ssrLoadModule('/src/features/requests/data/requests.ts');
  await t.test('a long bench turn survives 42 newer requests without escaping source, project or table filters', async (sub) => {
    const gid = (id) => `gid://axonhub/Request/${id}`;
    const projectId = 'gid://axonhub/Project/1';
    const where = { channelIDIn: ['gid://axonhub/Channel/87'], modelIDContainsFold: 'astra', createdAtGTE: '2026-12-27T00:00:00Z' };
    const options = {
      activity: { benchRequestIDs: [83466, 83490], apiRequestIDs: [83508] }, oldest: { id: gid(83489) },
      projectId, permissions: {}, includeUserAgent: false, signal: sub.signal,
    };
    let reads = 0;
    sub.mock.method(globalThis, 'fetch', (_url, init) => {
      const { variables } = JSON.parse(init.body);
      reads++;
      assert.equal(init.headers['X-Project-ID'], projectId);
      assert.deepEqual(variables.where, {
        ...where, ...(reads === 2 && { sourceIn: ['test', 'playground'] }), projectID: projectId, status: 'processing', idIn: [gid(83466)],
      });
      const node = { id: gid(83466), status: 'processing', modelID: 'gpt-6.3-astra', source: 'test', stream: true, createdAt: 1, updatedAt: 2 };
      const pageInfo = { hasNextPage: false, hasPreviousPage: false };
      return Promise.resolve(Response.json({ data: { requests: { edges: [{ node, cursor: 'old' }], totalCount: 1, pageInfo } } }));
    });
    for (const filter of [where, { ...where, sourceIn: ['test', 'playground'] }]) {
      const rows = await fetchOlderLiveRequests({ ...options, where: filter });
      assert.deepEqual(rows.map((row) => [row.id, row.source, row.status]), [[gid(83466), 'test', 'processing']]);
    }
    for (const filter of [{ sourceIn: ['api'] }, { sourceIn: ['monitor'] }, { statusIn: ['completed'] }]) {
      assert.deepEqual(await fetchOlderLiveRequests({ ...options, where: filter }), []);
    }
    assert.deepEqual(await fetchOlderLiveRequests({ ...options, where, activity: {} }), []);
    assert.equal(reads, 2);
  });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  t.after(() => client.clear());
  const i18n = createInstance();
  await i18n.init({ lng: 'en', resources: {} });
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
