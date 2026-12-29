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

test('model column renders requested -> executed model inline in the same column across routing, retries, ordering, and permissions', async () => {
  const {
    MODEL_ID_COLUMN,
    RequestModelCell,
    resolveRequestModelDisplay,
    useRequestsColumns,
  } = await server.ssrLoadModule('/src/features/requests/components/requests-columns.tsx');
  const { TooltipContent, TooltipProvider } = await server.ssrLoadModule('/src/components/ui/tooltip.tsx');
  const { useAuthStore } = await server.ssrLoadModule('/src/stores/authStore.ts');

  const enRequests = JSON.parse(readFileSync(fileURLToPath(new URL('../../../locales/en/requests.json', import.meta.url)), 'utf8'));
  const zhRequests = JSON.parse(readFileSync(fileURLToPath(new URL('../../../locales/zh-CN/requests.json', import.meta.url)), 'utf8'));
  const i18n = createInstance();
  await i18n.init({
    lng: 'en',
    keySeparator: false,
    interpolation: { escapeValue: false },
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
    throw new Error(`Unexpected live fetch in model cell test: ${url}`);
  };

  const viewer = { id: 'viewer-model', email: 'viewer@test', isOwner: false, scopes: ['read_channels'], projects: [] };
  const initialState = useAuthStore.getInitialState();
  const originalInitialAuth = initialState.auth;

  const wrap = (node) =>
    createElement(
      QueryClientProvider,
      { client },
      createElement(
        I18nextProvider,
        { i18n },
        createElement(RouterContextProvider, { router }, createElement(TooltipProvider, null, node)),
      ),
    );

  try {
    useAuthStore.getState().auth.setAccessToken('test-token');
    useAuthStore.getState().auth.setUser(viewer);
    initialState.auth = { ...originalInitialAuth, accessToken: 'test-token', user: viewer };
    client.setQueryData(['me'], viewer);

    const getModelColumn = (waitingRequests) => {
      let columns;
      function ColumnsProbe() {
        columns = useRequestsColumns({ waitingRequests });
        return null;
      }
      renderToStaticMarkup(wrap(createElement(ColumnsProbe)));
      const modelColumns = columns.filter((col) => col.id === MODEL_ID_COLUMN || col.id?.toLowerCase().includes('model'));
      assert.equal(modelColumns.length, 1, 'must stay within the existing modelID column without adding a separate column');
      assert.equal(modelColumns[0].id, MODEL_ID_COLUMN);
      assert.equal(modelColumns[0].enableHiding, false);
      return modelColumns[0];
    };

    const inspectModel = (request, waitingRequests) => {
      const column = getModelColumn(waitingRequests);
      const accessorValue = column.accessorFn(request, 0);
      const cellHtml = renderToStaticMarkup(wrap(column.cell({ row: { original: request } })));

      let renderedTree = null;
      function TooltipProbe() {
        renderedTree = RequestModelCell({ request, waitingRequests });
        return null;
      }
      renderToStaticMarkup(wrap(createElement(TooltipProbe)));
      const firstLineTree = renderedTree?.props?.children?.[0];
      const tooltipContent = findElement(firstLineTree, (el) => el.type === TooltipContent);
      const tooltipHtml = tooltipContent ? renderToStaticMarkup(wrap(tooltipContent.props.children)) : '';

      return { accessorValue, cellHtml, tooltipHtml };
    };

    // 1. Same alias (`any`) routed to different channels displays each request's actual executed model directly
    const anyNeon = inspectModel({
      id: 'gid://axonhub/Request/701',
      modelID: 'any',
      status: 'completed',
      format: 'anthropic/messages',
      reasoningEffort: 'high',
      executions: {
        totalCount: 1,
        edges: [
          {
            node: {
              id: 'gid://axonhub/RequestExecution/1',
              createdAt: '2026-12-18T10:00:01Z',
              modelID: 'gemini-4-neon',
              status: 'completed',
              format: 'openai/responses',
              reasoningEffort: 'high',
              reasoningEffortSource: 'fixed',
              channel: { id: 'gid://axonhub/Channel/99', name: 'NeonA' },
            },
          },
        ],
      },
    });
    const anyAstra = inspectModel({
      id: 'gid://axonhub/Request/702',
      modelID: 'any',
      status: 'completed',
      format: 'anthropic/messages',
      executions: {
        totalCount: 1,
        edges: [
          {
            node: {
              id: 'gid://axonhub/RequestExecution/2',
              createdAt: '2026-12-18T10:00:02Z',
              modelID: 'gpt-6.3-astra',
              status: 'completed',
              format: 'openai/responses',
              channel: { id: 'gid://axonhub/Channel/117', name: 'OpenAstra' },
            },
          },
        ],
      },
    });
    assert.equal(anyNeon.accessorValue, 'any');
    assert.match(anyNeon.cellHtml, /data-mapped="true"/);
    assert.match(anyNeon.cellHtml, /data-requested-model="any"/);
    assert.match(anyNeon.cellHtml, /data-executed-model="gemini-4-neon"/);
    assert.match(anyNeon.cellHtml, />any<.*→.*>gemini-4-neon</);
    assert.doesNotMatch(anyNeon.cellHtml, /tabler-icon-arrows-join-2/);
    assert.match(anyNeon.tooltipHtml, /Requested Model ID.*>any</);
    assert.match(anyNeon.tooltipHtml, /Executed Model ID.*>gemini-4-neon</);
    assert.doesNotMatch(anyNeon.tooltipHtml, /Retry Process/);

    assert.match(anyAstra.cellHtml, /data-executed-model="gpt-6\.3-astra"/);
    assert.match(anyAstra.cellHtml, />any<.*→.*>gpt-6\.3-astra</);

    // 2. Retry failover across models: picks final winning model regardless of ASC/DESC edge order, same-ms tie, or leading null node
    const failoverAsc = {
      id: 'gid://axonhub/Request/703',
      modelID: 'any',
      status: 'completed',
      format: 'anthropic/messages',
      executions: {
        totalCount: 3,
        edges: [
          { node: null },
          {
            node: {
              id: 'gid://axonhub/RequestExecution/100',
              createdAt: '2026-12-18T10:00:01.000Z',
              modelID: 'gpt-6.3-astra',
              status: 'failed',
              format: 'openai/responses',
              reasoningEffort: 'low',
              reasoningEffortSource: 'passthrough',
              channel: { id: 'gid://axonhub/Channel/42', name: 'FirstFail' },
            },
          },
          {
            node: {
              id: 'gid://axonhub/RequestExecution/101',
              createdAt: '2026-12-18T10:00:01.000Z',
              modelID: 'gemini-4-neon-cc-format',
              status: 'failed',
              format: 'anthropic/messages',
              channel: { id: 'gid://axonhub/Channel/2', name: 'SecondFail' },
            },
          },
          {
            node: {
              id: 'gid://axonhub/RequestExecution/102',
              createdAt: '2026-12-18T10:00:05.000Z',
              modelID: 'gemini-4-neon',
              status: 'completed',
              format: 'gemini/contents',
              reasoningEffort: 'xhigh',
              reasoningEffortSource: 'fixed',
              channel: { id: 'gid://axonhub/Channel/96', name: 'FinalWin' },
            },
          },
        ],
      },
    };
    const failoverDesc = {
      ...failoverAsc,
      executions: { ...failoverAsc.executions, edges: [...failoverAsc.executions.edges].reverse() },
    };
    for (const req of [failoverAsc, failoverDesc]) {
      const res = inspectModel(req);
      assert.match(res.cellHtml, /data-mapped="true"/);
      assert.match(res.cellHtml, /data-executed-model="gemini-4-neon"/);
      assert.match(res.cellHtml, />any<.*→.*>gemini-4-neon</);
      assert.match(res.cellHtml, /tabler-icon-arrows-join-2/, 'distinct attempt models must signal retry model change');
      // Outbound protocol & effort stay synchronized with finalExecution rather than edges[0]
      assert.match(res.cellHtml, /Fixed by the channel for this attempt: xhigh/);
      assert.match(res.cellHtml, /converted from inbound \(gemini\/contents\)/);
      // Tooltip lists attempts newest-first with status, model, and channel
      assert.match(res.tooltipHtml, /Retry Process/);
      const idxFinal = res.tooltipHtml.indexOf('FinalWin');
      const idxSecond = res.tooltipHtml.indexOf('SecondFail');
      const idxFirst = res.tooltipHtml.indexOf('FirstFail');
      assert.ok(idxFinal >= 0 && idxSecond > idxFinal && idxFirst > idxSecond);
      assert.match(res.tooltipHtml, /bg-green-100 text-green-800[^>]*>Completed</);
      assert.match(res.tooltipHtml, /bg-red-100 text-red-800[^>]*>Failed</);
    }

    // 3. In-flight lifecycle: 0 executions -> processing attempt #1 -> recovering wait -> processing attempt #2 (route switched)
    const preAttempt = inspectModel({
      id: 'gid://axonhub/Request/704',
      modelID: 'any',
      status: 'processing',
      executions: { totalCount: 0, edges: [] },
    });
    assert.doesNotMatch(preAttempt.cellHtml, /→|data-mapped/);
    assert.match(preAttempt.cellHtml, />any</);
    assert.equal(preAttempt.tooltipHtml, '');

    const attempt1Processing = inspectModel({
      id: 'gid://axonhub/Request/704',
      modelID: 'any',
      status: 'processing',
      executions: {
        totalCount: 1,
        edges: [
          {
            node: {
              id: 'gid://axonhub/RequestExecution/201',
              createdAt: '2026-12-18T10:01:00Z',
              modelID: 'gpt-6.3-astra',
              status: 'processing',
              channel: { id: 'gid://axonhub/Channel/10', name: 'ChA' },
            },
          },
        ],
      },
    });
    assert.match(attempt1Processing.cellHtml, />any<.*→.*>gpt-6\.3-astra</);

    const recoveringAfterFail = inspectModel(
      {
        id: 'gid://axonhub/Request/704',
        modelID: 'any',
        status: 'processing',
        executions: {
          totalCount: 1,
          edges: [
            {
              node: {
                id: 'gid://axonhub/RequestExecution/201',
                createdAt: '2026-12-18T10:01:00Z',
                modelID: 'gpt-6.3-astra',
                status: 'failed',
                channel: { id: 'gid://axonhub/Channel/10', name: 'ChA' },
              },
            },
          ],
        },
      },
      { 704: 'recovering' },
    );
    assert.match(recoveringAfterFail.cellHtml, />any<.*→.*>gpt-6\.3-astra</);
    assert.match(recoveringAfterFail.tooltipHtml, /Retry Process/);
    assert.match(recoveringAfterFail.tooltipHtml, /bg-red-100 text-red-800[^>]*>Failed</);

    const attempt2Switched = inspectModel({
      id: 'gid://axonhub/Request/704',
      modelID: 'any',
      status: 'processing',
      executions: {
        totalCount: 2,
        edges: [
          {
            node: {
              id: 'gid://axonhub/RequestExecution/202',
              createdAt: '2026-12-18T10:01:05Z',
              modelID: 'gemini-4-neon',
              status: 'processing',
              channel: { id: 'gid://axonhub/Channel/99', name: 'ChB' },
            },
          },
          {
            node: {
              id: 'gid://axonhub/RequestExecution/201',
              createdAt: '2026-12-18T10:01:00Z',
              modelID: 'gpt-6.3-astra',
              status: 'failed',
              channel: { id: 'gid://axonhub/Channel/10', name: 'ChA' },
            },
          },
        ],
      },
    });
    assert.match(attempt2Switched.cellHtml, /data-executed-model="gemini-4-neon"/);
    assert.match(attempt2Switched.cellHtml, />any<.*→.*>gemini-4-neon</);
    assert.match(attempt2Switched.cellHtml, /tabler-icon-arrows-join-2/);
    assert.match(attempt2Switched.tooltipHtml, /bg-blue-100 text-blue-800[^>]*>Processing</);
    assert.match(attempt2Switched.tooltipHtml, /bg-red-100 text-red-800[^>]*>Failed</);

    // 4. Completed request whose execution row remained `processing` (stream persistence lag/error) still shows executed model
    const staleExecCompleted = inspectModel({
      id: 'gid://axonhub/Request/705',
      modelID: 'any',
      status: 'completed',
      executions: {
        totalCount: 1,
        edges: [
          {
            node: {
              id: 'gid://axonhub/RequestExecution/301',
              createdAt: '2026-12-18T10:02:00Z',
              modelID: 'gemini-4-neon',
              status: 'processing',
            },
          },
        ],
      },
    });
    assert.match(staleExecCompleted.cellHtml, />any<.*→.*>gemini-4-neon</);
    assert.doesNotMatch(staleExecCompleted.tooltipHtml, /Processing/);

    // 5. Direct request that failed on a mapped model and succeeded back on the requested model must NOT falsely show `-> failedModel`
    const retriedBackToDirect = inspectModel({
      id: 'gid://axonhub/Request/706',
      modelID: 'gemini-4-neon',
      status: 'completed',
      executions: {
        totalCount: 2,
        edges: [
          {
            node: {
              id: 'gid://axonhub/RequestExecution/401',
              createdAt: '2026-12-18T10:03:00Z',
              modelID: 'gemini-4-neon-cc-format',
              status: 'failed',
            },
          },
          {
            node: {
              id: 'gid://axonhub/RequestExecution/402',
              createdAt: '2026-12-18T10:03:04Z',
              modelID: 'gemini-4-neon',
              status: 'completed',
            },
          },
        ],
      },
    });
    assert.match(retriedBackToDirect.cellHtml, /data-mapped="false"/);
    assert.doesNotMatch(retriedBackToDirect.cellHtml, /→|gemini-4-neon-cc-format/);
    assert.match(retriedBackToDirect.cellHtml, />gemini-4-neon</);
    assert.match(retriedBackToDirect.cellHtml, /tabler-icon-arrows-join-2/);
    assert.match(retriedBackToDirect.tooltipHtml, /gemini-4-neon-cc-format/);

    // 6. Direct unmapped single attempt renders plain text without redundant arrow or tooltip
    const directSingle = inspectModel({
      id: 'gid://axonhub/Request/707',
      modelID: 'gemini-4-neon',
      status: 'completed',
      executions: {
        totalCount: 1,
        edges: [
          {
            node: {
              id: 'gid://axonhub/RequestExecution/501',
              createdAt: '2026-12-18T10:04:00Z',
              modelID: 'gemini-4-neon',
              status: 'completed',
            },
          },
        ],
      },
    });
    assert.doesNotMatch(directSingle.cellHtml, /→|data-mapped|tabler-icon-arrows-join-2/);
    assert.match(directSingle.cellHtml, />gemini-4-neon</);
    assert.equal(directSingle.tooltipHtml, '');

    // 7. Latest execution missing modelID must not attribute an older execution's model to the final attempt
    const missingFinalModel = resolveRequestModelDisplay({
      modelID: 'any',
      executions: {
        totalCount: 2,
        edges: [
          { node: { id: 'gid://axonhub/RequestExecution/601', createdAt: '2026-12-18T10:05:00Z', modelID: 'gpt-6.3-astra', status: 'failed' } },
          { node: { id: 'gid://axonhub/RequestExecution/602', createdAt: '2026-12-18T10:05:05Z', modelID: '', status: 'completed' } },
        ],
      },
    });
    assert.equal(missingFinalModel.executedModel, null);
    assert.equal(missingFinalModel.isMapped, false);
    assert.equal(missingFinalModel.hasDistinctAttemptModels, true);

    // 8. Native-turn compact followed by continuation picks continuation; truncated totalCount and null channel permission work cleanly
    const compactThenContinue = inspectModel({
      id: 'gid://axonhub/Request/708',
      modelID: 'gpt',
      status: 'completed',
      format: 'openai/responses',
      executions: {
        totalCount: 14,
        edges: [
          {
            node: {
              id: 'gid://axonhub/RequestExecution/702',
              createdAt: '2026-12-18T10:06:05Z',
              modelID: 'gpt-6.3-astra',
              status: 'completed',
              format: 'openai/responses',
              channel: null,
            },
          },
          {
            node: {
              id: 'gid://axonhub/RequestExecution/701',
              createdAt: '2026-12-18T10:06:01Z',
              modelID: 'gpt-6.3-astra',
              status: 'completed',
              format: 'openai/responses_compact',
              channel: null,
            },
          },
        ],
      },
    });
    assert.match(compactThenContinue.cellHtml, />gpt<.*→.*>gpt-6\.3-astra</);
    assert.doesNotMatch(compactThenContinue.cellHtml, /tabler-icon-arrows-join-2/);
    assert.match(compactThenContinue.cellHtml, /matches inbound \(openai\/responses\)/);
    assert.match(compactThenContinue.tooltipHtml, /Latest 2 of 14/);
    assert.doesNotMatch(compactThenContinue.tooltipHtml, />Unknown</);

    // 9. zh-CN localization
    await i18n.changeLanguage('zh-CN');
    const zhRes = inspectModel(failoverAsc);
    assert.match(zhRes.cellHtml, /aria-label="请求模型 any，实际执行模型 gemini-4-neon"/);
    assert.match(zhRes.tooltipHtml, /请求模型ID/);
    assert.match(zhRes.tooltipHtml, /执行模型ID/);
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
