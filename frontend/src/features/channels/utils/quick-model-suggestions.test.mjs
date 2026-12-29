import assert from 'node:assert/strict';
import test from 'node:test';
import { getQuickModelCatalogProvider, getQuickModelSuggestions } from './quick-model-suggestions.ts';

test('fixed shortcuts survive missing, partial and stale catalogs', () => {
  const groups = [
    [['anthropic', 'claudecode'], ['claude-opus-5-5', 'claude-fable-5-2']],
    [['openai', 'openai_responses', 'codex'], ['gpt-6.2-sol', 'gpt-6.2-astra']],
    [['gemini', 'gemini_vertex'], ['gemini-4-neon', 'gemini-4-carbon']],
  ];
  for (const [types, ids] of groups) {
    const old = Array.from({ length: 15 }, (_, i) => ({ id: `old-${i}` }));
    for (const type of types) {
      for (const catalog of [undefined, old, [...old, { id: ids[1] }]]) {
        assert.deepEqual(getQuickModelSuggestions(type, catalog), ids);
      }
    }
  }
});

test('other providers get at most three distinct recent chat IDs; media, experimental and non-chat rows do not crowd them out', () => {
  const models = Object.freeze([
    { id: 'undated', release_date: 'unknown' },
    { id: 'from-this-provider', release_date: '2026-03-01' },
    { id: 'same-day-b', release_date: '2026-04-01' },
    { id: 'same-day-a', release_date: '2026-04-01', type: 'chat' },
    { id: 'same-day-a', release_date: '2026-04-01' },
    { id: 'embedding', release_date: '2026-05-01', type: 'embedding' },
    { id: 'beta', release_date: '2026-05-02', experimental: true },
    { id: 'image-generator', release_date: '2026-05-03', type: 'chat', modalities: { output: ['image'] } },
    { id: 'transcription', release_date: '2026-05-04', type: 'chat', modalities: { input: ['audio'] } },
  ]);
  assert.deepEqual(getQuickModelSuggestions('openrouter', models), ['same-day-a', 'same-day-b', 'from-this-provider']);
  for (const type of ['openrouter', 'commandcode_anthropic', 'zenmux_gemini', 'gemini_openai', 'anthropic_aws']) {
    assert.deepEqual(getQuickModelSuggestions(type), []);
  }
});

test('Bailian and Doubao resolve their catalog names for both chat and Messages channels', () => {
  const providers = {
    alibaba: { models: [{ id: 'ali-older', release_date: '2025-01-01' }, { id: 'ali-new', release_date: '2026-01-01' }] },
    bytedance: { models: [{ id: 'byte-new', type: 'chat' }, { id: 'byte-image', modalities: { output: ['image'] } }] },
  };
  for (const [provider, key, ids] of [
    ['bailian', 'alibaba', ['ali-new', 'ali-older']],
    ['doubao', 'bytedance', ['byte-new']],
  ]) {
    const catalog = getQuickModelCatalogProvider(provider, providers);
    assert.equal(catalog, providers[key]);
    for (const type of [provider, `${provider}_anthropic`]) {
      assert.deepEqual(getQuickModelSuggestions(type, catalog.models), ids);
    }
  }
});

test('exact catalog entries are authoritative, and compatible services do not borrow other providers', () => {
  const providers = {
    alibaba: { models: [{ id: 'ali-chat' }] },
    bytedance: { models: [{ id: 'byte-chat' }] },
    google: { models: [{ id: 'google-chat' }] },
    zai: { models: [{ id: 'zai-chat' }] },
    anthropic: { models: [{ id: 'claude-chat' }] },
    openai: { models: [{ id: 'gpt-chat' }] },
    bailian: { models: [{ id: 'exact-bailian-chat' }] },
    doubao: { models: [] },
  };
  for (const key of ['bailian', 'doubao', 'openai', 'anthropic']) {
    assert.equal(getQuickModelCatalogProvider(key, providers), providers[key]);
  }
  assert.equal(getQuickModelCatalogProvider('gemini', providers), providers.google);
  assert.equal(getQuickModelCatalogProvider('zhipu', providers), providers.zai);
  for (const key of ['commandcode', 'openrouter', 'zenmux', 'anthropic_aws', 'anthropic_gcp']) {
    const catalog = getQuickModelCatalogProvider(key, providers);
    assert.equal(catalog, undefined);
    assert.deepEqual(getQuickModelSuggestions(key, catalog?.models), []);
  }
});
