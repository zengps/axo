import assert from 'node:assert/strict';
import test from 'node:test';
import { readFileSync } from 'node:fs';
import { apiFormats, apiFormatLabel, orderedProtocolFormats, resolvedProtocolFormats } from './protocol-labels.ts';

for (const locale of ['zh-CN', 'en']) {
  const labels = JSON.parse(readFileSync(new URL(`../../../locales/${locale}/channels.json`, import.meta.url)));
  const t = (key, options) => labels[key] ?? options.defaultValue;
  test(`${locale}: mixed protocol capabilities have labels, not a mixture of translated names and wire IDs`, () => {
    // Includes every kind a channel editor or read-only result may show, not just the primary text format.
    for (const id of apiFormats) assert.notEqual(apiFormatLabel(id, t), id, id);
    assert.notEqual(apiFormatLabel('openai/completions', t), apiFormatLabel('openai/chat_completions', t));
    assert.notEqual(apiFormatLabel('openai/responses_compact', t), apiFormatLabel('openai/responses', t));
    assert.equal(apiFormatLabel('openai/responses', t, 'websocket'), apiFormatLabel('openai/responses-ws', t));
    assert.equal(apiFormatLabel('future/native', t), 'future/native');
  });
}

test('display keeps the resolved primary and user-defined protocol order, including unknown protocols', () => {
  assert.deepEqual(orderedProtocolFormats(['openai/responses', 'future/native', 'anthropic/messages', 'openai/responses', '']),
    ['openai/responses', 'future/native', 'anthropic/messages']);
});

test('resolved protocols replace matching defaults in place and distinguish endpoint WebSocket overrides', () => {
  assert.deepEqual(resolvedProtocolFormats(
    [{ apiFormat: 'openai/responses' }],
    [{ apiFormat: 'anthropic/messages' }, { apiFormat: 'openai/responses', transport: 'websocket' }],
    'https://upstream.invalid'), ['openai/responses-ws', 'anthropic/messages']);
  assert.deepEqual(resolvedProtocolFormats([{ apiFormat: 'openai/responses' }], [], 'wss://upstream.invalid'), ['openai/responses-ws']);
  assert.deepEqual(resolvedProtocolFormats([{ apiFormat: 'openai/responses' }], [{ apiFormat: 'openai/responses', transport: 'http' }], 'wss://upstream.invalid'), ['openai/responses']);
});
