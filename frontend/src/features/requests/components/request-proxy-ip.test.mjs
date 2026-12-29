import assert from 'node:assert/strict';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { readFileSync } from 'node:fs';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryHistory, createRootRoute, createRoute, createRouter, RouterContextProvider } from '@tanstack/react-router';
import { createServer } from 'vite';

let server;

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
});

after(async () => {
  await server?.close();
});

function makeStorage(initial = {}) {
  const map = new Map(Object.entries(initial));
  return {
    getItem: (key) => (map.has(key) ? map.get(key) : null),
    setItem: (key, value) => { map.set(key, String(value)); },
    removeItem: (key) => { map.delete(key); },
    clear: () => { map.clear(); },
  };
}

test('resolveRequestProxyRoute handles failover, fallback to request.channel, multi-exit and unknown routes', async () => {
  const { resolveRequestProxyRoute } = await server.ssrLoadModule('/src/features/requests/components/requests-columns.tsx');

  const egressChannels = new Map([
    [10, {
      id: 10,
      name: 'FirstFail',
      credentials: [{ id: 'k1', enabled: true, effective_proxy: 'http://127.0.0.1:38081', proxy_source: 'account' }],
    }],
    [20, {
      id: 20,
      name: 'FinalWin',
      credentials: [{ id: 'k2', enabled: true, effective_proxy: 'http://127.0.0.1:38085', proxy_source: 'channel' }],
    }],
    [30, {
      id: 30,
      name: 'MultiExit',
      credentials: [
        { id: 'k3a', enabled: true, effective_proxy: 'http://127.0.0.1:38081', proxy_source: 'account' },
        { id: 'k3b', enabled: true, effective_proxy: 'http://127.0.0.1:38084', proxy_source: 'account' },
      ],
    }],
    [31, {
      id: 31,
      name: 'SameMultiCred',
      credentials: [
        { id: 'k4a', enabled: true, effective_proxy: 'http://127.0.0.1:38087', proxy_source: 'account' },
        { id: 'k4b', enabled: true, effective_proxy: 'http://127.0.0.1:38087/', proxy_source: 'channel' },
        { id: 'k4c', enabled: false, effective_proxy: 'http://127.0.0.1:38088', proxy_source: 'account' },
      ],
    }],
    [40, {
      id: 40,
      name: 'DirectChannel',
      credentials: [{ id: 'k5', enabled: true, effective_proxy: 'direct', proxy_source: 'direct' }],
    }],
    [41, {
      id: 41,
      name: 'ScopedOnly',
      credentials: [{ id: 'k6', enabled: true, effective_proxy: 'http://127.0.0.1:38081', proxy_source: 'scoped_only' }],
    }],
    [42, {
      id: 42,
      name: 'SchemeMismatch',
      credentials: [
        { id: 'k7a', enabled: true, effective_proxy: 'http://127.0.0.1:38087', proxy_source: 'account' },
        { id: 'k7b', enabled: true, effective_proxy: 'socks5://127.0.0.1:38087', proxy_source: 'account' },
      ],
    }],
    [43, {
      id: 43,
      name: 'AuthMismatch',
      credentials: [
        { id: 'k8a', enabled: true, effective_proxy: 'http://userA:secret@127.0.0.1:38087', proxy_source: 'channel' },
        { id: 'k8b', enabled: true, effective_proxy: 'http://userB:secret@127.0.0.1:38087', proxy_source: 'channel' },
      ],
    }],
  ]);

  // 1. Failover picks chronologically latest execution regardless of edge ordering
  const failoverReq = {
    id: 'gid://axonhub/Request/1',
    channel: { id: 'gid://axonhub/Channel/10', name: 'FirstFail' },
    executions: {
      edges: [
        { node: { id: 'e1', createdAt: '2026-12-11T01:00:01Z', channel: { id: 'gid://axonhub/Channel/10', name: 'FirstFail' } } },
        { node: { id: 'e2', createdAt: '2026-12-11T01:00:05Z', channel: { id: 'gid://axonhub/Channel/20', name: 'FinalWin' } } },
      ],
    },
  };
  assert.deepEqual(resolveRequestProxyRoute(failoverReq, egressChannels), {
    effective_proxy: 'http://127.0.0.1:38085',
    proxy_source: 'channel',
  });

  // 1b. Same-millisecond failover tie-breaks by numeric execution ID regardless of edge order
  const sameMsFailoverReq = {
    id: 'gid://axonhub/Request/1b',
    channel: { id: 'gid://axonhub/Channel/10', name: 'FirstFail' },
    executions: {
      edges: [
        { node: { id: 'gid://axonhub/RequestExecution/100', createdAt: '2026-12-11T01:00:01.000Z', channel: { id: 'gid://axonhub/Channel/10' } } },
        { node: { id: 'gid://axonhub/RequestExecution/101', createdAt: '2026-12-11T01:00:01.000Z', channel: { id: 'gid://axonhub/Channel/20' } } },
      ],
    },
  };
  assert.deepEqual(resolveRequestProxyRoute(sameMsFailoverReq, egressChannels), {
    effective_proxy: 'http://127.0.0.1:38085',
    proxy_source: 'channel',
  });
  assert.deepEqual(
    resolveRequestProxyRoute({
      ...sameMsFailoverReq,
      executions: { edges: [...sameMsFailoverReq.executions.edges].reverse() },
    }, egressChannels),
    { effective_proxy: 'http://127.0.0.1:38085', proxy_source: 'channel' },
  );

  // 2. No executions falls back to request.channel
  const noExecReq = {
    id: 'gid://axonhub/Request/2',
    channel: { id: 'gid://axonhub/Channel/10', name: 'FirstFail' },
    executions: { edges: [] },
  };
  assert.deepEqual(resolveRequestProxyRoute(noExecReq, egressChannels), {
    effective_proxy: 'http://127.0.0.1:38081',
    proxy_source: 'account',
  });

  // 3. Latest execution missing channel must not misattribute to request.channel
  const missingFinalChannelReq = {
    id: 'gid://axonhub/Request/3',
    channel: { id: 'gid://axonhub/Channel/10', name: 'FirstFail' },
    executions: {
      edges: [{ node: { id: 'e3', createdAt: '2026-12-11T01:00:05Z', channel: null } }],
    },
  };
  assert.equal(resolveRequestProxyRoute(missingFinalChannelReq, egressChannels), null);

  // 4. Multi-exit channel returns null (no misreporting)
  assert.equal(resolveRequestProxyRoute({
    id: 'gid://axonhub/Request/4',
    channel: { id: 'gid://axonhub/Channel/30', name: 'MultiExit' },
  }, egressChannels), null);

  // 5. Multiple enabled credentials sharing one endpoint (ignoring disabled credentials) resolve cleanly
  assert.deepEqual(resolveRequestProxyRoute({
    id: 'gid://axonhub/Request/5',
    channel: { id: 'gid://axonhub/Channel/31', name: 'SameMultiCred' },
  }, egressChannels), {
    effective_proxy: 'http://127.0.0.1:38087',
    proxy_source: 'account',
  });

  // 6. Direct, scoped_only, unknown channel, or absent egressChannels return null
  assert.equal(resolveRequestProxyRoute({ id: 'gid://axonhub/Request/6', channel: { id: 'gid://axonhub/Channel/40' } }, egressChannels), null);
  assert.equal(resolveRequestProxyRoute({ id: 'gid://axonhub/Request/7', channel: { id: 'gid://axonhub/Channel/41' } }, egressChannels), null);
  assert.equal(resolveRequestProxyRoute({ id: 'gid://axonhub/Request/8', channel: { id: 'gid://axonhub/Channel/999' } }, egressChannels), null);
  assert.equal(resolveRequestProxyRoute({ id: 'gid://axonhub/Request/9', channel: { id: 'gid://axonhub/Channel/42' } }, egressChannels), null);
  assert.equal(resolveRequestProxyRoute({ id: 'gid://axonhub/Request/10', channel: { id: 'gid://axonhub/Channel/43' } }, egressChannels), null);
  assert.equal(resolveRequestProxyRoute(noExecReq, undefined), null);
});

test('column visibility defaults proxyIP hidden and preserves existing v6 user overrides', async () => {
  const { useRequestColumnVisibility } = await server.ssrLoadModule('/src/features/requests/components/use-request-column-visibility.ts');
  const originalWindow = globalThis.window;
  const storage = makeStorage({
    'requests-table-column-visibility': JSON.stringify({ v: 6, overrides: { clientIP: true, userAgent: true } }),
  });
  globalThis.window = {
    innerWidth: 1440,
    localStorage: storage,
    matchMedia: () => ({ matches: false, addEventListener() {}, removeEventListener() {} }),
  };

  let observed;
  function Probe() {
    observed = useRequestColumnVisibility().columnVisibility;
    return null;
  }

  try {
    renderToStaticMarkup(createElement(Probe));
    assert.equal(observed.proxyIP, false, 'proxyIP must default hidden even with prior v6 storage');
    assert.equal(observed.clientIP, true, 'existing clientIP override must be preserved');
    assert.equal(observed.userAgent, true, 'existing userAgent override must be preserved');
  } finally {
    globalThis.window = originalWindow;
  }
});

test('ProxyDisplayProvider with enabled=false performs zero network fetches and non-owner receives no proxyIP column', async () => {
  const { ProxyDisplayProvider } = await server.ssrLoadModule('/src/features/system/components/proxy-display-context.tsx');
  const { useCanViewRequestProxyIP } = await server.ssrLoadModule('/src/features/requests/components/requests-columns.tsx');
  const { useEgressState } = await server.ssrLoadModule('/src/features/axo-egress/data/egress.ts');
  const { useAuthStore } = await server.ssrLoadModule('/src/stores/authStore.ts');
  const originalFetch = globalThis.fetch;
  let fetchCount = 0;
  globalThis.fetch = async () => {
    fetchCount += 1;
    throw new Error('Unexpected fetch when ProxyDisplayProvider is disabled or non-owner');
  };

  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  const i18n = createInstance();
  const zhRequests = JSON.parse(readFileSync(fileURLToPath(new URL('../../../locales/zh-CN/requests.json', import.meta.url)), 'utf8'));
  const enRequests = JSON.parse(readFileSync(fileURLToPath(new URL('../../../locales/en/requests.json', import.meta.url)), 'utf8'));
  assert.equal(zhRequests['requests.columns.proxyIP'], '代理 IP');
  assert.equal(enRequests['requests.columns.proxyIP'], 'Proxy IP');
  assert.notEqual(zhRequests['requests.columns.proxyIP'], zhRequests['requests.columns.clientIP']);
  assert.ok(zhRequests['requests.proxyIP.currentChannelHint'].includes('不是请求发生时的历史快照'));
  assert.ok(enRequests['requests.proxyIP.currentChannelHint'].includes('not a snapshot'));

  await i18n.init({ lng: 'zh', resources: { zh: { translation: zhRequests } } });

  let canView = false;
  function PermissionProbe({ egressEnabled }) {
    canView = useCanViewRequestProxyIP();
    useEgressState(egressEnabled);
    return null;
  }
  const initialState = useAuthStore.getInitialState();
  const originalInitialAuth = initialState.auth;
  const setSession = (accessToken, user) => {
    useAuthStore.getState().auth.setAccessToken(accessToken);
    useAuthStore.getState().auth.setUser(user);
    initialState.auth = { ...originalInitialAuth, accessToken, user };
  };

  try {
    setSession('test-token', { id: 'u1', email: 'owner@test', isOwner: true, scopes: ['read_settings', 'read_channels'] });
    client.setQueryData(['me'], { id: 'u1', email: 'owner@test', isOwner: true, scopes: ['read_settings', 'read_channels'], projects: [] });
    renderToStaticMarkup(
      createElement(QueryClientProvider, { client },
        createElement(I18nextProvider, { i18n },
          createElement(ProxyDisplayProvider, { enabled: false, showPresetNames: false },
            createElement(PermissionProbe, { egressEnabled: false })
          )
        )
      )
    );
    assert.equal(canView, true, 'verified owner can see proxyIP column option');
    assert.equal(fetchCount, 0, 'disabled provider and hidden egress hook must not fetch health, state, or presets');

    // Non-owner even with enabled=true must not fetch owner-only proxy health or see proxyIP column
    setSession('test-token', { id: 'u2', email: 'member@test', isOwner: false, scopes: ['read_channels', 'read_settings'] });
    client.setQueryData(['me'], { id: 'u2', email: 'member@test', isOwner: false, scopes: ['read_channels', 'read_settings'], projects: [] });
    renderToStaticMarkup(
      createElement(QueryClientProvider, { client },
        createElement(I18nextProvider, { i18n },
          createElement(ProxyDisplayProvider, { enabled: true, showPresetNames: false },
            createElement(PermissionProbe, { egressEnabled: true })
          )
        )
      )
    );
    assert.equal(canView, false, 'non-owner must not receive proxyIP column');
    assert.equal(fetchCount, 0, 'non-owner must not trigger proxy health, egress state, or preset fetches');

    // Stale me cache claiming owner while auth store holds non-owner must still deny access
    client.setQueryData(['me'], { id: 'u1', email: 'owner@test', isOwner: true, scopes: ['*'], projects: [] });
    renderToStaticMarkup(
      createElement(QueryClientProvider, { client },
        createElement(I18nextProvider, { i18n },
          createElement(PermissionProbe, { egressEnabled: true })
        )
      )
    );
    assert.equal(canView, false, 'auth/me user mismatch must deny proxyIP column');
  } finally {
    initialState.auth = originalInitialAuth;
    useAuthStore.getState().auth.reset();
    client.clear();
    globalThis.fetch = originalFetch;
  }
});

test('RequestProxyIPCell renders compact two-line country/city + IP without preset label and hides stale/multi-exit/unknown', async () => {
  const { ProxyDisplayProvider } = await server.ssrLoadModule('/src/features/system/components/proxy-display-context.tsx');
  const { proxyHealthQueryKey } = await server.ssrLoadModule('/src/features/system/data/proxy-health.ts');
  const { RequestProxyIPCell } = await server.ssrLoadModule('/src/features/requests/components/requests-columns.tsx');
  const { useAuthStore } = await server.ssrLoadModule('/src/stores/authStore.ts');
  const { TooltipProvider } = await server.ssrLoadModule('/src/components/ui/tooltip.tsx');
  const zhSystem = JSON.parse(readFileSync(fileURLToPath(new URL('../../../locales/zh-CN/system.json', import.meta.url)), 'utf8'));
  const i18n = createInstance();
  await i18n.init({ lng: 'zh', resources: { zh: { translation: zhSystem } } });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  const originalFetch = globalThis.fetch;
  const seenRequests = [];
  globalThis.fetch = async (url, options = {}) => {
    seenRequests.push({ url: String(url), method: options.method ?? 'GET' });
    if (String(url).includes('/admin/axo/proxy-health')) {
      return Response.json({
        interval_minutes: 30,
        running: false,
        rows: [],
      });
    }
    throw new Error(`Unexpected request: ${options.method ?? 'GET'} ${url}`);
  };

  try {
    const owner = { id: 'owner-cell', email: 'owner@test', isOwner: true, scopes: ['read_settings', 'read_channels'], projects: [] };
    const initialState = useAuthStore.getInitialState();
    const originalInitialAuth = initialState.auth;
    useAuthStore.getState().auth.setAccessToken('test-token');
    useAuthStore.getState().auth.setUser(owner);
    initialState.auth = { ...originalInitialAuth, accessToken: 'test-token', user: owner };
    try {
      client.setQueryData(['me'], owner);
    const nowIso = new Date().toISOString();
    const staleIso = new Date(Date.now() - 4 * 3_600_000).toISOString();
    client.setQueryData([...proxyHealthQueryKey, owner.id], {
      interval_minutes: 30,
      running: false,
      rows: [
        { id: 'r1', address: '127.0.0.1:38081', status: 'available', ip: '198.51.100.10', region: 'US', checked_at: nowIso, latency_ms: 95 },
        { id: 'r2', address: '127.0.0.1:38085', status: 'available', ip: '203.0.113.42', region: 'JP', checked_at: nowIso, latency_ms: 120 },
        { id: 'r3', address: '127.0.0.1:38086', status: 'available', ip: '203.0.113.99', region: 'SG', checked_at: staleIso, latency_ms: 80 },
        { id: 'r4', address: '127.0.0.1:38087', status: 'unavailable', ip: '203.0.113.88', region: 'DE', checked_at: nowIso, latency_ms: 0 },
        { id: 'r5', address: '127.0.0.1:38088', status: 'unchecked', ip: '203.0.113.77', region: 'GB', checked_at: nowIso, latency_ms: 0 },
      ],
    });
    const egressChannels = new Map([
      [10, { id: 10, name: 'FailFirst', credentials: [{ id: 'c1', enabled: true, effective_proxy: 'http://127.0.0.1:38081', proxy_source: 'account' }] }],
      [20, { id: 20, name: 'WinLast', credentials: [{ id: 'c2', enabled: true, effective_proxy: 'http://127.0.0.1:38085', proxy_source: 'channel' }] }],
      [30, { id: 30, name: 'Multi', credentials: [
        { id: 'c3a', enabled: true, effective_proxy: 'http://127.0.0.1:38081', proxy_source: 'account' },
        { id: 'c3b', enabled: true, effective_proxy: 'http://127.0.0.1:38085', proxy_source: 'account' },
      ] }],
      [31, { id: 31, name: 'StaleCh', credentials: [{ id: 'c4', enabled: true, effective_proxy: 'http://127.0.0.1:38086', proxy_source: 'account' }] }],
      [32, { id: 32, name: 'DownCh', credentials: [{ id: 'c5', enabled: true, effective_proxy: 'http://127.0.0.1:38087', proxy_source: 'account' }] }],
      [33, { id: 33, name: 'UncheckedCh', credentials: [{ id: 'c6', enabled: true, effective_proxy: 'http://127.0.0.1:38088', proxy_source: 'account' }] }],
      [34, { id: 34, name: 'DirectCh', credentials: [{ id: 'c7', enabled: true, effective_proxy: 'direct', proxy_source: 'direct' }] }],
    ]);
    const renderCell = (request) => renderToStaticMarkup(
      createElement(QueryClientProvider, { client },
        createElement(I18nextProvider, { i18n },
          createElement(TooltipProvider, null,
            createElement(ProxyDisplayProvider, { enabled: true, showPresetNames: false },
              createElement(RequestProxyIPCell, { request, egressChannels })
            )
          )
        )
      )
    );

    // Failover uses final execution channel (20 -> JP / 203.0.113.42), not initial failed channel (10 -> US / 198.51.100.10)
    const failoverHtml = renderCell({
      id: 'gid://axonhub/Request/100',
      channel: { id: 'gid://axonhub/Channel/10' },
      executions: {
        edges: [
          { node: { id: 'gid://axonhub/RequestExecution/1', createdAt: '2026-12-11T01:00:01Z', channel: { id: 'gid://axonhub/Channel/10' } } },
          { node: { id: 'gid://axonhub/RequestExecution/2', createdAt: '2026-12-11T01:00:04Z', channel: { id: 'gid://axonhub/Channel/20' } } },
        ],
      },
    });
    assert.match(failoverHtml, /fi-jp/);
    assert.match(failoverHtml, /203\.0\.113\.42/);
    assert.doesNotMatch(failoverHtml, /198\.51\.100\.10|fi-us|出口/);

    // No executions falls back to request.channel (10 -> US / 198.51.100.10)
    const fallbackHtml = renderCell({
      id: 'gid://axonhub/Request/101',
      channel: { id: 'gid://axonhub/Channel/10' },
      executions: { edges: [] },
    });
    assert.match(fallbackHtml, /fi-us/);
    assert.match(fallbackHtml, /198\.51\.100\.10/);
    assert.doesNotMatch(fallbackHtml, /出口/);

    // Multi-exit, stale, unavailable, unchecked, direct, missing channel must render — and never leak IP/flag/link
    for (const req of [
      { id: 'gid://axonhub/Request/102', channel: { id: 'gid://axonhub/Channel/30' } },
      { id: 'gid://axonhub/Request/103', channel: { id: 'gid://axonhub/Channel/31' } },
      { id: 'gid://axonhub/Request/104', channel: { id: 'gid://axonhub/Channel/32' } },
      { id: 'gid://axonhub/Request/105', channel: { id: 'gid://axonhub/Channel/33' } },
      { id: 'gid://axonhub/Request/106', channel: { id: 'gid://axonhub/Channel/34' } },
      { id: 'gid://axonhub/Request/107', channel: { id: 'gid://axonhub/Channel/999' } },
      { id: 'gid://axonhub/Request/108' },
    ]) {
      const html = renderCell(req);
      assert.equal(html.replace(/<[^>]*>/g, ''), '—');
      assert.doesNotMatch(html, /203\.0\.113|198\.51\.100|fi-|iplocation\.net|出口/);
    }

    // Provider with showPresetNames=false never issues probes or GraphQL preset queries
      assert.ok(seenRequests.every((r) => r.method === 'GET' && !r.url.includes('/check') && !r.url.includes('/schedule') && !r.url.includes('/graphql')));
    } finally {
      initialState.auth = originalInitialAuth;
    }
  } finally {
    useAuthStore.getState().auth.reset();
    client.clear();
    globalThis.fetch = originalFetch;
  }
});

function findElement(node, predicate) {
  if (!node || typeof node !== 'object') return null;
  if (Array.isArray(node)) {
    for (const item of node) {
      const match = findElement(item, predicate);
      if (match) return match;
    }
    return null;
  }
  if (predicate(node)) return node;
  return findElement(node.props?.children, predicate);
}

test('channel column styles retries by final outcome, preserves per-execution tooltip failures, and resolves finalExecution consistently', async () => {
  const { useRequestsColumns, RequestChannelCell } = await server.ssrLoadModule('/src/features/requests/components/requests-columns.tsx');
  const { TooltipContent, TooltipProvider } = await server.ssrLoadModule('/src/components/ui/tooltip.tsx');
  const { useAuthStore } = await server.ssrLoadModule('/src/stores/authStore.ts');

  const enRequests = JSON.parse(readFileSync(fileURLToPath(new URL('../../../locales/en/requests.json', import.meta.url)), 'utf8'));
  const zhRequests = JSON.parse(readFileSync(fileURLToPath(new URL('../../../locales/zh-CN/requests.json', import.meta.url)), 'utf8'));
  const i18n = createInstance();
  await i18n.init({
    lng: 'en',
    keySeparator: false,
    resources: {
      en: { translation: enRequests },
      'zh-CN': { translation: zhRequests },
    },
  });

  const rootRoute = createRootRoute();
  const router = createRouter({
    history: createMemoryHistory({ initialEntries: ['/requests'] }),
    routeTree: rootRoute.addChildren([createRoute({ getParentRoute: () => rootRoute, path: '/requests' })]),
  });
  await router.load();

  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity, gcTime: Infinity } } });
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async (url) => {
    throw new Error(`Unexpected live fetch in channel cell test: ${url}`);
  };

  const viewer = { id: 'viewer-channel', email: 'viewer@test', isOwner: false, scopes: ['read_channels'], projects: [] };
  const initialState = useAuthStore.getInitialState();
  const originalInitialAuth = initialState.auth;

  const wrap = (node) =>
    createElement(QueryClientProvider, { client },
      createElement(I18nextProvider, { i18n },
        createElement(RouterContextProvider, { router },
          createElement(TooltipProvider, null, node)
        )
      )
    );

  try {
    useAuthStore.getState().auth.setAccessToken('test-token');
    useAuthStore.getState().auth.setUser(viewer);
    initialState.auth = { ...originalInitialAuth, accessToken: 'test-token', user: viewer };
    client.setQueryData(['me'], viewer);

    const getChannelColumn = (waitingRequests) => {
      let columns;
      function ColumnsProbe() {
        columns = useRequestsColumns({ waitingRequests });
        return null;
      }
      renderToStaticMarkup(wrap(createElement(ColumnsProbe)));
      const channelColumn = columns.find((col) => col.id === 'channel');
      assert.ok(channelColumn, 'channel column must be present for users with read_channels');
      return channelColumn;
    };

    const inspectChannel = (request, waitingRequests) => {
      const column = getChannelColumn(waitingRequests);
      const accessorValue = column.accessorFn(request, 0);
      const matchesFilter = (ids) => column.filterFn({ original: request }, 'channel', ids, () => {});
      const cellHtml = renderToStaticMarkup(wrap(column.cell({ row: { original: request } })));

      let renderedTree = null;
      function TooltipProbe() {
        renderedTree = RequestChannelCell({ request, waitingRequests });
        return null;
      }
      renderToStaticMarkup(wrap(createElement(TooltipProbe)));
      const tooltipContent = findElement(renderedTree, (el) => el.type === TooltipContent);
      const tooltipClassName = tooltipContent?.props?.className ?? '';
      const tooltipHtml = tooltipContent ? renderToStaticMarkup(wrap(tooltipContent.props.children)) : '';

      return { accessorValue, matchesFilter, cellHtml, tooltipClassName, tooltipHtml };
    };

    const chFirst = { id: 'gid://axonhub/Channel/10', name: 'FirstFail' };
    const chChatflows = { id: 'gid://axonhub/Channel/20', name: 'ChatflowsAI' };

    // 1. Retried failover that completes on ChatflowsAI must use success green (never red/rose), regardless of edge order
    const completedFailoverAsc = {
      id: 'gid://axonhub/Request/501',
      status: 'completed',
      channel: chFirst,
      executions: {
        edges: [
          { node: { id: 'gid://axonhub/RequestExecution/1', createdAt: '2026-12-16T10:00:01Z', status: 'failed', channel: chFirst } },
          { node: { id: 'gid://axonhub/RequestExecution/2', createdAt: '2026-12-16T10:00:05Z', status: 'completed', channel: chChatflows } },
        ],
      },
    };
    const completedFailoverDesc = {
      ...completedFailoverAsc,
      executions: { edges: [...completedFailoverAsc.executions.edges].reverse() },
    };
    for (const req of [completedFailoverAsc, completedFailoverDesc]) {
      const res = inspectChannel(req);
      assert.equal(res.accessorValue, chChatflows.id);
      assert.equal(res.matchesFilter([]), true);
      assert.equal(res.matchesFilter([chChatflows.id]), true);
      assert.equal(res.matchesFilter([chFirst.id]), false);
      assert.match(res.cellHtml, /<button\b[^>]*data-status="completed"/);
      assert.match(res.cellHtml, /\bbg-green-100\b/);
      assert.match(res.cellHtml, /\btext-green-800\b/);
      assert.match(res.cellHtml, />ChatflowsAI</);
      assert.match(res.cellHtml, /<svg\b/);
      assert.doesNotMatch(res.cellHtml, /\b(?:rose|red)-/);
      assert.doesNotMatch(res.tooltipClassName, /\b(?:rose|red)-/);
      assert.match(res.tooltipHtml, /Retry Process/);
      assert.doesNotMatch(res.tooltipHtml, /\b(?:rose|red)-(?:50|900|300)/);
      // Per-execution tooltip keeps newest first and shows real Failed badge in red
      const completedIdx = res.tooltipHtml.indexOf('ChatflowsAI');
      const failedIdx = res.tooltipHtml.indexOf('FirstFail');
      assert.ok(completedIdx >= 0 && failedIdx > completedIdx, 'tooltip must list newest completed execution before older failed execution');
      assert.match(res.tooltipHtml, /bg-green-100 text-green-800[^>]*>Completed</);
      assert.match(res.tooltipHtml, /bg-red-100 text-red-800[^>]*>Failed</);
    }

    // 2. Final failed retry uses red styling on button and tooltip chrome
    const failedRetry = {
      id: 'gid://axonhub/Request/502',
      status: 'failed',
      channel: chFirst,
      executions: {
        edges: [
          { node: { id: 'gid://axonhub/RequestExecution/11', createdAt: '2026-12-16T10:00:01Z', status: 'failed', channel: chFirst } },
          { node: { id: 'gid://axonhub/RequestExecution/12', createdAt: '2026-12-16T10:00:04Z', status: 'failed', channel: chChatflows } },
        ],
      },
    };
    const failedRes = inspectChannel(failedRetry);
    assert.equal(failedRes.accessorValue, chChatflows.id);
    assert.equal(failedRes.matchesFilter([chChatflows.id]), true);
    assert.match(failedRes.cellHtml, /data-status="failed"/);
    assert.match(failedRes.cellHtml, /\bbg-red-100\b/);
    assert.match(failedRes.cellHtml, /\btext-red-800\b/);
    assert.doesNotMatch(failedRes.cellHtml, /\brose-/);
    assert.match(failedRes.tooltipClassName, /\bborder-red-200\b/);
    assert.match(failedRes.tooltipHtml, /\btext-red-900\b/);
    assert.equal((failedRes.tooltipHtml.match(/>Failed</g) ?? []).length, 2);

    // 3. In-flight processing and recovering waits are blue/yellow, never red, while tooltip keeps earlier failures
    const processingRetry = {
      id: 'gid://axonhub/Request/503',
      status: 'processing',
      channel: chFirst,
      executions: {
        edges: [
          { node: { id: 'gid://axonhub/RequestExecution/21', createdAt: '2026-12-16T10:00:01Z', status: 'failed', channel: chFirst } },
          { node: { id: 'gid://axonhub/RequestExecution/22', createdAt: '2026-12-16T10:00:04Z', status: 'processing', channel: chChatflows } },
        ],
      },
    };
    const processingRes = inspectChannel(processingRetry);
    assert.equal(processingRes.accessorValue, chChatflows.id);
    assert.match(processingRes.cellHtml, /data-status="processing"/);
    assert.match(processingRes.cellHtml, /\bbg-blue-100\b/);
    assert.match(processingRes.cellHtml, /\btext-blue-800\b/);
    assert.doesNotMatch(processingRes.cellHtml, /\b(?:rose|red)-/);
    assert.doesNotMatch(processingRes.tooltipClassName, /\b(?:rose|red)-/);
    assert.match(processingRes.tooltipHtml, /bg-blue-100 text-blue-800[^>]*>Processing</);
    assert.match(processingRes.tooltipHtml, /bg-red-100 text-red-800[^>]*>Failed</);

    const recoveringRetry = {
      id: 'gid://axonhub/Request/504',
      status: 'processing',
      channel: chFirst,
      executions: {
        edges: [
          { node: { id: 'gid://axonhub/RequestExecution/31', createdAt: '2026-12-16T10:00:01Z', status: 'failed', channel: chFirst } },
          { node: { id: 'gid://axonhub/RequestExecution/32', createdAt: '2026-12-16T10:00:04Z', status: 'failed', channel: chChatflows } },
        ],
      },
    };
    const recoveringRes = inspectChannel(recoveringRetry, { 504: 'recovering' });
    assert.match(recoveringRes.cellHtml, /data-status="recovering"/);
    assert.match(recoveringRes.cellHtml, /\bbg-yellow-100\b/);
    assert.match(recoveringRes.cellHtml, /\btext-yellow-800\b/);
    assert.doesNotMatch(recoveringRes.cellHtml, /\b(?:rose|red)-/);
    assert.equal((recoveringRes.tooltipHtml.match(/>Failed</g) ?? []).length, 2);

    // 4. Canceled after retry uses neutral gray (never red), even if last execution failed before cancel
    for (const lastStatus of ['canceled', 'failed']) {
      const canceledRetry = {
        id: 'gid://axonhub/Request/505',
        status: 'canceled',
        channel: chFirst,
        executions: {
          edges: [
            { node: { id: 'gid://axonhub/RequestExecution/41', createdAt: '2026-12-16T10:00:01Z', status: 'failed', channel: chFirst } },
            { node: { id: 'gid://axonhub/RequestExecution/42', createdAt: '2026-12-16T10:00:04Z', status: lastStatus, channel: chChatflows } },
          ],
        },
      };
      const canceledRes = inspectChannel(canceledRetry);
      assert.equal(canceledRes.accessorValue, chChatflows.id);
      assert.match(canceledRes.cellHtml, /data-status="canceled"/);
      assert.match(canceledRes.cellHtml, /\bbg-gray-100\b/);
      assert.match(canceledRes.cellHtml, /\btext-gray-800\b/);
      assert.doesNotMatch(canceledRes.cellHtml, /\b(?:rose|red)-/);
      assert.doesNotMatch(canceledRes.tooltipClassName, /\b(?:rose|red)-/);
      assert.match(canceledRes.tooltipHtml, /bg-red-100 text-red-800[^>]*>Failed</);
    }

    // 5. Same-channel retry retains retry icon + tooltip history and colors by final outcome
    const sameChannelCompleted = {
      id: 'gid://axonhub/Request/506',
      status: 'completed',
      channel: chChatflows,
      executions: {
        edges: [
          { node: { id: 'gid://axonhub/RequestExecution/51', createdAt: '2026-12-16T10:00:01Z', status: 'failed', channel: chChatflows } },
          { node: { id: 'gid://axonhub/RequestExecution/52', createdAt: '2026-12-16T10:00:05Z', status: 'completed', channel: chChatflows } },
        ],
      },
    };
    const sameCompletedRes = inspectChannel(sameChannelCompleted);
    assert.equal(sameCompletedRes.accessorValue, chChatflows.id);
    assert.equal(sameCompletedRes.matchesFilter([chChatflows.id]), true);
    assert.match(sameCompletedRes.cellHtml, /<button\b[^>]*data-status="completed"/);
    assert.match(sameCompletedRes.cellHtml, /\bbg-green-100\b/);
    assert.match(sameCompletedRes.cellHtml, /<svg\b/);
    assert.doesNotMatch(sameCompletedRes.cellHtml, /\b(?:rose|red)-/);
    assert.match(sameCompletedRes.tooltipHtml, /bg-green-100 text-green-800[^>]*>Completed</);
    assert.match(sameCompletedRes.tooltipHtml, /bg-red-100 text-red-800[^>]*>Failed</);

    const sameChannelFailed = {
      ...sameChannelCompleted,
      id: 'gid://axonhub/Request/507',
      status: 'failed',
      executions: {
        edges: [
          { node: { id: 'gid://axonhub/RequestExecution/61', createdAt: '2026-12-16T10:00:01Z', status: 'failed', channel: chChatflows } },
          { node: { id: 'gid://axonhub/RequestExecution/62', createdAt: '2026-12-16T10:00:05Z', status: 'failed', channel: chChatflows } },
        ],
      },
    };
    const sameFailedRes = inspectChannel(sameChannelFailed);
    assert.match(sameFailedRes.cellHtml, /<button\b[^>]*data-status="failed"/);
    assert.match(sameFailedRes.cellHtml, /\bbg-red-100\b/);

    // 6. Same-timestamp different-ID tie-break stays consistent across accessor, filter, cell, and tooltip order
    const sameMsEdges = [
      { node: { id: 'gid://axonhub/RequestExecution/100', createdAt: '2026-12-16T10:00:01.000Z', status: 'failed', channel: chFirst } },
      { node: { id: 'gid://axonhub/RequestExecution/101', createdAt: '2026-12-16T10:00:01.000Z', status: 'completed', channel: chChatflows } },
    ];
    for (const edges of [sameMsEdges, [...sameMsEdges].reverse()]) {
      const tieRes = inspectChannel({
        id: 'gid://axonhub/Request/508',
        status: 'completed',
        channel: chFirst,
        executions: { edges },
      });
      assert.equal(tieRes.accessorValue, chChatflows.id);
      assert.equal(tieRes.matchesFilter([chChatflows.id]), true);
      assert.equal(tieRes.matchesFilter([chFirst.id]), false);
      assert.match(tieRes.cellHtml, />ChatflowsAI</);
      assert.match(tieRes.cellHtml, /\bbg-green-100\b/);
      assert.doesNotMatch(tieRes.cellHtml, /\b(?:rose|red)-/);
      assert.ok(tieRes.tooltipHtml.indexOf('ChatflowsAI') < tieRes.tooltipHtml.indexOf('FirstFail'));
    }

    // 7. Single execution, leading null node, empty executions fallback, missing channel, and zh-CN localization
    const singleExecRes = inspectChannel({
      id: 'gid://axonhub/Request/509',
      status: 'completed',
      channel: chFirst,
      executions: {
        edges: [
          { node: null },
          { node: { id: 'gid://axonhub/RequestExecution/71', createdAt: '2026-12-16T10:00:01Z', status: 'completed', channel: chChatflows } },
        ],
      },
    });
    assert.equal(singleExecRes.accessorValue, chChatflows.id);
    assert.equal(singleExecRes.matchesFilter([chChatflows.id]), true);
    assert.equal(singleExecRes.matchesFilter([chFirst.id]), false);
    assert.equal(singleExecRes.cellHtml.replace(/<[^>]*>/g, ''), 'ChatflowsAI');
    assert.doesNotMatch(singleExecRes.cellHtml, /<button|<svg/);
    assert.equal(singleExecRes.tooltipHtml, '');

    const fallbackRes = inspectChannel({
      id: 'gid://axonhub/Request/510',
      status: 'completed',
      channel: chChatflows,
      executions: { edges: [] },
    });
    assert.equal(fallbackRes.accessorValue, chChatflows.id);
    assert.equal(fallbackRes.matchesFilter([chChatflows.id]), true);
    assert.equal(fallbackRes.cellHtml.replace(/<[^>]*>/g, ''), 'ChatflowsAI');

    const missingChannelRes = inspectChannel({
      id: 'gid://axonhub/Request/511',
      status: 'failed',
      channel: null,
      executions: { edges: [] },
    });
    assert.equal(missingChannelRes.accessorValue, '');
    assert.equal(missingChannelRes.matchesFilter([]), true);
    assert.equal(missingChannelRes.matchesFilter([chChatflows.id]), false);
    assert.equal(missingChannelRes.cellHtml.replace(/<[^>]*>/g, ''), '-');

    await i18n.changeLanguage('zh-CN');
    const zhRes = inspectChannel(completedFailoverAsc);
    assert.match(zhRes.tooltipHtml, /重试过程/);
    assert.match(zhRes.tooltipHtml, />已完成</);
    assert.match(zhRes.tooltipHtml, />失败</);
  } finally {
    initialState.auth = originalInitialAuth;
    useAuthStore.getState().auth.reset();
    client.clear();
    globalThis.fetch = originalFetch;
  }
});
