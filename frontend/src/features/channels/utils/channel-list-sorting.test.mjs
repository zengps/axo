import assert from 'node:assert/strict';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { Children, act, createElement, useEffect } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider, defaultScheduler, notifyManager } from '@tanstack/react-query';
import { createServer } from 'vite';

function findControl(node, type) {
  if (node?.type === type) return node;
  for (const child of Children.toArray(node?.props?.children)) {
    const found = findControl(child, type);
    if (found) return found;
  }
}

const order = (field, direction) => ({ field, direction });

test('View selection preserves the header order, resets cursor navigation and survives a remount', async (t) => {
  const server = await createServer({
    configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' }, optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null }, appType: 'custom',
  });
  t.after(() => server.close());
  const { useChannelListSorting } = await server.ssrLoadModule('/src/features/channels/utils/channel-list-sorting.ts');
  const { useQueryChannels } = await server.ssrLoadModule('/src/features/channels/data/channels.ts');
  const { DataTableViewOptions } = await server.ssrLoadModule('/src/features/channels/components/data-table-view-options.tsx');
  const { DropdownMenuRadioGroup } = await server.ssrLoadModule('/src/components/ui/dropdown-menu.tsx');

  const weight = [{ id: 'orderingWeight', desc: true }];
  const stored = new Map([['channels-table-sorting', JSON.stringify(weight)]]);
  const localStorage = { getItem: (k) => stored.get(k) ?? null, setItem: (k, v) => stored.set(k, String(v)) };
  // The probe mounts hooks/effects but renders no host children and needs no browser or app server.
  const document = new EventTarget();
  const window = Object.assign(new EventTarget(), { document, localStorage, HTMLIFrameElement: class {} });
  document.defaultView = window;
  const globals = { window, localStorage, IS_REACT_ACT_ENVIRONMENT: true };
  const originals = Object.getOwnPropertyDescriptors(globalThis);
  for (const [key, value] of Object.entries(globals)) Object.defineProperty(globalThis, key, { configurable: true, value });

  const inputs = [];
  t.mock.method(globalThis, 'fetch', async (_url, init) => {
    const { operationName, variables } = JSON.parse(init.body);
    assert.equal(operationName, 'QueryChannels');
    inputs.push(variables.input);
    return Response.json({ data: { queryChannels: { edges: [], totalCount: 0, pageInfo: { hasNextPage: false, hasPreviousPage: false } } } });
  });
  // Deliver observer notifications inside React's async act, not on a timer
  // after the test has unmounted the root and restored the window globals.
  notifyManager.setScheduler(queueMicrotask);
  t.after(() => notifyManager.setScheduler(defaultScheduler));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
  // Deliberately do NOT change the router snapshot synchronously in resetCursor.
  const resetCursor = t.mock.fn();
  const setCursors = t.mock.fn();
  let after = 'old-order-page-2', model, group;
  function Consumer() {
    model = useChannelListSorting({ pageSize: 30, paginationArgs: { first: 30, after }, startCursor: undefined,
      endCursor: after, cursorHistory: after ? ['earlier'] : [], resetCursor, setCursors });
    useQueryChannels(model.queryArgs);
    const view = DataTableViewOptions({ table: { getAllColumns: () => [] }, secondarySort: model.secondarySort });
    group = findControl(view, DropdownMenuRadioGroup);
    return null;
  }
  let mount = 0;
  const render = () => act(async () => root.render(createElement(QueryClientProvider, { client }, createElement(Consumer, { key: mount }))));
  const values = () => Children.toArray(group.props.children).map((item) => item.props.value);
  const pick = (value) => {
    assert.ok(values().includes(value));
    return act(async () => group.props.onValueChange(value));
  };
  const primary = (sorting) => act(async () => model.onSortingChange(() => sorting));
  try {
    await render();
    assert.deepEqual(values(), ['NAME_ASC', 'NAME_DESC', 'CREATED_AT_ASC', 'CREATED_AT_DESC']);
    assert.equal(group.props.value, 'NAME_ASC');
    assert.deepEqual(inputs.at(-1), { first: 30, after, orderBy: order('ORDERING_WEIGHT', 'DESC'), secondaryOrderBy: order('NAME', 'ASC') });

    await pick('CREATED_AT_ASC');
    const firstPage = { first: 30, orderBy: order('ORDERING_WEIGHT', 'DESC'), secondaryOrderBy: order('CREATED_AT', 'ASC') };
    assert.deepEqual(inputs.slice(1), [firstPage], 'no request pairs the new order with the old URL cursor');
    assert.equal(resetCursor.mock.callCount(), 1);
    assert.deepEqual(model.sorting, weight);
    model.setPageCursors('old-start', 'old-end', 'after');
    assert.equal(setCursors.mock.callCount(), 0);

    after = undefined; // the delayed router reset commits
    await render();
    const cacheSize = client.getQueryCache().getAll().length;
    await pick('CREATED_AT_DESC');
    await pick('NAME_DESC');
    assert.equal(client.getQueryCache().getAll().length, cacheSize + 2, 'field and direction both distinguish first-page snapshots');
    assert.deepEqual(inputs.at(-1), { ...firstPage, secondaryOrderBy: order('NAME', 'DESC') });
    await act(async () => model.setPageCursors('fresh-start', 'fresh-end', 'after'));
    assert.equal(setCursors.mock.callCount(), 1);
    after = 'fresh-end';
    await render();
    assert.equal(inputs.at(-1).after, 'fresh-end');

    await primary([{ id: 'name', desc: false }]);
    assert.equal(resetCursor.mock.callCount(), 2);
    assert.deepEqual(values(), ['CREATED_AT_ASC', 'CREATED_AT_DESC']);
    assert.equal(group.props.value, 'CREATED_AT_DESC');
    assert.deepEqual(inputs.at(-1), { first: 30, orderBy: order('NAME', 'ASC'), secondaryOrderBy: order('CREATED_AT', 'DESC') });
    after = undefined;
    ++mount;
    await render();
    assert.deepEqual(model.sorting, [{ id: 'name', desc: false }]);
    await primary(weight);
    assert.equal(group.props.value, 'NAME_DESC', 'the temporary collision did not overwrite the saved choice');
    await primary([]);
    assert.deepEqual(values(), ['CREATED_AT_ASC', 'CREATED_AT_DESC']);
    assert.deepEqual(inputs.at(-1), { first: 30, orderBy: order('NAME', 'ASC'), secondaryOrderBy: order('CREATED_AT', 'DESC') });

    stored.clear();
    ++mount;
    await render();
    assert.deepEqual(model.sorting, [{ id: 'name', desc: false }]);
    assert.equal(group.props.value, 'CREATED_AT_DESC');

    // Migrate a legacy date-default session without reusing its old page cursor.
    stored.clear();
    stored.set('channels-table-sorting', JSON.stringify([{ id: 'createdAt', desc: true }]));
    after = 'legacy-date-page-2';
    ++mount;
    await render();
    assert.deepEqual(model.queryArgs.orderBy, order('NAME', 'ASC'));
    assert.equal(model.queryArgs.after, undefined);
    after = undefined;
    await primary([{ id: 'createdAt', desc: true }]);
    ++mount;
    await render();
    assert.deepEqual(model.queryArgs.orderBy, order('CREATED_AT', 'DESC'), 'an explicit date order survives later visits');
  } finally {
    await act(async () => root.unmount());
    client.clear();
    for (const key of Object.keys(globals)) {
      if (originals[key]) Object.defineProperty(globalThis, key, originals[key]);
      else delete globalThis[key];
    }
  }
});

test('stale NAME cursor errors recover the first page without changing list preferences or filters', async (t) => {
  const server = await createServer({
    configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' }, optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null }, appType: 'custom',
  });
  t.after(() => server.close());
  const { useChannelListSorting } = await server.ssrLoadModule('/src/features/channels/utils/channel-list-sorting.ts');
  const { useQueryChannels } = await server.ssrLoadModule('/src/features/channels/data/channels.ts');
  const weight = [{ id: 'orderingWeight', desc: true }];
  const preferences = [
    ['channels-table-sorting', JSON.stringify(weight)],
    ['channels-table-secondary-sorting', JSON.stringify('NAME_DESC')],
    ['channels-table-name-default-v1', 'true'],
    ['channels-table-page-size', '35'],
  ];
  const stored = new Map(preferences);
  const localStorage = { getItem: (k) => stored.get(k) ?? null, setItem: (k, v) => stored.set(k, String(v)) };
  const document = new EventTarget();
  const window = Object.assign(new EventTarget(), { document, localStorage, HTMLIFrameElement: class {} });
  document.defaultView = window;
  const globals = { window, localStorage, IS_REACT_ACT_ENVIRONMENT: true };
  const originals = Object.getOwnPropertyDescriptors(globalThis);
  for (const [key, value] of Object.entries(globals)) Object.defineProperty(globalThis, key, { configurable: true, value });
  notifyManager.setScheduler(queueMicrotask);
  t.after(() => {
    notifyManager.setScheduler(defaultScheduler);
    for (const key of Object.keys(globals)) {
      if (originals[key]) Object.defineProperty(globalThis, key, originals[key]);
      else delete globalThis[key];
    }
  });
  const stale = 'STALE_CHANNEL_NAME_CURSOR';
  const filters = { where: { statusIn: ['enabled'], nameContainsFold: 'Any' }, hasTag: 'pinned', model: 'Gemini' };
  for (const scenario of [
    { name: 'current cursor', cursor: 'current-name-cursor' },
    { name: 'unrelated GraphQL error', cursor: 'invalid-cursor', code: 'INVALID_CURSOR' },
    { name: 'ordinary error with the same message', cursor: 'network-error', plainError: true },
    { name: 'stale forward cursor', cursor: 'legacy-name-after', code: stale, recover: true },
    { name: 'stale backward cursor', cursor: 'legacy-name-before', direction: 'before', code: stale, recover: true },
    { name: 'stale error without a request cursor', code: stale },
  ]) {
    await t.test(scenario.name, async (t) => {
      const inputs = [];
      t.mock.method(globalThis, 'fetch', async (_url, init) => {
        const { operationName, variables: { input } } = JSON.parse(init.body);
        assert.equal(operationName, 'QueryChannels');
        inputs.push(input);
        if ((input.after ?? input.before) === scenario.cursor) {
          if (scenario.plainError) throw new Error(stale);
          if (scenario.code) return Response.json({ errors: [{ message: 'Cursor rejected', extensions: { code: scenario.code } }] });
        }
        return Response.json({ data: { queryChannels: { edges: [], totalCount: 0, pageInfo: { hasNextPage: false, hasPreviousPage: false } } } });
      });
      const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
      const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
      const resetCursor = t.mock.fn(); // Keep the old URL until the test commits the navigation.
      const setCursors = t.mock.fn();
      let cursor = scenario.cursor, direction = scenario.direction ?? 'after', model;
      function Consumer() {
        model = useChannelListSorting({ pageSize: 35, paginationArgs: direction === 'before' ? { last: 35, before: cursor } : { first: 35, after: cursor },
          startCursor: cursor ? 'page-start' : undefined, endCursor: cursor, cursorHistory: cursor ? ['earlier'] : [], resetCursor, setCursors });
        const { error } = useQueryChannels({ ...model.queryArgs, ...filters });
        useEffect(() => model.onQueryError(error), [error, model.onQueryError]);
        return null;
      }
      const render = () => act(async () => root.render(createElement(QueryClientProvider, { client }, createElement(Consumer))));
      try {
        await render();
        const expectedOrder = { orderBy: order('ORDERING_WEIGHT', 'DESC'), secondaryOrderBy: order('NAME', 'DESC') };
        const requestedPage = direction === 'before' ? { last: 35, before: cursor } : { first: 35, ...(cursor ? { after: cursor } : {}) };
        assert.deepEqual(inputs[0], { ...requestedPage, ...expectedOrder, ...filters });
        assert.equal(resetCursor.mock.callCount(), scenario.recover ? 1 : 0);
        assert.equal(inputs.length, scenario.recover ? 2 : 1);
        assert.deepEqual(model.sorting, weight);
        assert.equal(model.secondarySort.value, 'NAME_DESC');
        assert.deepEqual([...stored], preferences);
        if (scenario.recover) {
          assert.deepEqual(inputs[1], { first: 35, ...expectedOrder, ...filters });
          assert.equal(model.staleCursor, true);
          await act(async () => model.setPageCursors('rejected-start', 'rejected-end', 'after'));
          assert.equal(setCursors.mock.callCount(), 0);
          await render();
          await render();
          assert.equal(inputs.length, 2, 'a delayed URL reset does not retry the rejected cursor');
          assert.equal(resetCursor.mock.callCount(), 1, 'a delayed URL reset does not loop');
          cursor = undefined;
          direction = 'after';
          await render();
          assert.equal(model.staleCursor, false);
          await act(async () => model.setPageCursors('fresh-start', 'fresh-end', 'after'));
          assert.equal(setCursors.mock.callCount(), 1);
          cursor = 'fresh-end';
          await render();
          assert.deepEqual(inputs.at(-1), { first: 35, after: cursor, ...expectedOrder, ...filters });
          assert.equal(resetCursor.mock.callCount(), 1);
        }
      } finally {
        await act(async () => root.unmount());
        client.clear();
      }
    });
  }
});
