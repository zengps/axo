import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import test, { after, before } from 'node:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

let server, ProxyTrafficPanel, i18n, queryClient;
const owner = { id: 'traffic-owner', isOwner: true };
const session = Object.getOwnPropertyDescriptor(globalThis, 'sessionStorage');

before(async () => {
  Object.defineProperty(globalThis, 'sessionStorage', {
    configurable: true,
    value: { getItem: (key) => (key === 'axonhub_user_info' ? JSON.stringify(owner) : 'fixture-token') },
  });
  server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  ({ ProxyTrafficPanel } = await server.ssrLoadModule('/src/features/system/components/proxy-traffic-panel.tsx'));
  i18n = createInstance();
  await i18n.init({
    lng: 'zh-CN',
    keySeparator: false,
    resources: {
      'zh-CN': {
        translation: {
          'system.proxy.refresh': '刷新',
          'system.proxy.traffic.title': '渠道代理流量',
          'system.proxy.traffic.month': '统计月份',
          'system.proxy.traffic.current': '{{month}} · 本月',
          'system.proxy.traffic.refresh': '刷新渠道流量',
          'system.proxy.traffic.total': '已用流量合计',
          'system.proxy.traffic.channel': '渠道',
          'system.proxy.traffic.used': '已用流量',
          'system.proxy.traffic.upload': '上传',
          'system.proxy.traffic.download': '下载',
          'system.proxy.traffic.empty': '该月暂无可显示的渠道流量明细。',
          'system.proxy.traffic.since': '自 {{time}} 起统计。',
          'system.proxy.traffic.auto': '每 {{seconds}} 秒自动更新。',
          'system.proxy.traffic.scope': '按渠道累计。',
          'common.loading': '加载中',
        },
      },
    },
    interpolation: { escapeValue: false },
  });
  queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
});

after(async () => {
  await server?.close();
  if (session) Object.defineProperty(globalThis, 'sessionStorage', session);
  else delete globalThis.sessionStorage;
});

test('traffic panel omits deleted rows and channel IDs while keeping monthly totals', async () => {
  const { parseProxyTrafficSnapshot } = await server.ssrLoadModule('/src/features/system/data/proxy-traffic.ts');
  const snapshot = parseProxyTrafficSnapshot({
    month: '2026-12',
    current_month: '2026-12',
    months: ['2026-12'],
    started_at: '2026-12-12T22:29:05+08:00',
    save_failed: false,
    rows: [
      { channel_id: 62, name: '轻享2-5.5', upload_bytes: 1024, download_bytes: 2048 },
      { channel_id: 102, name: '', upload_bytes: 2048, download_bytes: 0 },
      { channel_id: 103, name: '   ', upload_bytes: 1024, download_bytes: 0 },
    ],
  });
  assert.equal(snapshot.upload, 4096);
  assert.equal(snapshot.download, 2048);
  assert.deepEqual(snapshot.rows.map((r) => r.name), ['轻享2-5.5']);
  queryClient.setQueryData(['me'], owner);
  queryClient.setQueryData(['axo', 'egress', 'proxy-traffic', owner.id, ''], snapshot);
  const markup = renderToStaticMarkup(
    createElement(
      QueryClientProvider,
      { client: queryClient },
      createElement(I18nextProvider, { i18n }, createElement(ProxyTrafficPanel))
    )
  );
  assert.match(markup, /轻享2-5\.5/);
  assert.match(markup, /6 KB/);
  assert.doesNotMatch(markup, /#62|#102|#103|已删除渠道/);
});

test('deleted-only history keeps its total without showing an invalid empty state', async () => {
  const { parseProxyTrafficSnapshot } = await server.ssrLoadModule('/src/features/system/data/proxy-traffic.ts');
  const snapshot = parseProxyTrafficSnapshot({
    month: '2026-12',
    current_month: '2026-12',
    months: ['2026-12'],
    started_at: '2026-12-12T22:29:05+08:00',
    save_failed: false,
    rows: [{ channel_id: 102, name: '', upload_bytes: 2048, download_bytes: 0 }],
  });
  assert.equal(snapshot.upload, 2048);
  assert.deepEqual(snapshot.rows, []);
  queryClient.setQueryData(['me'], owner);
  queryClient.setQueryData(['axo', 'egress', 'proxy-traffic', owner.id, ''], snapshot);
  const markup = renderToStaticMarkup(
    createElement(
      QueryClientProvider,
      { client: queryClient },
      createElement(I18nextProvider, { i18n }, createElement(ProxyTrafficPanel))
    )
  );
  assert.match(markup, /2 KB/);
  assert.match(markup, /该月暂无可显示的渠道流量明细。/);
  assert.doesNotMatch(markup, /#102|已删除渠道/);
});
