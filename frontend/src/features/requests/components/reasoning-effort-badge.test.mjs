import assert from 'node:assert/strict';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';
import { readFileSync } from 'node:fs';

test('effort shows provenance only for the execution supplying the value', async () => {
  const server = await createServer({ configFile: false, root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } }, esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] }, server: { middlewareMode: true, hmr: false, watch: null }, appType: 'custom' });
  try {
    const { ReasoningEffortBadge } = await server.ssrLoadModule('/src/features/requests/components/reasoning-effort-badge.tsx');
    const i18n = createInstance();
    await i18n.init({ lng: 'en', keySeparator: false, resources: { en: { translation: JSON.parse(readFileSync(new URL('../../../locales/en/requests.json', import.meta.url), 'utf8')) } } });
    const render = (value, source, inbound) => renderToStaticMarkup(createElement(I18nextProvider, { i18n },
      createElement(ReasoningEffortBadge, { execution: { reasoningEffort: value, reasoningEffortSource: source }, inbound })));
    const fixed = render('xhigh', 'fixed', 'low');
    assert.match(fixed, /aria-label="Fixed by the channel for this attempt: xhigh"/);
    assert.match(fixed, /lucide-lock-keyhole/);
    assert.match(render('ultra', 'fixed', 'high'), /Fixed by the channel for this attempt: ultra/);
    assert.doesNotMatch(fixed, />low<|attempt: low/);
    assert.match(render('high', 'passthrough', 'high'), /Passed through from the client for this attempt: high/);
    for (const source of [null, 'unrecognized']) {
      const old = render('xhigh', source, 'xhigh');
      assert.doesNotMatch(old, /lucide-lock-keyhole|Passed through from the client/);
      assert.match(old, /No confirmed fixed or pass-through source/);
    }
    const inboundOnly = render(null, 'fixed', 'max');
    assert.match(inboundOnly, /Requested by the client: max/);
    assert.doesNotMatch(inboundOnly, /lucide-lock-keyhole/);
    assert.equal(render(null, 'fixed', null), '');
  } finally { await server.close(); }
});
