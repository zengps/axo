import assert from 'node:assert/strict';
import test from 'node:test';
import { mergeChannelSettingsForUpdate } from './merge.ts';
import { channelEditorSettingsPatch, editorProtocolPatch } from './reasoning-effort-editor.ts';

const chat = 'openai/chat_completions';
const responses = 'openai/responses';
const fixed = { op: 'set', path: 'reasoning_effort', value: 'high' };
const row = {
  type: 'openai', baseURL: 'https://example.invalid/v1', supportedModels: ['gpt-5.4'],
  endpoints: [], defaultEndpoints: [{ apiFormat: chat }],
  settings: {
    bodyOverrideOperations: [fixed], headerOverrideOperations: [{ op: 'set', path: 'X-Example', value: ' literal ' }],
    transformOptions: { forceArrayInputs: true }, retryableStatusCodes: [504],
    axoEgress: { bindings: [{ credentialID: 'example', accountID: 23 }] },
    proxy: { type: 'url', url: 'https://proxy.invalid' },
  },
};
const input = {
  apiFormat: chat, type: 'openai', baseURL: row.baseURL, supportedModels: row.supportedModels,
  autoSyncSupportedModels: false, passThroughUserAgent: null, passThroughBody: null,
};
const change = { path: fixed.path, previous: 'high', next: 'xhigh' };

test('untouched edit omits the settings block, not even materializing the legacy fallback', () => {
  for (const settings of [null, {}, row.settings, { overrideParameters: '{ "reasoning_effort": "high" }' }]) {
    const snapshot = { ...row, settings };
    assert.equal(channelEditorSettingsPatch(snapshot, snapshot, chat, input), undefined);
  }
});

test('native request choices patch only passThroughBody, including an explicit false or a return to system inheritance', () => {
  for (const previous of [undefined, null, false, true]) {
    const initial = { ...row, settings: { ...row.settings, passThroughBody: previous, passThroughUserAgent: false } };
    const latest = { ...initial, settings: { ...initial.settings, passThroughUserAgent: true, retryableStatusCodes: [503] } };
    for (const next of [null, true, false]) {
      const patch = channelEditorSettingsPatch(initial, latest, chat, { ...input, passThroughBody: next, passThroughUserAgent: false });
      if (next === (previous ?? null)) {
        assert.equal(patch, undefined);
      } else {
        assert.deepEqual(patch, { passThroughBody: next });
        const merged = mergeChannelSettingsForUpdate(latest.settings, patch);
        assert.equal(merged.passThroughBody, next);
        for (const [key, value] of Object.entries(latest.settings)) {
          if (key !== 'passThroughBody') assert.deepEqual(merged[key], value);
        }
      }
    }
  }
});

test('rebase changes just the managed set and retains concurrent unrelated edits, JSON strings, order and bindings', () => {
  const remove = { op: 'array_remove', path: 'tools', match: { path: 'name', eq: ' padded ' }, condition: '{{.Stream}}' };
  const set = { op: 'set', path: 'metadata', value: '{ "author": "编辑器" }' };
  const latest = { ...row, settings: { ...row.settings, bodyOverrideOperations: [remove, fixed, set], retryableStatusCodes: [502] } };
  const patch = channelEditorSettingsPatch(row, latest, chat, { ...input, effort: change });
  assert.deepEqual(patch, { bodyOverrideOperations: [remove, { ...fixed, value: 'xhigh' }, set] });
  const merged = mergeChannelSettingsForUpdate(latest.settings, patch);
  for (const key of ['proxy', 'headerOverrideOperations', 'transformOptions', 'axoEgress', 'retryableStatusCodes']) {
    assert.equal(merged[key], latest.settings[key]);
  }
  assert.equal(merged.bodyOverrideOperations[0], remove);
  assert.equal(merged.bodyOverrideOperations[2], set);
  assert.deepEqual(latest.settings.bodyOverrideOperations, [remove, fixed, set]);
});

test('abort a stale choice when the latest rule, route or supported levels are no longer unambiguous', () => {
  const changed = (ops) => ({ ...row, settings: { ...row.settings, bodyOverrideOperations: ops } });
  for (const latest of [
    changed([]), changed([{ ...fixed, value: 'medium' }]), changed([fixed, { op: 'delete', path: 'reasoning_effort' }]),
    { ...row, endpoints: [{ apiFormat: responses }] },
    { ...row, type: 'openai_responses' }, { ...row, autoSyncSupportedModels: true }, { ...row, supportedModels: ['gpt-5'] },
  ]) assert.equal(channelEditorSettingsPatch(row, latest, chat, { ...input, effort: change }), null);
  const nextModels = { ...input, supportedModels: ['gpt-5'], effort: change };
  assert.equal(channelEditorSettingsPatch(row, row, chat, nextModels), null);
  assert.equal(channelEditorSettingsPatch(row, row, chat, { ...input, type: 'openai_responses', apiFormat: responses, effort: change }), null);
});

test('adaptive thinking rebases onto the latest Messages rules and shares the provider/model switch guard', () => {
  const messages = 'anthropic/messages';
  const max = { op: 'set', path: 'output_config.effort', value: 'max' };
  const adaptiveThinking = { op: 'set', path: 'thinking', value: '{"type":"adaptive"}' };
  const claude = {
    type: 'anthropic', baseURL: 'https://example.invalid', supportedModels: ['claude-opus-4-7'],
    endpoints: [], defaultEndpoints: [{ apiFormat: messages }], settings: { bodyOverrideOperations: [] },
  };
  const claudeInput = { ...input, apiFormat: messages, type: 'anthropic', baseURL: claude.baseURL, supportedModels: claude.supportedModels };
  const on = { previous: false, next: true };

  // One save of both controls produces the per-channel fix for "requires adaptive thinking".
  const fix = channelEditorSettingsPatch(claude, claude, messages, { ...claudeInput, effort: { path: max.path, previous: null, next: 'max' }, adaptive: on });
  assert.deepEqual(fix, {
    bodyOverrideOperations: JSON.parse('[{"op":"set","path":"output_config.effort","value":"max"},{"op":"set","path":"thinking","value":"{\\"type\\":\\"adaptive\\"}"}]'),
  });

  const note = { op: 'set', path: 'metadata.note', value: 'x' };
  const latest = { ...claude, settings: { ...claude.settings, bodyOverrideOperations: [note, max] } };
  assert.deepEqual(channelEditorSettingsPatch(claude, latest, messages, { ...claudeInput, adaptive: on }), {
    bodyOverrideOperations: [note, max, adaptiveThinking],
  });
  const saved = { ...claude, settings: { bodyOverrideOperations: [max, note, adaptiveThinking] } };
  assert.deepEqual(channelEditorSettingsPatch(saved, saved, messages, { ...claudeInput, adaptive: { previous: true, next: false } }), {
    bodyOverrideOperations: [max, note],
  });

  for (const moved of [
    { ...claude, settings: { bodyOverrideOperations: [adaptiveThinking] } },
    { ...claude, settings: { bodyOverrideOperations: [adaptiveThinking, adaptiveThinking] } },
    { ...claude, supportedModels: ['claude-opus-5-5'] }, { ...claude, type: 'claudecode' },
    { ...claude, baseURL: 'https://other.invalid' }, { ...claude, autoSyncSupportedModels: true },
  ]) assert.equal(channelEditorSettingsPatch(claude, moved, messages, { ...claudeInput, adaptive: on }), null);
  // Chat has no adaptive switch, so the intent is stale there.
  assert.equal(channelEditorSettingsPatch(row, row, chat, { ...input, adaptive: on }), null);
});

test('preserve untouched advanced pins; explicitly entering/leaving video retains the existing editor protocol logic', () => {
  const pins = [{ model: 'video-a', apiFormats: ['zenmux/video'] }, { model: 'chat-b', apiFormats: [chat] }];
  const source = { ...row, type: 'zenmux', supportedModels: ['video-a', 'chat-b'], settings: { modelProtocols: pins } };
  assert.deepEqual(editorProtocolPatch(source, pins, 'zenmux/video', 'zenmux/video', source.supportedModels), {});
  assert.deepEqual(editorProtocolPatch(source, pins, 'zenmux/video', chat, source.supportedModels), { modelProtocols: [pins[1]] });
  assert.deepEqual(editorProtocolPatch(source, pins, 'zenmux/video', 'zenmux/video', [...source.supportedModels, 'video-c']), {
    modelProtocols: [...pins, { model: 'video-c', apiFormats: ['zenmux/video'], enabled: true }],
  });
});
