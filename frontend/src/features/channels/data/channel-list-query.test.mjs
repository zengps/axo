import assert from 'node:assert/strict';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createServer } from 'vite';

test('changing the secondary order on page two requests page one, under a distinct query key, and survives remount', async (t) => {
  const vite = await createServer({
    configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' }, optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null }, appType: 'custom',
  });
  t.after(() => vite.close());
  const { useQueryChannels } = await vite.ssrLoadModule('/src/features/channels/data/channels.ts');
  const { useChannelListSorting } = await vite.ssrLoadModule('/src/features/channels/utils/channel-list-sorting.ts');
  const storage = new Map([['channels-table-sorting', JSON.stringify([{ id: 'orderingWeight', desc: true }])]]);
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
  Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: {
    getItem: (key) => storage.get(key) ?? null,
    setItem: (key, value) => storage.set(key, value),
  } });
  t.after(() => descriptor ? Object.defineProperty(globalThis, 'localStorage', descriptor) : delete globalThis.localStorage);
  const calls = [];
  t.mock.method(globalThis, 'fetch', async (_url, init) => {
    calls.push(JSON.parse(init.body).variables.input);
    return Response.json({ data: { queryChannels: { edges: [], totalCount: 0, pageInfo: { hasNextPage: false, hasPreviousPage: false } } } });
  });
  const cache = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity, staleTime: Infinity } } });
  t.after(() => cache.clear());
  // The router still holds its old endCursor during the change. Capture what the
  // two real hooks pass to React Query, without a browser or a running backend.
  function mount(after, select) {
    let state;
    function Probe() {
      state = useChannelListSorting({ pageSize: 2, paginationArgs: { first: 2, after }, endCursor: after, cursorHistory: [],
        setCursors() {}, resetCursor() {} });
      useQueryChannels(state.queryArgs);
      if (select && select !== state.secondarySort.value) state.secondarySort.onValueChange(select);
      return null;
    }
    renderToStaticMarkup(createElement(QueryClientProvider, { client: cache }, createElement(Probe)));
    return state.queryArgs;
  }
  async function requestNewPage(after, select) {
    const previous = new Set(cache.getQueryCache().getAll());
    mount(after, select);
    const added = cache.getQueryCache().getAll().filter((entry) => !previous.has(entry));
    assert.equal(added.length, 1, 'each page/order combination needs its own cache entry');
    await cache.fetchQuery(added[0].options);
  }
  const weight = { field: 'ORDERING_WEIGHT', direction: 'DESC' };
  const byName = { first: 2, orderBy: weight, secondaryOrderBy: { field: 'NAME', direction: 'ASC' } };
  const byTime = { first: 2, orderBy: weight, secondaryOrderBy: { field: 'CREATED_AT', direction: 'ASC' } };
  await requestNewPage();
  await requestNewPage('previous-order-end');
  await requestNewPage('previous-order-end', 'CREATED_AT_ASC');
  assert.deepEqual(calls, [byName, { ...byName, after: 'previous-order-end' }, byTime]);
  const restored = mount();
  assert.deepEqual(restored.orderBy, weight);
  assert.deepEqual(restored.secondaryOrderBy, byTime.secondaryOrderBy);
});
