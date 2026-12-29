import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import test, { after, before } from 'node:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

let server, ProxyIPStatsPanel, authStore, i18n, queryClient;
const owner = { id: 'ip-stats-owner', isOwner: true };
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
  ({ ProxyIPStatsPanel } = await server.ssrLoadModule('/src/features/system/components/proxy-ip-stats-panel.tsx'));
  ({ useAuthStore: authStore } = await server.ssrLoadModule('/src/stores/authStore.ts'));
  i18n = createInstance();
  await i18n.init({
    lng: 'zh-CN',
    keySeparator: false,
    resources: {
      'zh-CN': {
        translation: {
        'system.proxy.refresh': '刷新',
        'system.proxy.location.unknown': '地区未知',
        'system.proxy.ipStats.title': '渠道与出口 IP',
        'system.proxy.ipStats.description': '按渠道和当时的出口 IP 汇总成功、失败与耗时。',
        'system.proxy.ipStats.window': '统计范围',
        'system.proxy.ipStats.days': '最近 {{count}} 天',
        'system.proxy.ipStats.channel': '渠道',
        'system.proxy.ipStats.exit': '出口 IP',
        'system.proxy.ipStats.success': '成功',
        'system.proxy.ipStats.failure': '失败',
        'system.proxy.ipStats.latency': '平均耗时',
        'system.proxy.ipStats.firstToken': '平均首字',
        'system.proxy.ipStats.lastSeen': '最近出现',
        'system.proxy.ipStats.empty': '所选范围内还没有带出口 IP 的请求。',
        'system.proxy.ipStats.scope': '每 {{seconds}} 秒自动刷新。',
        'common.loading': '加载中',
        },
      },
    },
    interpolation: { escapeValue: false },
  });
  queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  queryClient.setQueryData(['axo', 'egress', 'proxy-ip-stats', owner.id, 7], {
    days: 7,
    startedAt: new Date().toISOString(),
    saveFailed: false,
    rows: [
      { channel_id: 9, name: '稳定渠道', ip: '198.51.100.4', region: 'SG', success: 9, failure: 0, avg_latency_ms: 900, avg_first_token_ms: 200, last_seen_at: new Date().toISOString() },
      { channel_id: 7, name: '可疑渠道', ip: '203.0.113.9', region: 'JP', success: 1, failure: 6, statuses: { '502': 6 }, avg_latency_ms: 2400, avg_first_token_ms: 0, last_seen_at: new Date().toISOString() },
      { channel_id: 102, name: '', ip: '192.0.2.8', region: 'US', success: 0, failure: 3, statuses: { '503': 3 }, avg_latency_ms: 1200, avg_first_token_ms: 0, last_seen_at: new Date().toISOString() },
    ],
  });
});

after(async () => {
  await server?.close();
  if (session) Object.defineProperty(globalThis, 'sessionStorage', session);
  else delete globalThis.sessionStorage;
});

const render = (isOwner) => {
  // useMe wins over the auth store, so seed the shared query cache.
  queryClient.setQueryData(['me'], { ...owner, isOwner });
  return renderToStaticMarkup(
    createElement(
      QueryClientProvider,
      { client: queryClient },
      createElement(I18nextProvider, { i18n }, createElement(ProxyIPStatsPanel))
    )
  );
};

test('IP statistics panel lists failing exits first without channel IDs or deleted rows', () => {
  const markup = render(true);
  assert.match(markup, /渠道与出口 IP/);
  assert.match(markup, /可疑渠道/);
  assert.match(markup, /203\.0\.113\.9/);
  assert.ok(markup.indexOf('可疑渠道') < markup.indexOf('稳定渠道'), 'a failing exit is listed first');
  assert.match(markup, /2\.4 s/);
  assert.doesNotMatch(markup, /#7|#9|#102|已删除渠道|192\.0\.2\.8/);

  assert.equal(render(false), '', 'non-owners get no panel at all');
});
