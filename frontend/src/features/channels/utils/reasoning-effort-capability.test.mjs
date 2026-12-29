import assert from 'node:assert/strict';
import test from 'node:test';
import { getReasoningEffortCapability } from './reasoning-effort-capability.ts';

const chat = 'openai/chat_completions';
const responses = 'openai/responses';
const messages = 'anthropic/messages';
const gemini = 'gemini/contents';
const lowThroughHigh = ['low', 'medium', 'high'];
const unknown = { path: null, levels: [] };

function capability(channelType, apiFormat, supportedModels, overrides = {}) {
  return getReasoningEffortCapability({ channelType, apiFormat, supportedModels, ...overrides });
}

const chatCapability = (levels) => ({ path: 'reasoning_effort', levels });
const responsesCapability = (levels) => ({ path: 'reasoning.effort', levels });
const messagesCapability = (levels) => ({ path: 'output_config.effort', levels });
const geminiCapability = (levels) => ({ path: 'generationConfig.thinkingConfig.thinkingLevel', levels });

// See features/models/data/providers.json: per-model reasoning_options and
// extra_capabilities.reasoning (also checked in at internal/server/biz/catalogdata).
test('OpenAI uses the actual models’ common native levels, not a single global ladder', () => {
  assert.deepEqual(capability('openai', chat, ['gpt-5']), chatCapability(['minimal', ...lowThroughHigh]));
  assert.deepEqual(capability('openai', chat, ['o3']), chatCapability(lowThroughHigh));
  assert.deepEqual(capability('openai_responses', responses, ['gpt-5.1']), responsesCapability(['none', ...lowThroughHigh]));
  assert.deepEqual(capability('openai_responses', responses, ['gpt-5.4']), responsesCapability(['none', ...lowThroughHigh, 'xhigh']));
  assert.deepEqual(capability('openai_responses', responses, ['gpt-5.6-luna']), responsesCapability(['none', ...lowThroughHigh, 'xhigh', 'max']));
  assert.deepEqual(capability('openai_responses', responses, ['gpt-5.6-luna', 'gpt-5.4', 'gpt-5']), responsesCapability(lowThroughHigh));
  assert.deepEqual(capability('openai', chat, ['gpt-5.4-pro']), chatCapability([]));
  assert.deepEqual(capability('openai_responses', responses, ['gpt-5.4-pro']), responsesCapability(['medium', 'high', 'xhigh']));
  assert.deepEqual(capability('openai_responses', responses, ['gpt-5.4-pro-preview']), responsesCapability([]));
});

test('Anthropic distinguishes generations and preserves high, xhigh and max as distinct', () => {
  assert.deepEqual(capability('anthropic', messages, ['claude-opus-4-5-20251101']), messagesCapability(lowThroughHigh));
  assert.deepEqual(capability('claudecode', messages, ['claude-opus-4-6']), messagesCapability([...lowThroughHigh, 'max']));
  assert.deepEqual(capability('anthropic', messages, ['claude-opus-4-7', 'claude-opus-4-8']), messagesCapability([...lowThroughHigh, 'xhigh', 'max']));
  assert.deepEqual(capability('anthropic', messages, ['claude-opus-4-7', 'claude-sonnet-4-6']), messagesCapability([...lowThroughHigh, 'max']));
  assert.deepEqual(capability('anthropic', messages, ['claude-opus-4-7', 'claude-sonnet-4-5']), messagesCapability([]));
});

test('Gemini uses camelCase JSON keys and lowercase native levels (not an OpenAI ladder)', () => {
  assert.deepEqual(capability('gemini', gemini, ['gemini-3-flash-preview']), geminiCapability(['minimal', ...lowThroughHigh]));
  assert.deepEqual(capability('gemini_vertex', gemini, ['gemini-3.1-pro-preview']), geminiCapability(['low', 'high']));
  assert.deepEqual(capability('gemini', gemini, ['gemini-3-flash-preview', 'gemini-3.1-pro-preview']), geminiCapability(['low', 'high']));
  assert.deepEqual(capability('gemini', gemini, ['gemini-2.5-pro']), geminiCapability([]));
  assert.deepEqual(capability('gemini', gemini, ['gemini-3.1-flash-live-preview']), geminiCapability([]));
  assert.deepEqual(capability('gemini_openai', chat, ['gemini-3-flash-preview']), chatCapability([]));
  assert.deepEqual(capability('antigravity', gemini, ['gemini-3-flash-preview']), unknown);
});

test('OpenCode and native provider ladders distinguish max from xhigh', () => {
  assert.deepEqual(capability('opencode_go', chat, ['glm-5.2', 'deepseek-v4-flash']), chatCapability(['high', 'max']));
  assert.deepEqual(capability('zai', chat, ['glm-5.3']), chatCapability(['low', 'high', 'max']));
  assert.deepEqual(capability('zai', chat, ['glm-5.1']), chatCapability([]));
  assert.deepEqual(capability('deepseek', chat, ['deepseek-v4-pro']), chatCapability(['high', 'max']));
  assert.deepEqual(capability('deepseek_anthropic', messages, ['deepseek-v4-flash']), messagesCapability(['low', 'high', 'max']));
});

test('unrecognized upstream IDs, autosync and test models do not establish fixed choices', () => {
  for (const ids of [[], ['unknown'], ['gpt-5', 'gpt-4o'], ['GPT-5'], ['my-gpt-5'], ['openai/gpt-5'], ['gpt-5-latest']]) {
    assert.deepEqual(capability('openai', chat, ids, { defaultTestModel: 'gpt-5' }), chatCapability([]));
  }
  assert.deepEqual(capability('openai', chat, ['gpt-5'], { autoSyncSupportedModels: true }), chatCapability([]));
  assert.deepEqual(capability('openai', chat, ['gpt-5'], { autoSyncSupportedModels: null }), chatCapability(['minimal', ...lowThroughHigh]));
  assert.deepEqual(capability('openai', chat, ['unknown'], { modelMappings: [{ from: 'gpt-5', to: 'unknown' }] }), chatCapability([]));
  assert.deepEqual(capability('openai', chat, ['gpt-5'], { modelMappings: [{ from: 'friendly', to: 'gpt-5' }] }), chatCapability(['minimal', ...lowThroughHigh]));
});

test('xAI has mixed chat and Responses defaults even before fetching channel metadata', () => {
  const models = ['grok-4.6'];
  const protocol = { model: models[0], apiFormats: [responses], enabled: null };
  assert.deepEqual(capability('xai', chat, models), unknown);
  assert.deepEqual(capability('xai', chat, models, { defaultEndpoints: [{ apiFormat: chat }] }), unknown);
  assert.deepEqual(capability('xai', chat, models, { modelProtocols: [protocol] }), responsesCapability([...lowThroughHigh, 'xhigh']));
  assert.deepEqual(capability('xai', chat, models, { modelProtocols: [{ ...protocol, enabled: false }] }), unknown);
  assert.deepEqual(capability('xai', chat, [models[0], 'grok-4.5'], { modelProtocols: [protocol] }), unknown);
  assert.deepEqual(capability('xai', chat, models, { modelProtocols: [protocol], autoSyncSupportedModels: true }), unknown);
  assert.deepEqual(capability('xai_responses', responses, models), responsesCapability([...lowThroughHigh, 'xhigh']));
});

test('the original request alias can widen the actual model’s forced formats', () => {
  const model = 'gpt-5';
  const modelMappings = [{ from: 'alias', to: model }];
  const endpoints = [{ apiFormat: responses }];
  const pinned = { model, apiFormats: [chat] };
  const aliasProtocol = { model: 'alias', apiFormats: [responses] };
  assert.deepEqual(capability('openai', chat, [model], { endpoints, modelMappings, modelProtocols: [aliasProtocol] }), unknown);
  assert.deepEqual(capability('openai', chat, [model], { endpoints, modelMappings, modelProtocols: [pinned, aliasProtocol] }), unknown);
  assert.deepEqual(capability('openai', chat, [model], { endpoints, modelMappings, modelProtocols: [pinned, { ...aliasProtocol, enabled: false }] }), chatCapability(['minimal', ...lowThroughHigh]));
  assert.deepEqual(capability('openai', chat, [model], { modelProtocols: [{ ...pinned, apiFormats: [responses] }] }), unknown);
  assert.deepEqual(capability('openai', chat, [model], { modelProtocols: [{ ...pinned, apiFormats: [responses], enabled: false }] }), chatCapability(['minimal', ...lowThroughHigh]));
  assert.deepEqual(capability('openai', chat, [model], { modelProtocols: [pinned, pinned] }), unknown);
});

test('the effective type replaces old defaults, but duplicate and edit inherit custom endpoints', () => {
  const models = ['gpt-5'];
  assert.deepEqual(capability('openai_responses', responses, models, { defaultEndpoints: [{ apiFormat: chat }] }), responsesCapability(['minimal', ...lowThroughHigh]));
  const source = { defaultEndpoints: [{ apiFormat: chat }], endpoints: [{ apiFormat: chat, path: '/v1/chat/completions' }] };
  assert.deepEqual(capability('openai_responses', responses, models, source), unknown);
  assert.deepEqual(capability('openai', chat, models, source), chatCapability([]));
  assert.deepEqual(capability('openai', chat, models, { endpoints: [{ apiFormat: chat }, { apiFormat: chat, path: '/second' }] }), unknown);
  assert.deepEqual(capability('openai', chat, models, { endpoints: [{ apiFormat: 'unknown/format' }] }), unknown);
  assert.deepEqual(capability('openai', chat, models, { endpoints: [{ apiFormat: 'openai/embeddings' }] }), chatCapability(['minimal', ...lowThroughHigh]));
  assert.deepEqual(capability('openai', chat, models, { modelProtocols: [{ model: 'gpt-5', apiFormats: ['openai/embeddings'] }] }), unknown);
  assert.deepEqual(capability('zenmux', 'zenmux/video', ['gpt-5']), unknown);
});

test('a selected format label cannot hide model-dependent OpenCode Go or Copilot shapes', () => {
  assert.deepEqual(capability('opencode_go', chat, ['gpt-5.6-luna']), responsesCapability(['none', ...lowThroughHigh, 'xhigh', 'max']));
  assert.deepEqual(capability('opencode_go', chat, ['gpt-5.6-luna', 'glm-5.2']), unknown);
  assert.deepEqual(capability('opencode_go', chat, ['minimax-m3']), messagesCapability([]));
  assert.deepEqual(capability('opencode_go', chat, ['gpt-5.6-luna'], { endpoints: [{ apiFormat: chat }] }), chatCapability([]));
  assert.deepEqual(capability('opencode_go_anthropic', messages, ['unrecognized']), messagesCapability([]));
  assert.deepEqual(capability('github_copilot', chat, ['gpt-5.4']), responsesCapability([]));
  assert.deepEqual(capability('github_copilot', chat, ['gpt-5.4', 'gpt-5-mini']), unknown);
});

test('Responses HTTP and WS send the same reasoning.effort; WS is not another endpoint format', () => {
  const models = ['gpt-5.6-sol'];
  const expected = responsesCapability(['none', ...lowThroughHigh, 'xhigh', 'max']);
  assert.deepEqual(capability('codex', responses, models), expected);
  assert.deepEqual(capability('codex', 'openai/responses-ws', models, { baseURL: 'wss://example.test/backend-api/codex' }), expected);
  assert.deepEqual(capability('openai_responses', responses, models, { endpoints: [{ apiFormat: responses, transport: 'websocket' }] }), expected);
  assert.deepEqual(capability('openai_responses', responses, models, { baseURL: 'wss://example.test', endpoints: [{ apiFormat: chat }] }), unknown);
  assert.deepEqual(capability('openai_responses', responses, models, { endpoints: [{ apiFormat: 'openai/responses-ws' }] }), unknown);
  assert.deepEqual(capability('openai_responses', responses, models, { endpoints: [{ apiFormat: 'openai/responses_compact' }] }), unknown);
});

test('conservatively includes server-reported extra routes and alias protocols', () => {
  const model = 'gpt-5';
  assert.deepEqual(capability('openai', responses, [model]), unknown);
  assert.deepEqual(capability('openai', chat, [model], {
    defaultEndpoints: [{ apiFormat: chat }, { apiFormat: responses }],
  }), unknown);
  assert.deepEqual(capability('openai', chat, [model], {
    endpoints: [{ apiFormat: responses, enabled: false }], // ChannelEndpoint has no enabled field in Go.
  }), unknown);
  assert.deepEqual(capability('openai', chat, [model], {
    endpoints: [{ apiFormat: responses }],
    modelProtocols: [{ model, apiFormats: [chat] }, { model: 'possibly-auto-trimmed', apiFormats: [responses] }],
  }), unknown);
});
