import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';

const source = readFileSync(new URL('./channels.ts', import.meta.url), 'utf8');
const file = ts.createSourceFile('channels.ts', source, ts.ScriptTarget.Latest, true);
function loadHook(name, dependencies) {
  const declaration = file.statements.find((statement) => ts.isFunctionDeclaration(statement) && statement.name?.text === name);
  const javascript = ts.transpileModule(declaration.getText(file), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 },
  }).outputText;
  const exports = {};
  new Function('exports', ...Object.keys(dependencies), javascript)(exports, ...Object.values(dependencies));
  return exports[name];
}
const common = {
  useTranslation: () => ({ t: (key) => key }),
  useErrorHandler: () => ({ handleError() {} }),
  channelModelPriceSchema: { parse: (price) => price },
};
const A = { id: 'A', modelID: 'model-a', referenceID: 'revision-1', price: { items: [] } };

test('fresh price reads carry their captured project and abort signal and cannot turn absent nodes into empty prices', async () => {
  const calls = [];
  let response = { node: { id: 'channel-a', channelModelPrices: [A] } };
  const usePrices = loadHook('useChannelModelPrices', {
    ...common,
    useQuery: (options) => options,
    GET_CHANNEL_MODEL_PRICES_QUERY: 'prices',
    graphqlRequest: async (...args) => { calls.push(args); return response; },
  });
  const first = usePrices('channel-a', 'project-1');
  const second = usePrices('channel-a', 'project-2');
  assert.notDeepEqual(first.queryKey, second.queryKey);
  const controller = new AbortController();
  assert.deepEqual(await first.queryFn({ signal: controller.signal }), [A]);
  assert.deepEqual(calls[0][2], { 'X-Project-ID': 'project-1' });
  assert.equal(calls[0][3].signal, controller.signal);
  response = { node: null };
  await assert.rejects(first.queryFn({}), /price.loadUnavailable/);
  response = { node: { id: 'channel-b', channelModelPrices: [] } };
  await assert.rejects(first.queryFn({}), /price.loadUnavailable/);
  response = { node: { id: 'channel-a', channelModelPrices: [] } };
  assert.deepEqual(await first.queryFn({}), []);
});

test('conditional save sends original baseline and explicit empty replacement, and invalidates only its project/channel', async () => {
  const calls = [];
  const invalidations = [];
  const success = [];
  const save = loadHook('useSaveChannelModelPrices', {
    ...common,
    useMutation: (options) => options,
    useQueryClient: () => ({ invalidateQueries: (options) => invalidations.push(options) }),
    SAVE_CHANNEL_MODEL_PRICES_MUTATION: 'save',
    graphqlRequest: async (...args) => { calls.push(args); return { saveChannelModelPrices: [] }; },
    toast: { success: (message) => success.push(message), error() {} },
  })();
  const variables = { channelId: 'channel-a', projectId: 'project-1', input: [], expectedPrices: [{ id: 'A', modelId: 'model-a', referenceId: 'revision-1' }] };
  const result = await save.mutationFn(variables);
  assert.deepEqual(calls[0][1], { channelId: variables.channelId, input: [], expectedPrices: variables.expectedPrices });
  assert.deepEqual(calls[0][2], { 'X-Project-ID': 'project-1' });
  save.onSuccess(result, variables);
  assert.deepEqual(invalidations, [{ queryKey: ['channelModelPrices', 'project-1', 'channel-a'] }]);
  assert.deepEqual(success, ['channels.messages.savePricesSuccess']);
  await save.mutationFn({ ...variables, expectedPrices: [] });
  assert.deepEqual(calls[1][1].expectedPrices, []);
});

test('server stale rejection remains a failed save with reload guidance and no fallback write', async () => {
  const errors = [];
  let sends = 0;
  const save = loadHook('useSaveChannelModelPrices', {
    ...common,
    useMutation: (options) => options,
    useQueryClient: () => ({ invalidateQueries: () => assert.fail('failed save invalidated') }),
    SAVE_CHANNEL_MODEL_PRICES_MUTATION: 'save',
    graphqlRequest: async () => { sends++; throw new Error('CHANNEL_MODEL_PRICES_STALE'); },
    toast: { success: () => assert.fail('failed save announced success'), error: (message) => errors.push(message) },
  })();
  const input = [{ modelId: 'model-a', price: { items: [{ itemCode: 'prompt_tokens', pricing: { mode: 'usage_per_unit', usagePerUnit: '0' } }] } }];
  const before = structuredClone(input);
  await assert.rejects(save.mutationFn({ channelId: 'channel-a', projectId: 'project-1', input, expectedPrices: [] }), /CHANNEL_MODEL_PRICES_STALE/);
  assert.equal(sends, 1);
  assert.deepEqual(errors, ['price.stale']);
  assert.deepEqual(input, before);
});
