import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import test from 'node:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

test('pricing shows one aggregate source for all providers, even with an older cached catalog', async (t) => {
  const vite = await createServer({
    configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' }, optimizeDeps: { noDiscovery: true, include: [] },
    // Use the same Mono icons as the channel tests; Node cannot import the ESM directory barrel.
    ssr: { noExternal: ['@lobehub/icons'] },
    plugins: [{
      name: 'price-test-provider-icon-leaves',
      transform(code) {
        if (!code.includes('@lobehub/icons')) return;
        const icons = this.parse(code).body.find((node) => node.type === 'ImportDeclaration' && node.source.value === '@lobehub/icons');
        if (!icons) return;
        const leaves = icons.specifiers.map(({ imported, local }) =>
          `import ${local.name} from '@lobehub/icons/es/${imported.name}/components/Mono.js';`
        );
        return { code: code.slice(0, icons.start) + leaves.join('\n') + code.slice(icons.end), map: null };
      },
    }],
    server: { middlewareMode: true, hmr: false, watch: null }, appType: 'custom',
  });
  t.after(() => vite.close());
  const { ModelPricesSettings } = await vite.ssrLoadModule('/src/features/system/components/model-prices-settings.tsx');
  const i18n = createInstance();
  await i18n.init({ lng: 'en', resources: { en: { translation: { currencies: { format: 'USD {{val}}' } } } } });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity, staleTime: Infinity } } });
  t.after(() => client.clear());
  client.setQueryData(['me'], { id: 'price-owner', isOwner: true, scopes: [], projects: [], roles: [] });
  client.setQueryData(['systemStatus'], { capabilities: { priceRefreshPaused: true } });
  const render = () => renderToStaticMarkup(createElement(I18nextProvider, { i18n },
    createElement(QueryClientProvider, { client }, createElement(ModelPricesSettings))));
  const key = ['axo', 'model-prices', 'price-owner'];
  const now = '2026-08-01T00:00:00Z';
  const catalog = { interval_hours: 24, source: 'https://models.dev/api.json', updated_at: now, openai_updated_at: now,
    prices: [{ model: 'gpt-priced', provider: 'openai', openai_standard: true, input: 8, output: 40, cache_read: 0.4, cache_write: 10,
      tiers: [{ tier: { type: 'context', size: 272000 }, input: 16, output: 60, cache_read: 0.8, cache_write: 20 }] },
    { model: 'gemini-priced', provider: 'google', input: 3, output: 15 }] };
  client.setQueryData(key, catalog);
  const page = render();
  assert.match(page, /Automatic price refresh is paused/);
  assert.match(page, /Input &gt; 272,000 token/);
  assert.match(page, /USD 60/);
  assert.match(page, /USD 0\.4/);
  assert.match(page, /gemini-priced/);
  assert.equal(page.match(/>Models\.dev<\/a>/g)?.length, 1);
  assert.doesNotMatch(page, /Unavailable|OpenAI Standard|developers\.openai\.com/);
  await i18n.changeLanguage('zh-CN');
  const chinese = render();
  assert.match(chinese, /聚合价格来源/);
  assert.match(chinese, /gpt-priced/);
  assert.doesNotMatch(chinese, /暂不可用|OpenAI 标准价|developers\.openai\.com/);
  await i18n.changeLanguage('en');
  await assert.rejects(client.fetchQuery({ queryKey: key, staleTime: 0, queryFn: () => Promise.reject(new Error('read failed')) }));
  const failed = render();
  assert.match(failed, /read failed/);
  assert.match(failed, /previous snapshot/);
  assert.match(failed, /gpt-priced/);
  client.setQueryData(['me'], { id: 'price-owner', isOwner: false, scopes: [], projects: [], roles: [] });
  assert.doesNotMatch(render(), /gpt-priced|Update now/);
});
