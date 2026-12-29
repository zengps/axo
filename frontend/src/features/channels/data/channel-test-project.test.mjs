import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import test from 'node:test';
import ts from 'typescript';
import { z } from 'zod';
import { createInstance } from 'i18next';

const channelsSource = readFileSync(join(import.meta.dirname, 'channels.ts'), 'utf8');
const channelsFile = ts.createSourceFile('channels.ts', channelsSource, ts.ScriptTarget.Latest, true);
const noticeSource = readFileSync(join(import.meta.dirname, '../../../lib/probe-notice.ts'), 'utf8');
const noticeJs = ts.transpileModule(noticeSource, { compilerOptions: { module: ts.ModuleKind.ESNext } }).outputText;
const { probeNoticeReason } = await import(`data:text/javascript;base64,${Buffer.from(noticeJs).toString('base64')}`);
const schemaSource = readFileSync(join(import.meta.dirname, 'schema.ts'), 'utf8');
const schemaFile = ts.createSourceFile('schema.ts', schemaSource, ts.ScriptTarget.Latest, true);
const schemaNames = ['testAPIKeyResultSchema', 'testChannelAPIKeysPayloadSchema'];
const schemaJs = ts.transpileModule(schemaFile.statements.filter((statement) => ts.isVariableStatement(statement)
  && statement.declarationList.declarations.some((declaration) => schemaNames.includes(declaration.name.getText(schemaFile))))
  .map((statement) => statement.getText(schemaFile)).join('\n'), {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 },
}).outputText;
const schemas = {};
new Function('exports', 'z', 'probeNoticeReason', schemaJs)(schemas, z, probeNoticeReason);

function loadHook(name, dependencies) {
  const declaration = channelsFile.statements.find((statement) => ts.isFunctionDeclaration(statement) && statement.name?.text === name);
  dependencies = { ...schemas, ...dependencies };
  assert.ok(declaration, `${name} is present`);
  const javascript = ts.transpileModule(declaration.getText(channelsFile), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 },
  }).outputText;
  const exports = {};
  new Function('exports', 'probeNoticeReason', ...Object.keys(dependencies), javascript)(exports, probeNoticeReason, ...Object.values(dependencies));
  return exports[name];
}

for (const [hookName, operation, responseField] of [
  ['useTestChannel', 'TEST_CHANNEL_MUTATION', 'testChannel'],
  ['useTestChannelAPIKeys', 'TEST_CHANNEL_API_KEYS_MUTATION', 'testChannelAPIKeys'],
  ['useTestChannelAPIKey', 'TEST_CHANNEL_API_KEY_MUTATION', 'testChannelAPIKey'],
]) {
  test(`${hookName} logs in the selected project without adding sends or changing a failed result`, async () => {
    const requests = [];
    const invalidations = [];
    const errors = [];
    const single = { keyPrefix: 'fixt****-key', latency: 0.1, success: false, error: 'upstream failure', disabled: false };
    const payload = responseField === 'testChannelAPIKeys'
      ? { channelID: 'fixture', failedCount: 1, successCount: 0, total: 1, results: [single] }
      : single;
    const hook = loadHook(hookName, {
      useTranslation: () => ({ t: (key) => key }),
      useErrorHandler: () => ({ handleError: (error) => errors.push(error) }),
      useQueryClient: () => ({ invalidateQueries: (options) => invalidations.push(options) }),
      useSelectedProjectId: () => 'gid://axonhub/Project/42',
      useMutation: (options) => options,
      graphqlRequest: async (...args) => {
        requests.push(args);
        return { [responseField]: payload };
      },
      [operation]: operation,
      toast: { success: () => assert.fail('upstream failure cannot be reported as success'), error: () => {} },
    });
    const mutation = hook({ silent: true });
    const result = await mutation.mutationFn({ channelID: 'gid://axonhub/Channel/7', modelID: 'fixture', key: 'fixture-key' });
    assert.deepEqual(result, responseField === 'testChannelAPIKeys' ? { ...payload, notApplicableCount: 0 } : payload);
    assert.equal(requests.length, 1);
    assert.deepEqual(requests[0][2], { 'X-Project-ID': 'gid://axonhub/Project/42' });
    mutation.onSuccess?.(result);
    await mutation.onSettled();
    assert.deepEqual(invalidations, [{ queryKey: ['requests'] }]);
    assert.deepEqual(errors, []);
    assert.equal(requests.length, 1);
  });

  test(`${hookName} leaves unselected project resolution to the server`, async () => {
    let headers;
    const hook = loadHook(hookName, {
      useTranslation: () => ({ t: (key) => key }),
      useErrorHandler: () => ({ handleError: () => {} }),
      useQueryClient: () => ({ invalidateQueries: () => {} }),
      useSelectedProjectId: () => null,
      useMutation: (options) => options,
      graphqlRequest: async (_operation, _input, customHeaders) => {
        headers = customHeaders;
        const result = { keyPrefix: 'fixture', latency: 0, success: false, disabled: false };
        return { [responseField]: responseField === 'testChannelAPIKeys'
          ? { channelID: 'fixture', failedCount: 1, successCount: 0, total: 1, results: [result] } : result };
      },
      [operation]: operation,
      toast: { success: () => {}, error: () => {} },
    });
    await hook({ silent: true }).mutationFn({ channelID: 'gid://axonhub/Channel/7', key: 'fixture-key' });
    assert.equal(headers, undefined);
  });
}

test('an upstream notice is informational, not proof the channel passed or the model should be removed', async () => {
  const toasts = [];
  let reply = { success: false, error: 'probe_not_applicable: This endpoint requires a supported client.' };
  const hook = loadHook('useTestChannel', {
    useTranslation: () => ({ t: (key) => key }), useErrorHandler: () => ({}), useQueryClient: () => ({}),
    useSelectedProjectId: () => null, useMutation: (options) => options, TEST_CHANNEL_MUTATION: 'test',
    graphqlRequest: async () => ({ testChannel: reply }),
    toast: { info: (...args) => toasts.push(['info', ...args]), error: (...args) => toasts.push(['error', ...args]) },
  })();
  const limited = await hook.mutationFn({ channelID: 'fixture' });
  assert.equal(limited.notApplicable, true);
  assert.equal(limited.success, false);
  assert.equal(limited.error, 'This endpoint requires a supported client.');
  hook.onSuccess(limited);
  reply = { success: false, error: 'HTTP 429: busy' };
  const failed = await hook.mutationFn({ channelID: 'fixture' });
  assert.equal(failed.notApplicable, undefined);
  hook.onSuccess(failed);
  assert.deepEqual(toasts.map(([level]) => level), ['info', 'error']);
});

test('single Key results classify provider notices without changing successful, failed or disabled results', async () => {
  let reply;
  const requests = [];
  const mutation = loadHook('useTestChannelAPIKey', {
    useQueryClient: () => ({ invalidateQueries() {} }), useSelectedProjectId: () => null,
    useMutation: (options) => options, TEST_CHANNEL_API_KEY_MUTATION: 'test-key',
    graphqlRequest: async (...args) => { requests.push(args); return { testChannelAPIKey: reply }; },
  })();
  const base = { keyPrefix: 'fixt****-key', success: false, latency: 2.75, disabled: false };
  for (const [changes, expected] of [
    [{ error: 'probe_not_applicable:  Supported clients only.  ' }, { error: 'Supported clients only.', notApplicable: true }],
    [{ error: 'probe_not_applicable:' }, { error: '', notApplicable: true }],
    [{ error: 'HTTP 429: busy' }, { error: 'HTTP 429: busy' }],
    [{ error: 'provider quoted probe_not_applicable: in an ordinary failure' }, { error: 'provider quoted probe_not_applicable: in an ordinary failure' }],
    [{ success: true, error: null }, { success: true, error: null }],
    [{ success: true, error: 'probe_not_applicable: ignored on success' }, { success: true, error: 'probe_not_applicable: ignored on success' }],
    [{ disabled: true, error: 'probe_not_applicable:  Client restriction. ' }, { disabled: true, error: 'Client restriction.', notApplicable: true }],
  ]) {
    reply = { ...base, ...changes };
    const original = { ...reply };
    const result = await mutation.mutationFn({ channelID: 'fixture', key: 'synthetic-key', modelID: 'fixture-model' });
    assert.deepEqual(result, { ...base, ...expected });
    assert.deepEqual(reply, original, 'classification must not mutate the transport result');
  }
  assert.equal(requests.length, 7, 'classification must not send retries or extra test requests');
  assert.deepEqual(requests[0].slice(0, 2), ['test-key', { channelID: 'fixture', key: 'synthetic-key', modelID: 'fixture-model' }]);
});

test('batch Key results keep neutral notices out of failures and choose informative, failed or successful notifications', async () => {
  const messages = [];
  let reply;
  let requests = 0;
  const mutation = loadHook('useTestChannelAPIKeys', {
    useTranslation: () => ({ t: (key, values) => ({ key, ...values }) }),
    useErrorHandler: () => ({ handleError: assert.fail }), useQueryClient: () => ({ invalidateQueries() {} }),
    useSelectedProjectId: () => null, useMutation: (options) => options, TEST_CHANNEL_API_KEYS_MUTATION: 'test-keys',
    graphqlRequest: async () => { requests++; return { testChannelAPIKeys: reply }; },
    toast: Object.fromEntries(['info', 'error', 'success'].map((level) => [level, (message) => messages.push({ level, ...message })])),
  })();
  const key = (keyPrefix, success, error = null) => ({ keyPrefix, success, error, latency: 1.25, disabled: false });
  const notice = key('notice', false, 'probe_not_applicable: Allowed clients only.');
  const failed = key('failed', false, 'HTTP 503: busy');
  const success = key('success', true);
  for (const [results, level, failures, notices] of [
    [[notice], 'info', 0, 1], [[success, notice], 'info', 0, 1],
    [[notice, failed, success], 'error', 1, 1], [[failed], 'error', 1, 0], [[success], 'success', 0, 0],
  ]) {
    reply = { channelID: 'fixture', total: results.length, successCount: results.filter((result) => result.success).length,
      failedCount: results.filter((result) => !result.success).length, results };
    const original = structuredClone(reply);
    const result = await mutation.mutationFn({ channelID: 'fixture' });
    assert.equal(result.failedCount, failures);
    assert.equal(result.notApplicableCount, notices);
    assert.equal(result.successCount + result.failedCount + result.notApplicableCount, result.total);
    assert.deepEqual(result.results.map((result) => [result.keyPrefix, result.success, result.latency, result.disabled]),
      results.map((result) => [result.keyPrefix, result.success, result.latency, result.disabled]));
    assert.equal(result.results.find((result) => result.keyPrefix === 'notice')?.error, notices ? 'Allowed clients only.' : undefined);
    assert.deepEqual(reply, original);
    mutation.onSuccess(result);
    assert.deepEqual(messages.at(-1), notices
      ? { level, key: 'channels.dialogs.testAPIKeys.resultSummary', success: result.successCount, failed: failures, notApplicable: notices, total: result.total }
      : { level, key: 'channels.dialogs.testAPIKeys.successSummary', success: result.successCount, total: result.total });
  }
  assert.equal(requests, 5);
  const silent = loadHook('useTestChannelAPIKeys', {
    useTranslation: () => ({ t: assert.fail }), useErrorHandler: () => ({}), useQueryClient: () => ({}),
    useSelectedProjectId: () => null, useMutation: (options) => options,
    toast: { info: assert.fail, error: assert.fail, success: assert.fail },
  })({ silent: true });
  silent.onSuccess(schemas.testChannelAPIKeysPayloadSchema.parse({ channelID: 'fixture', total: 1, successCount: 0, failedCount: 1, results: [notice] }));
});

test('neutral probe labels and batch summaries remain consistent in both translations', async () => {
  const i18n = createInstance();
  const resources = Object.fromEntries(['en', 'zh-CN'].map((language) => [language, {
    translation: JSON.parse(readFileSync(join(import.meta.dirname, `../../../locales/${language}/channels.json`), 'utf8')),
  }]));
  await i18n.init({ lng: 'en', keySeparator: false, resources });
  for (const [language, label, summary] of [
    ['en', 'Probe not applicable', 'Keys: 1 passed, 1 failed, 1 probe not applicable (3 total)'],
    ['zh-CN', '探针不适用', '密钥：1 个通过，1 个失败，1 个探针不适用（共 3 个）'],
  ]) {
    await i18n.changeLanguage(language);
    assert.equal(i18n.t('channels.dialogs.test.notApplicable'), label);
    assert.equal(i18n.t('channels.dialogs.testAPIKeys.resultSummary', { success: 1, failed: 1, notApplicable: 1, total: 3 }), summary);
  }
});

test('request source filter exposes test logs using the existing localized label', () => {
  const toolbar = readFileSync(join(import.meta.dirname, '../../requests/components/data-table-toolbar.tsx'), 'utf8');
  const sources = toolbar.slice(toolbar.indexOf('const requestSources = ['), toolbar.indexOf('return (', toolbar.indexOf('const requestSources = [')));
  assert.match(sources, /value: 'test',\s*label: t\('requests\.source\.test'\)/);
});
