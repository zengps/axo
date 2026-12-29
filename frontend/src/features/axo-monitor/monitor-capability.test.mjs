import assert from 'node:assert/strict';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider, defaultScheduler, notifyManager } from '@tanstack/react-query';
import { Navigate } from '@tanstack/react-router';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

test('monitor access and opening an unconfigured instance', async (t) => {
  const server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  const client = new QueryClient();
  try {
    const { Route } = await server.ssrLoadModule('/src/routes/_authenticated/monitor/index.tsx');
    const { default: MonitorPage } = await server.ssrLoadModule('/src/features/axo-monitor/index.tsx');
    // Inspect the actual first-render branch without mounting a page or starting a probe/query.
    function RouteDecision() {
      const result = Route.options.component();
      if (result === null) return 'pending';
      if (result.type === MonitorPage) return 'monitor';
      assert.equal(result.type, Navigate);
      assert.equal(result.props.to, '/');
      assert.equal(result.props.replace, true);
      return 'home';
    }
    const render = () => renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(RouteDecision)));
    assert.equal(render(), 'pending');
    client.setQueryData(['me'], { isOwner: true });
    for (const [capabilities, expected] of [[undefined, 'home'], [{}, 'home'], [{ monitor: false }, 'home'], [{ monitor: 'true' }, 'home'], [{ monitor: true }, 'monitor']]) {
      client.setQueryData(['systemStatus'], { isInitialized: true, ...(capabilities && { capabilities }) });
      assert.equal(render(), expected);
    }
    client.setQueryData(['me'], { isOwner: false, scopes: ['read_channels', '*'] });
    assert.equal(render(), 'home', 'even a capable instance requires the system owner');

    await t.test('mounting the real empty-page consumer performs only same-origin catalog/list GETs', async (t) => {
      const calls = [];
      const catalog = { channels: [], timezone: 'UTC', default_question: '', default_answer: '' };
      t.mock.method(globalThis, 'fetch', async (url, { method }) => {
        calls.push([method, url]);
        if (method === 'GET' && url === '/admin/axo/monitor/targets') return Response.json(catalog);
        if (method === 'GET' && url === '/admin/axo/monitor/tasks') return Response.json([]);
        throw new Error('Unexpected request; no real network is available to this test');
      });
      const i18n = createInstance();
      await i18n.init({ lng: 'en', resources: {} });
      // Mount the page's hooks/effects without a browser, timers driving probes, or an app server.
      // Render its full markup with the resulting cache to check what the owner actually sees.
      const document = new EventTarget();
      const window = Object.assign(new EventTarget(), { document, HTMLIFrameElement: class {} });
      document.defaultView = window;
      const originals = Object.getOwnPropertyDescriptors(globalThis);
      const globals = { window, IS_REACT_ACT_ENVIRONMENT: true };
      for (const [key, value] of Object.entries(globals)) Object.defineProperty(globalThis, key, { configurable: true, value });
      notifyManager.setScheduler(queueMicrotask);
      const root = createRoot(Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: document }));
      const page = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
      const wrap = (component) => createElement(QueryClientProvider, { client: page }, createElement(I18nextProvider, { i18n }, createElement(component)));
      function MountPage() { MonitorPage(); return null; }
      try {
        await act(async () => root.render(wrap(MountPage)));
        const html = renderToStaticMarkup(wrap(MonitorPage));
        assert.match(html, /No monitor tasks/);
        assert.match(html, /Create task \(starts OFF\)/);
        assert.deepEqual(calls.sort(), [['GET', '/admin/axo/monitor/targets'], ['GET', '/admin/axo/monitor/tasks']]);
        assert.equal(page.getMutationCache().getAll().length, 0);
      } finally {
        await act(async () => root.unmount());
        page.clear();
        notifyManager.setScheduler(defaultScheduler);
        for (const key of Object.keys(globals)) {
          if (originals[key]) Object.defineProperty(globalThis, key, originals[key]);
          else delete globalThis[key];
        }
      }
    });
  } finally {
    client.clear();
    await server.close();
  }
});
