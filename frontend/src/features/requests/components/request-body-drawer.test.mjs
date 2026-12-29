import assert from 'node:assert/strict';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryHistory, createRootRoute, createRoute, createRouter, RouterContextProvider } from '@tanstack/react-router';
import { createServer } from 'vite';

let server, drawer;

before(async () => {
  server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    ssr: { noExternal: [/^@lobehub\//] },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  drawer = await server.ssrLoadModule('/src/features/requests/components/request-body-drawer.tsx');
});

after(async () => { await server?.close(); });

function row(id, status = 'processing', updatedAt = 1000) {
  return { id: `gid://axonhub/Request/${id}`, status, updatedAt: new Date(updatedAt) };
}

function findElement(node, predicate) {
  if (!node || typeof node !== 'object') return null;
  if (Array.isArray(node)) {
    for (const item of node) {
      const found = findElement(item, predicate);
      if (found) return found;
    }
    return null;
  }
  return predicate(node) ? node : findElement(node.props?.children, predicate);
}

test('an insertion cannot change the clicked ID, detail link or refreshed status in the drawer title', async (t) => {
  const { SheetTitle } = await server.ssrLoadModule('/src/components/ui/sheet.tsx');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  t.after(() => client.clear());
  const i18n = createInstance();
  await i18n.init({ lng: 'en', resources: {} });
  const root = createRootRoute();
  const router = createRouter({
    history: createMemoryHistory({ initialEntries: ['/requests'] }),
    routeTree: root.addChildren([createRoute({ getParentRoute: () => root, path: '/requests' })]),
  });
  await router.load();

  const visible = [row(43, 'failed'), row(42), row(41)];
  const refreshed = [row(44), visible[0], visible[1]];
  const clicked = visible[1].id;
  let tree, viewed, move;
  function Probe() {
    tree = drawer.RequestBodyDrawer({
      open: true,
      initialRequestId: clicked,
      initialRequests: refreshed,
      onViewDetail: (id) => { viewed = id; },
      onOpenChange: () => {},
    });
    // Trigger the local move once in this render so React re-renders the same drawer with its new selection.
    if (move) {
      const button = findElement(tree, (el) => el.props?.title === move);
      move = undefined;
      assert.equal(button.props.disabled, false);
      button.props.onClick();
    }
    return null;
  }
  function title(direction) {
    move = direction;
    renderToStaticMarkup(createElement(QueryClientProvider, { client },
      createElement(I18nextProvider, { i18n }, createElement(RouterContextProvider, { router }, createElement(Probe)))));
    return renderToStaticMarkup(findElement(tree, (el) => el.type === SheetTitle).props.children);
  }

  assert.match(title(), /#42.*requests\.status\.processing/);
  const query = { queryKey: ['request', clicked] };
  client.setQueriesData(query, row(43, 'failed', 2000));
  assert.match(title(), /#42.*requests\.status\.processing/);
  client.setQueriesData(query, row(42, 'completed', 3000));
  assert.match(title(), /#42.*bg-green-100.*requests\.status\.completed/);
  const viewDetail = () => findElement(tree, (el) => el.props?.children?.includes?.('requests.drawer.viewDetail')).props.onClick();
  viewDetail();
  assert.equal(viewed, clicked);
  assert.match(title('requests.drawer.next'), /#43.*requests\.status\.failed/);
  viewDetail();
  assert.equal(viewed, visible[0].id);
});

test('navigation never carries another request body or status across a missing, pending or late detail', () => {
  const { resolveDrawerRequest } = drawer;
  const rows = [row(43, 'failed'), row(42)];
  const previous = { ...rows[0], requestBody: { input: 'old' }, responseBody: { output: 'old' } };
  const current = { ...row(42, 'completed', 3000), requestBody: { input: 'new' }, responseBody: { output: 'new' } };
  assert.equal(resolveDrawerRequest(rows, rows[0].id, previous).displayedRequest, previous);
  for (const pending of [undefined, previous]) {
    const next = resolveDrawerRequest(rows, rows[1].id, pending);
    assert.equal(next.displayedRequest, undefined);
    assert.equal(next.status, 'processing');
  }
  const loaded = resolveDrawerRequest(rows, rows[1].id, current);
  assert.equal(loaded.displayedRequest.requestBody.input, 'new');
  assert.equal(loaded.displayedRequest.responseBody.output, 'new');
  assert.equal(loaded.status, 'completed');
  assert.equal(resolveDrawerRequest([current], current.id, rows[1]).status, 'completed');

  const evicted = resolveDrawerRequest(rows, row(41).id, previous);
  assert.equal(evicted.index, -1);
  assert.equal(evicted.status, undefined);
  assert.equal(evicted.displayedRequest, undefined);
  assert.equal(resolveDrawerRequest(rows, row(41).id, row(41, 'canceled')).status, 'canceled');
});

test('cross-page navigation skips rows already visible while the server cursor moves during insertion', () => {
  const { adjacentDrawerRows } = drawer;
  const visible = [row(43), row(42), row(41)];
  // The server page now ends at 42, but the animated table still ends at 41.
  const older = adjacentDrawerRows(visible, [row(41), row(40), row(39)]);
  assert.deepEqual(older.map((r) => r.id), [row(40).id, row(39).id]);
  const newer = adjacentDrawerRows(visible, [row(45), row(44), row(43)]);
  assert.deepEqual(newer.map((r) => r.id), [row(45).id, row(44).id]);
  assert.deepEqual(adjacentDrawerRows(visible, [row(41)]), []);
});
