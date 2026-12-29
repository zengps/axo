import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

let server;
let FastestPerformersCard;
let i18n;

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
  ({ FastestPerformersCard } = await server.ssrLoadModule('/src/features/dashboard/components/fastest-performers-card.tsx'));
  i18n = createInstance();
  await i18n.init({
    lng: 'en',
    keySeparator: false,
    resources: { en: { translation: JSON.parse(readFileSync(new URL('../../../locales/en/dashboard.json', import.meta.url), 'utf8')) } },
  });
});

after(() => server?.close());

const render = (result) => renderToStaticMarkup(createElement(I18nextProvider, { i18n },
  createElement(FastestPerformersCard, {
    title: 'Fastest models',
    timeWindow: 'week',
    description: (count) => `${count} valid samples`,
    noDataLabel: i18n.t('dashboard.cards.fastestPerformers.noSamples'),
    getName: (row) => row.modelName,
    useData: () => ({ isLoading: false, isFetching: false, error: null, refetch: async () => {}, ...result }),
  })));

test('unregistered model names appear with actual speed and sample count', () => {
  const html = render({ data: [{ modelName: 'claude-opus-5-5', throughput: 120, requestCount: 7 }] });
  assert.match(html, /claude-opus-5-5/);
  assert.match(html, /120 tok\/s/);
  assert.match(html, /7 valid samples/);
  assert.doesNotMatch(html, /No valid speed samples/);
});

test('an empty ranking identifies missing valid speed samples, not a failed query', () => {
  const html = render({ data: [] });
  assert.match(html, /No valid speed samples in this time range/);
  assert.doesNotMatch(html, /role="alert"/);
});

test('query failure shows a retry action instead of zero samples or internal errors', () => {
  const html = render({ error: new Error('private SQL diagnostic') });
  assert.match(html, /role="alert"/);
  assert.match(html, /Failed to load speed statistics/);
  assert.match(html, />Retry<\/button>/);
  assert.doesNotMatch(html, /0 valid samples|No valid speed samples|private SQL diagnostic/);
});
