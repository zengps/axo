import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import test from 'node:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

test('cross-channel retries allow 20, and failed wait refreshes never show stale state', async (t) => {
  const vite = await createServer({
    configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' }, optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null }, appType: 'custom',
  });
  t.after(() => vite.close());
  const { RetrySettings } = await vite.ssrLoadModule('/src/features/system/components/retry-settings.tsx');
  const i18n = createInstance();
  const translation = JSON.parse(readFileSync(new URL('../../../locales/en/system.json', import.meta.url), 'utf8'));
  await i18n.init({ lng: 'en', keySeparator: false, resources: { en: { translation } } });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity, staleTime: Infinity } } });
  t.after(() => client.clear());
  const user = { id: 'fixture-owner', isOwner: true, scopes: [], roles: [], projects: [] };
  const key = ['activeWaits', user.id];
  client.setQueryData(['me'], user);
  client.setQueryData(['retryPolicy'], {});
  const render = () => renderToStaticMarkup(createElement(I18nextProvider, { i18n },
    createElement(QueryClientProvider, { client }, createElement(RetrySettings))));
  const channelRetryInput = render().match(/<input[^>]*id="max-channel-retries"[^>]*>/)?.[0];
  assert.ok(channelRetryInput, 'the cross-channel retry control is rendered');
  assert.match(channelRetryInput, /max="20"/, 'users can set 20 distinct-channel retries');
  assert.match(translation['system.retry.maxChannelRetries.description'], /0–20/);
  assert.match(translation['system.retry.maxSingleChannelRetries.description'], /before switching/i);
  assert.match(translation['system.retry.holdUnlimited.description'], /until output succeeds/i);
  const wait = { id: 'fixture-wait', model: 'kk', startedAt: '2026-01-01T00:00:00Z', lastErrorSummary: 'upstream HTTP 503' };
  client.setQueryData(key, { waits: [{ ...wait, nextRetryAt: '2026-01-01T00:00:05Z' }] });
  assert.match(render(), /2026-01-01T00:00:05Z/);
  client.setQueryData(key, { waits: [{ ...wait, retrying: true }] });
  assert.match(render(), /Retrying now/);
  const failPoll = async () => {
    await assert.rejects(client.fetchQuery({ queryKey: key, staleTime: 0, queryFn: () => Promise.reject(new Error('poll unavailable')) }));
    assert.match(render(), /Could not load active waits/);
  };
  await failPoll();
  assert.doesNotMatch(render(), /fixture-wait/);
  client.setQueryData(key, { waits: [] });
  assert.match(render(), /No requests are currently waiting/);
  await failPoll();
  assert.doesNotMatch(render(), /No requests are currently waiting/);
});
