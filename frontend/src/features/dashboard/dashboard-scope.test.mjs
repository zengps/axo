import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createServer } from 'vite';

let server;
let scopeUtils;
let dashboardData;
let TokenStatsCard;
let TotalRequestsCard;
let SuccessRateCard;
let SuccessfulRequestsCard;
let i18n;

const zhDashboard = JSON.parse(readFileSync(new URL('../../locales/zh-CN/dashboard.json', import.meta.url), 'utf8'));

before(async () => {
  server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  scopeUtils = await server.ssrLoadModule('/src/features/dashboard/utils/scope.ts');
  dashboardData = await server.ssrLoadModule('/src/features/dashboard/data/dashboard.ts');
  ({ TokenStatsCard } = await server.ssrLoadModule('/src/features/dashboard/components/token-stats-card.tsx'));
  ({ TotalRequestsCard } = await server.ssrLoadModule('/src/features/dashboard/components/total-requests-card.tsx'));
  ({ SuccessRateCard } = await server.ssrLoadModule('/src/features/dashboard/components/success-rate-card.tsx'));
  ({ SuccessfulRequestsCard } = await server.ssrLoadModule('/src/features/dashboard/components/successful-requests-card.tsx'));
  i18n = createInstance();
  await i18n.init({ lng: 'zh-CN', keySeparator: false, resources: { 'zh-CN': { translation: zhDashboard } } });
});

after(() => server?.close());

const rangeFor = (scope) => ({
  totalRequests: scope === 'day' ? 7 : scope === 'week' ? 70 : scope === 'month' ? 300 : 900,
  failedRequests: scope === 'day' ? 1 : 2,
  successfulRequests: (scope === 'day' ? 7 : scope === 'week' ? 70 : scope === 'month' ? 300 : 900) - (scope === 'day' ? 1 : 2),
  trend: scope === 'day'
    ? [{ date: '09', count: 3, tokens: 30, cost: 0.3 }]
    : [{ date: '2026-12-25', count: 5, tokens: 50, cost: 0.5 }],
  inputTokens: scope === 'day' ? 11 : scope === 'week' ? 22 : scope === 'month' ? 33 : 44,
  outputTokens: 5,
  cachedTokens: 2,
  totalTokens: 20,
});

const renderCard = (Card, scope) => {
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(['dashboardRange', scope], rangeFor(scope));
  return renderToStaticMarkup(createElement(QueryClientProvider, { client },
    createElement(I18nextProvider, { i18n }, createElement(Card, { scope }))));
};

test('scope parsing defaults and preserves only supported values', () => {
  assert.equal(scopeUtils.parseDashboardScope(undefined), 'allTime');
  for (const scope of ['day', 'week', 'month', 'allTime']) assert.equal(scopeUtils.parseDashboardScope(scope), scope);
  assert.equal(scopeUtils.parseDashboardScope('lastWeek'), 'allTime');
  assert.equal(scopeUtils.parseDashboardScope('week', 'day'), 'week');
  assert.equal(scopeUtils.dashboardRangeEndpoint('month'), '/admin/axo/dashboard-range?scope=month');
});

test('dashboard range schema keeps server token totals and trend buckets', () => {
  const parsed = dashboardData.dashboardRangeSchema.parse(rangeFor('week'));
  assert.equal(parsed.inputTokens, 22);
  assert.equal(parsed.trend[0].date, '2026-12-25');
  assert.equal(parsed.trend[0].count, 5);
});

test('day scope uses hourly labels while wider scopes keep dates', () => {
  assert.equal(scopeUtils.trendDateLabel('09', 'day', 'zh-CN'), '09:00');
  const week = scopeUtils.toTrendChartData(rangeFor('week').trend, 'week', 'zh-CN');
  assert.equal(week[0].requests, 5);
  assert.equal(week[0].tokens, 50);
  assert.match(week[0].name, /12|25/);
});

test('token card follows selected scope from the single range response', () => {
  for (const [scope, input] of [['day', '11'], ['week', '22'], ['month', '33'], ['allTime', '44']]) {
    const html = renderCard(TokenStatsCard, scope);
    assert.match(html, new RegExp(`>${input}<`));
    assert.match(html, />5</);
    assert.match(html, />2</);
  }
});

test('request, success and orange request cards reflect the selected range', () => {
  const week = renderCard(TotalRequestsCard, 'week');
  assert.match(week, />70</);
  assert.match(week, />周</);

  const success = renderCard(SuccessRateCard, 'day');
  assert.match(success, /85\.7/);
  assert.match(success, />1 失败请求</);
  assert.match(success, />日</);

  const orange = renderCard(SuccessfulRequestsCard, 'month');
  assert.match(orange, />298</);
  assert.match(orange, />成功请求</);
  assert.match(orange, />月</);
  assert.match(orange, /失败请求[\s\S]{0,40}2/);
});
