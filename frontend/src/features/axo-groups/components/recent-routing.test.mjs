import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import test from 'node:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

// Exercise the actual TSX and shared UI components, not a substituted button.
test('loaded recent calls render retry history and expose only valid session actions', async () => {
  const root = fileURLToPath(new URL('../../../../', import.meta.url));
  const server = await createServer({
    configFile: false,
    root,
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  try {
    const { RecentRouting } = await server.ssrLoadModule('/src/features/axo-groups/components/recent-routing.tsx');
    const i18n = createInstance();
    await i18n.init({
      lng: 'en', fallbackLng: 'en', keySeparator: false, initImmediate: false,
      resources: { en: { translation: JSON.parse(readFileSync(new URL('../../../locales/en/groups.json', import.meta.url), 'utf8')) } },
    });
    const request = {
      request_id: 41, created_at: '2026-11-12T00:00:00Z', status: 'completed',
      api_key_id: 1, api_key_name: 'client', api_path: 'anthropic_messages', stream: true,
      trace_id: 'trace-session', thread_id: null,
      executions: [
        { execution_id: 51, channel_id: 3, channel_name: 'First attempt', model: 'model-a', status: 'failed' },
        { execution_id: 52, channel_id: 4, channel_name: 'Successful retry', model: 'model-a', status: 'completed' },
      ],
    };
    const html = renderToStaticMarkup(createElement(I18nextProvider, { i18n }, createElement(RecentRouting, {
      requests: [request, { ...request, request_id: 42, trace_id: null, executions: [] }, { ...request, request_id: 1, executions: [{ execution_id: 1, channel_id: 1, channel_name: '', model: 'model-a', status: 'canceled' }] }],
      loading: false, selectedRequestId: 41,
      onSelect: () => { throw new Error('Rendering must not select a session'); },
    })));
    const records = html.match(/<details\b[\s\S]*?<\/details>/g);
    assert.match(html, /External API requests only; monitor and test probes are excluded/);
    const chinese = JSON.parse(readFileSync(new URL('../../../locales/zh-CN/groups.json', import.meta.url), 'utf8'));
    assert.match(chinese['axoGroups.recent.shortHint'], /外部 API 请求（不含监控\/测试探针）/);
    const summary = records[0].split('</summary>')[0];
    assert.match(summary, /Successful retry/);
    assert.doesNotMatch(summary, /First attempt/);
    assert.match(records[0], /First attempt · Failed → Successful retry · Succeeded/);
    assert.match(records[0], /Trace · trace-session/);
    assert.match(records[0], /<button\b[^>]*>Session selected<\/button>/);
    assert.doesNotMatch(records[0], /<button\b[^>]*\sdisabled=""/);
    assert.match(records[1], /No channel execution recorded yet/);
    assert.match(records[1], /No session identifier/);
    assert.match(records[1], /<button\b[^>]*\sdisabled=""[^>]*>Preview this session<\/button>/);
    assert.match(records[0], /Request 41/);
    assert.match(records[0], /aria-label="Session selected for request 41"/);
    assert.match(records[1], /Request 42/);
    assert.match(records[1], /aria-label="Preview this session for request 42"/);
    assert.match(records[2], /Request 1/);
    assert.match(records[2], /Unnamed channel · Canceled/);
    assert.match(records[2], /aria-label="Preview this session for request 1"/);
    assert.match(records[0], /<time datetime="2026-11-12T00:00:00Z"/i);
    assert.doesNotMatch(html, /#\d+|axoGroups\.member\.unknown|axoGroups\.recent\.request/);
    const unavailable = renderToStaticMarkup(createElement(I18nextProvider, { i18n }, createElement(RecentRouting, {
      requests: [], loading: false, error: Object.assign(new Error('project is required'), { status: 400 }), onSelect() {},
    })));
    assert.match(unavailable, /role="alert"/);
    assert.match(unavailable, /HTTP 400: project is required/);
    assert.doesNotMatch(unavailable, /No requests for this group/);
  } finally {
    await server.close();
  }
});
