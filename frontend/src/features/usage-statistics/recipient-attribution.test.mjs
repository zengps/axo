import assert from 'node:assert/strict';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { readFileSync } from 'node:fs';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createServer } from 'vite';

// Offline component and hook tests: no application server, browser, or live API.
test('recipient attribution preserves labels, unknown users, and owner/project boundaries', async (suite) => {
  const server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../', import.meta.url)),
    resolve: { alias: [
      { find: '@/stores/projectStore', replacement: 'virtual:recipient-test-project-context' },
      { find: '@', replacement: fileURLToPath(new URL('../../', import.meta.url)) },
    ] },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
    plugins: [{
      name: 'recipient-test-project-context',
      resolveId(id) { if (id === 'virtual:recipient-test-project-context') return '\0recipient-test-project-context'; },
      load(id) {
        if (id === '\0recipient-test-project-context') {
          return 'let projectId = null; export const useSelectedProjectId = () => projectId; export function setTestProjectId(value) { projectId = value; }';
        }
      },
    }],
  });
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async () => { throw new Error('Live requests are forbidden in recipient tests'); };
  try {
    const { createApiKeyInputSchema, createApiKeyInputSchemaFactory, updateApiKeyInputSchema, updateApiKeyInputSchemaFactory, apiKeySchema } = await server.ssrLoadModule('/src/features/apikeys/data/schema.ts');
    const { RequestCaller } = await server.ssrLoadModule('/src/features/requests/components/request-caller.tsx');
    const { RecipientUsageTable } = await server.ssrLoadModule('/src/features/usage-statistics/components/recipient-usage-table.tsx');
    const { useUsageStatsByRecipient } = await server.ssrLoadModule('/src/features/usage-statistics/data/usage-stats.ts');
    const { useRequests, useRequest } = await server.ssrLoadModule('/src/features/requests/data/requests.ts');
    const { setTestProjectId } = await server.ssrLoadModule('virtual:recipient-test-project-context');
    const i18n = createInstance();
    const resources = {};
    for (const language of ['en', 'zh-CN']) {
      resources[language] = { translation: Object.assign({}, ...['base', 'requests', 'apikeys'].map((name) =>
        JSON.parse(readFileSync(new URL(`../../locales/${language}/${name}.json`, import.meta.url), 'utf8')))) };
    }
    await i18n.init({ lng: 'en', keySeparator: false, resources });
    const render = (component, props) => renderToStaticMarkup(createElement(I18nextProvider, { i18n }, createElement(component, props)));

    await suite.test('creation and editing trim notes, distinguish clear from omission and reject non-printable/overlong input', () => {
      for (const schema of [createApiKeyInputSchema, createApiKeyInputSchemaFactory((key) => key), updateApiKeyInputSchema, updateApiKeyInputSchemaFactory((key) => key)]) {
        assert.equal(schema.parse({ name: 'test', recipientLabel: '  张三-唯一编号  ' }).recipientLabel, '张三-唯一编号');
        assert.equal(schema.parse({ name: 'test', recipientLabel: '   ' }).recipientLabel, '');
        assert.equal(schema.parse({ name: 'test' }).recipientLabel, undefined);
        assert.equal(schema.safeParse({ name: 'test', recipientLabel: '𠮷'.repeat(64) }).success, true);
        for (const recipientLabel of ['𠮷'.repeat(65), 'a\n', '\tname', 'a\u0000b', 'a\u200bb', 'a\u2028b', 'a\ue000b']) {
          assert.equal(schema.safeParse({ name: 'test', recipientLabel }).success, false, JSON.stringify(recipientLabel));
        }
      }
      assert.equal(apiKeySchema.partial().parse({ recipientLabel: '张三' }).recipientLabel, '张三');
      assert.equal(apiKeySchema.partial().parse({ recipientLabel: null }).recipientLabel, null);
    });

    await suite.test('caller shows the user note and key compactly while keeping the creator in audit details', () => {
      const visibleText = (markup) => markup.replace(/<[^>]*>/g, '');
      const request = { source: 'api', apiKey: { name: 'Laptop key', recipientLabel: '张三-001', user: { firstName: 'Audit', lastName: 'Owner' } } };
      const labelled = render(RequestCaller, { request });
      assert.equal(visibleText(labelled), '张三-001·Laptop key');
      assert.match(labelled, /title="User note: 张三-001\nLaptop key\nCreated by: Audit Owner/);
      const detailed = visibleText(render(RequestCaller, { request, detailed: true }));
      assert.match(detailed, /Created by: Audit Owner/);
      assert.match(detailed, /Requests validate the key, not the person using it/);
      const local = visibleText(render(RequestCaller, { request: { ...request, source: 'playground' } }));
      assert.doesNotMatch(local, /张三-001|Audit Owner|Laptop key/);
    });

    await suite.test('keys without a user note show only the key name, never invent a person, and retain full audit information', () => {
      const visibleText = (markup) => markup.replace(/<[^>]*>/g, '');
      for (const name of ['omp', 'Shared sample model key']) {
        const request = { source: 'api', apiKey: { name, recipientLabel: null, user: { firstName: 'sample-owner' } } };
        const markup = render(RequestCaller, { request });
        assert.equal(visibleText(markup), name);
        assert.match(markup, /class="[^"]*truncate/);
        assert.match(markup, /title="No user noted\n/);
        assert.ok(markup.includes(`\n${name}\nCreated by: sample-owner`));
        assert.match(markup, /No user note is set\. This does not tell us who used the key, whether it was shared, or whether the creator used it/);
        const detailed = visibleText(render(RequestCaller, { request, detailed: true }));
        assert.match(detailed, /Created by: sample-owner/);
        assert.match(detailed, /No user note is set\. This does not tell us who used the key, whether it was shared, or whether the creator used it/);
      }
      assert.equal(visibleText(render(RequestCaller, { request: { source: 'api' } })), 'No user noted');
      assert.equal(visibleText(render(RequestCaller, { request: { source: 'api', apiKey: { name: 'omp' } } })), 'omp');
    });

    await suite.test('only the dedicated omp key may show its real creator account, without changing user-note attribution', () => {
      const visibleText = (markup) => markup.replace(/<[^>]*>/g, '');
      const apiKey = { name: 'omp', recipientLabel: null, user: { email: ' sample-owner ', firstName: '示例账号' } };
      const request = { source: 'api', apiKey };
      const markup = render(RequestCaller, { request });
      assert.equal(visibleText(markup), 'sample-owner·omp');
      assert.match(markup, /title="No user noted/);
      assert.match(markup, /Created by: sample-owner/);
      assert.match(markup, /the creator is not necessarily the person using it/);
      assert.match(visibleText(render(RequestCaller, { request, detailed: true })), /No user note is filled in/);
      for (const name of ['Shared sample model key', 'OMP', 'omp shared']) {
        assert.equal(visibleText(render(RequestCaller, { request: { ...request, apiKey: { ...apiKey, name } } })), name);
      }
      assert.equal(visibleText(render(RequestCaller, { request: { ...request, apiKey: { ...apiKey, recipientLabel: '朋友01' } } })), '朋友01·omp');
      assert.equal(visibleText(render(RequestCaller, { request: { ...request, apiKey: { ...apiKey, user: { firstName: '示例账号' } } } })), 'omp');
      assert.equal(apiKey.recipientLabel, null);
    });

    await suite.test('list, detail, and polling queries request creator accounts only for authorized owners', async () => {
      const denyLiveFetch = globalThis.fetch;
      try {
        for (const [isOwner, isProjectOwner, scopes, canViewKey, canViewCreator] of [
          [true, false, [], true, true],
          [false, true, [], true, true],
          [false, false, ['*'], true, false],
          [false, false, ['read_api_keys', 'read_users'], true, false],
          [false, false, [], false, false],
        ]) {
          for (const mode of ['list', 'detail', 'polling']) {
            const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
            try {
              setTestProjectId('project-a');
              client.setQueryData(['me'], { isOwner, scopes, projects: [{ projectID: 'project-a', isOwner: isProjectOwner, scopes: [] }] });
              const record = {
                id: 'request-a', createdAt: '2026-11-01T00:00:00Z', updatedAt: '2026-11-01T00:00:00Z',
                source: 'api', modelID: 'test-model', status: mode === 'polling' ? 'processing' : 'completed', stream: false,
                ...(canViewKey ? { apiKey: { name: 'omp', recipientLabel: null, ...(canViewCreator ? { user: { email: 'sample-owner', firstName: '示例账号' } } : {}) } } : {}),
              };
              let captured;
              globalThis.fetch = async (url, options) => {
                assert.equal(url, '/admin/graphql');
                captured = JSON.parse(options.body);
                const data = mode === 'list'
                  ? { requests: { edges: [{ node: record, cursor: 'cursor-a' }], pageInfo: { hasNextPage: false, hasPreviousPage: false }, totalCount: 1 } }
                  : { node: record };
                return new Response(JSON.stringify({ data }), { headers: { 'Content-Type': 'application/json' } });
              };
              function Probe() {
                if (mode === 'list') useRequests(undefined, { enabled: false });
                else useRequest('request-a', { enabled: false });
                return null;
              }
              renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(I18nextProvider, { i18n }, createElement(Probe))));
              const query = client.getQueryCache().find({ queryKey: [mode === 'list' ? 'requests' : 'request'], exact: false });
              assert.ok(query);
              if (mode === 'polling') client.setQueryData(query.queryKey, record);
              const result = await query.options.queryFn({ queryKey: query.queryKey });
              assert.equal(/\bapiKey\s*\{/.test(captured.query), canViewKey);
              assert.equal(/\buser\s*\{/.test(captured.query), canViewCreator);
              assert.equal(/\bemail\b/.test(captured.query), canViewCreator);
              const parsed = mode === 'list' ? result.edges[0].node : result;
              assert.equal(parsed.apiKey?.user?.email, canViewCreator ? 'sample-owner' : undefined);
              assert.equal(render(RequestCaller, { request: parsed }).replace(/<[^>]*>/g, ''), canViewCreator ? 'sample-owner·omp' : canViewKey ? 'omp' : 'No user noted');
            } finally { client.clear(); }
          }
        }
      } finally { globalThis.fetch = denyLiveFetch; }
    });

    await suite.test('table keeps failed-only and no-user-note rows, all notes, exact counts, and localized states', async () => {
      const props = { isLoading: false, isFetching: false, error: null, onRetry() {}, currencyCode: 'USD', locale: 'en-US' };
      const data = [
        { recipientLabel: 'Failed-only', requestCount: 3, totalTokens: 0, totalCost: 0 },
        { recipientLabel: null, requestCount: 2, totalTokens: 1200, totalCost: 1.5 },
        ...Array.from({ length: 11 }, (_, index) => ({ recipientLabel: `Person-${index}`, requestCount: 1, totalTokens: 1, totalCost: 0 })),
      ];
      const markup = render(RecipientUsageTable, { ...props, data });
      assert.match(markup, /Failed-only/);
      assert.match(markup, /Person-10/);
      assert.match(markup, /No user noted/);
      assert.match(markup, /Keys with no user note appear as/);
      assert.match(markup, /A blank note does not tell us who used the key or whether it was shared/);
      assert.match(markup, />16<.*>1,211<.*\$1\.50/s);
      assert.match(markup, /\$0\.00/);
      assert.match(render(RecipientUsageTable, { ...props, data: [] }), /No ordinary API requests/);
      assert.match(render(RecipientUsageTable, { ...props, isLoading: true }), /role="status"/);
      const failed = render(RecipientUsageTable, { ...props, data, error: new Error('Denied') });
      assert.match(failed, /role="alert"/);
      assert.match(failed, /Retry/);
      assert.doesNotMatch(failed, /Failed-only/);
      await i18n.changeLanguage('zh-CN');
      assert.match(render(RecipientUsageTable, { ...props, data }), /请求数（含失败）/);
      assert.match(render(RecipientUsageTable, { ...props, data }), /未填写使用人备注的密钥会显示为“未填写使用人”/);
      assert.match(render(RecipientUsageTable, { ...props, data }), /备注为空不能说明实际使用人，也不能据此判断密钥是否由多人共用/);
      const caller = render(RequestCaller, { request: { source: 'api', apiKey: { recipientLabel: '张三' } } });
      assert.equal(caller.replace(/<[^>]*>/g, ''), '张三');
      assert.match(caller, /title="使用人备注：张三/);
      await i18n.changeLanguage('en');
    });

    await suite.test('recipient query is disabled for non-system owners and missing projects, with project and window isolated', () => {
      const timeWindow = 'custom:2026-11-01T00:00:00Z,2026-11-02T00:00:00Z';
      for (const [isOwner, projectId, enabled] of [[false, 'project-a', false], [true, null, false], [true, 'project-a', true], [true, 'project-b', true]]) {
        const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
        try {
          client.setQueryData(['me'], { isOwner, scopes: ['*'], projects: [{ projectID: 'project-a', isOwner: true, scopes: ['*'] }] });
          setTestProjectId(projectId);
          function Probe() { useUsageStatsByRecipient(timeWindow); return null; }
          renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(Probe)));
          const query = client.getQueryCache().find({ queryKey: ['usageStatsByRecipient', projectId, timeWindow], exact: true });
          assert.ok(query);
          assert.equal(query.options.enabled, enabled);
        } finally { client.clear(); }
      }
    });
  } finally {
    globalThis.fetch = originalFetch;
    await server.close();
  }
});
