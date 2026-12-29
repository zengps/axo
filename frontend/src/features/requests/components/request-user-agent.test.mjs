import assert from 'node:assert/strict';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { readFileSync } from 'node:fs';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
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
after(async () => { await server?.close(); });

test('inbound User-Agent displays the recorded value, full title and copy action, or a dash when absent', async () => {
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async () => { throw new Error('Live requests are forbidden in User-Agent tests'); };
  try {
    const { RequestUserAgent } = await server.ssrLoadModule('/src/features/requests/components/request-user-agent.tsx');
    const { TooltipProvider } = await server.ssrLoadModule('/src/components/ui/tooltip.tsx');
    const i18n = createInstance();
    const resources = {};
    for (const language of ['en', 'zh-CN']) {
      resources[language] = { translation: JSON.parse(readFileSync(new URL(`../../../locales/${language}/requests.json`, import.meta.url), 'utf8')) };
    }
    await i18n.init({ lng: 'en', keySeparator: false, resources });
    const render = (value) => renderToStaticMarkup(createElement(I18nextProvider, { i18n },
      createElement(TooltipProvider, null, createElement(RequestUserAgent, { value }))));
    const ua = 'omp/1.0 (Windows NT 10.0; Win64; x64) ' + 'long-client-detail/'.repeat(20);
    const markup = render(ua);
    assert.ok(markup.includes(`title="${ua}"`));
    assert.ok(markup.includes(`>${ua}</span>`));
    assert.match(markup, /class="[^"]*truncate/);
    assert.match(markup, /aria-label="Copy User-Agent"/);
    for (const missing of [null, undefined, '']) {
      assert.equal(render(missing).replace(/<[^>]*>/g, ''), '—');
      assert.doesNotMatch(render(missing), /button|omp/);
    }
    await i18n.changeLanguage('zh-CN');
    assert.match(render(ua), /aria-label="复制 User-Agent"/);
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test('column settings and reloads select only the optional User-Agent scalar on the scoped list and its refreshes', async () => {
  const { useRequestColumnVisibility } = await server.ssrLoadModule('/src/features/requests/components/use-request-column-visibility.ts');
  const { useRequests } = await server.ssrLoadModule('/src/features/requests/data/requests.ts');
  const i18n = createInstance();
  await i18n.init({ lng: 'en', resources: {} });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  const originalWindow = globalThis.window;
  const originalFetch = globalThis.fetch;
  const projectId = 'gid://axonhub/Project/7';
  const queries = [];
  let refetch;
  function List({ includeUserAgent }) {
    ({ refetch } = useRequests({ first: 20 }, { projectId, enabled: false, includeUserAgent }));
    return null;
  }
  function ColumnSettings({ toggle }) {
    const { columnVisibility, onColumnVisibilityChange } = useRequestColumnVisibility();
    if (toggle !== undefined && columnVisibility.userAgent !== toggle) {
      // Apply a menu change on the offline render; no DOM, app or timers needed.
      onColumnVisibilityChange((prev) => ({ ...prev, userAgent: toggle }));
      return null;
    }
    return createElement(List, { includeUserAgent: columnVisibility.userAgent === true });
  }
  try {
    globalThis.fetch = async (url, { body, headers }) => {
      assert.equal(url, '/admin/graphql');
      const { operationName, query, variables } = JSON.parse(body);
      assert.equal(operationName, 'GetRequests');
      assert.equal(headers['X-Project-ID'], projectId);
      assert.equal(variables.where.projectID, projectId);
      assert.doesNotMatch(query, /\b(?:requestHeaders|requestBody|responseBody|responseChunks)\b/);
      const show = /\buserAgent\b/.test(query);
      queries.push(show);
      const node = {
        id: 'request-a', createdAt: '2026-11-01T12:00:00Z', updatedAt: '2026-11-01T12:00:00Z',
        modelID: 'example', source: 'api', status: 'completed', stream: false, ...(show ? { userAgent: 'inbound/7' } : {}),
      };
      const requests = { edges: [{ node, cursor: 'a' }], pageInfo: { hasNextPage: false, hasPreviousPage: false }, totalCount: 1 };
      return Response.json({ data: { requests } });
    };
    for (const [overrides, toggle, expected] of [
      [null, undefined, false], [{ caller: true }, true, true], [{ userAgent: true }, undefined, true],
      [{ userAgent: true }, false, false], [{ userAgent: false }, undefined, false],
    ]) {
      globalThis.window = { localStorage: { getItem: (key) => key === 'requests-table-column-visibility' && overrides
        ? JSON.stringify({ v: 6, overrides }) : null } };
      renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(I18nextProvider, { i18n }, createElement(ColumnSettings, { toggle }))));
      const { data } = await refetch({ throwOnError: true });
      assert.equal(queries.at(-1), expected);
      assert.equal(data.edges[0].node.userAgent, expected ? 'inbound/7' : undefined);
    }
    assert.equal(queries.length, 5);
    assert.equal(client.getQueryCache().findAll({ queryKey: ['requests'] }).length, 2, 'hidden and visible projections must not share a cache entry');
  } finally {
    globalThis.fetch = originalFetch;
    if (originalWindow === undefined) delete globalThis.window;
    else globalThis.window = originalWindow;
    client.clear();
  }
});

