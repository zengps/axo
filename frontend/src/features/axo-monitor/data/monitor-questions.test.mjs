import assert from 'node:assert/strict';
import test, { after, before } from 'node:test';
import { fileURLToPath } from 'node:url';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

let server, monitorApi, taskInput, prepareQuestions, newQuestion, taskQuestions, defaultQuestionBank, questionDisplayTitle, resolveSharedQuestions, prepareSharedTaskSubmission, QuestionBankEditor;
before(async () => {
  server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  ({ monitorApi, taskInput } = await server.ssrLoadModule('/src/features/axo-monitor/data/monitor.ts'));
  ({
    prepareQuestions, newQuestion, taskQuestions, defaultQuestionBank, questionDisplayTitle,
    resolveSharedQuestions, prepareSharedTaskSubmission,
  } = await server.ssrLoadModule('/src/features/axo-monitor/lib/question-bank.ts'));
  ({ QuestionBankEditor } = await server.ssrLoadModule('/src/features/axo-monitor/components/question-bank-editor.tsx'));
});
after(() => server?.close());

const en = (english) => english;
const config = {
  name: 'Offline monitor', targets: [{ channel_id: 7, model: 'model', credential_id: 'c' }],
  interval_minutes: 17, weekdays: 65, start_hour: 22, end_hour: 8, enabled: false, mode: 'basic',
};
const original = { id: 'legacy', question: 'A custom question?', answer: 'Custom answer', enabled: true };

test('editing a legacy pair preserves its identity; new items start blank and do not overwrite it', () => {
  const task = { ...config, question: original.question, answer: original.answer };
  const draft = taskInput(task);
  assert.deepEqual(taskQuestions(draft), [original]);
  const added = newQuestion();
  assert.notEqual(added.id, newQuestion().id);
  assert.notEqual(added.id, original.id);
  assert.deepEqual([added.question, added.answer], ['', '']);
  const edited = { ...added, question: '  Second? ', answer: ' 2 ' };
  const { fields } = prepareQuestions({ ...draft, questions: [edited, { ...original, enabled: false }] }, en);
  assert.deepEqual(fields, {
    questions: [{ ...added, question: 'Second?', answer: '2' }, { ...original, enabled: false }], question: 'Second?', answer: '2',
  });
  assert.deepEqual(taskQuestions(task), [original], 'discarding the draft leaves the old pair untouched');
  assert.deepEqual(prepareQuestions({ ...draft, questions: [] }, en).fields, { questions: [], question: '', answer: '' }, 'removing the last pair must not resurrect the legacy question');
  const partial = { ...task, answer: '' };
  assert.deepEqual(prepareQuestions(taskInput(partial), en).fields, { question: original.question, answer: '' }, 'unrelated basic edits preserve old partial scalar drafts');
});

test('banks validate every pair but only Answer check requires an enabled question', () => {
  const off = { ...original, enabled: false };
  const basic = { ...config, question: '', answer: '', questions: [off] };
  assert.deepEqual(prepareQuestions(basic, en).fields, { questions: [off], question: '', answer: '' });
  assert.ok(prepareQuestions({ ...basic, mode: 'iq' }, en).issue);
  assert.equal(prepareQuestions({ ...basic, questions: [original, { ...off, id: 'incomplete', question: ' ' }] }, en).issue.index, 1);
  const long = { ...original, answer: '答'.repeat(667) };
  assert.equal(prepareQuestions({ ...basic, questions: [long] }, en).issue.field, 'answer', '2,001 UTF-8 bytes is too long even for a short string');
  assert.ok(prepareQuestions({ ...basic, questions: Array.from({ length: 51 }, (_, n) => ({ ...original, id: String(n) })) }, en).issue);
});

test('full edits preserve question order while scheduling never overwrites targets or questions', async (t) => {
  const questions = [{ ...original, enabled: false }, { id: 'b', question: 'B?', answer: 'B', enabled: true }, { id: 'a', question: 'A?', answer: 'A', enabled: true }];
  const view = {
    ...config, id: 'task-1', question: 'B?', answer: 'B', questions,
    running: true, next_target: config.targets[0], rows: [{ target: config.targets[0], next_question_id: 'a' }],
  };
  const writes = [];
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    writes.push({ url, method: init.method, body: JSON.parse(init.body) });
    return Response.json(view);
  });
  await monitorApi.update(view.id, { ...taskInput(view), enabled: true });
  await monitorApi.schedule(view.id, false);
  assert.deepEqual(writes, [{
    url: '/admin/axo/monitor/tasks/task-1', method: 'PUT', body: { ...config, enabled: true, question: 'B?', answer: 'B', questions },
  }, { url: '/admin/axo/monitor/tasks/task-1/schedule', method: 'PUT', body: { enabled: false } }]);
});

test('question titles trim, validate byte limit, and default candy question resolves to 糖果题', () => {
  const catalog = {
    default_question_title: '糖果题',
    default_question: 'Candy prompt',
    default_answer: '21',
    default_questions: [
      { id: 'legacy', title: '糖果题', question: 'Candy prompt', answer: '21', enabled: true },
      { id: 'q2', title: '逻辑题', question: 'Logic?', answer: '48', enabled: true },
    ],
  };
  assert.deepEqual(defaultQuestionBank(catalog).map((item) => item.title), ['糖果题', '逻辑题']);
  assert.equal(questionDisplayTitle({ question: 'Candy prompt' }, catalog, en), '糖果题');
  assert.equal(questionDisplayTitle({ title: '自定义标题', question: 'Candy prompt' }, catalog, en), '自定义标题');
  const titled = prepareQuestions({ ...config, question: '', answer: '', questions: [{ ...original, title: '  糖果题  ' }] }, en);
  assert.equal(titled.fields.questions[0].title, '糖果题');
  const longTitle = prepareQuestions({ ...config, question: '', answer: '', questions: [{ ...original, title: '题'.repeat(67) }] }, en);
  assert.equal(longTitle.issue.field, 'title');
});

test('shared question bank resolves existing/empty/fresh states and prevents stale overwrites', () => {
  const defaults = [
    { id: 'legacy', title: '糖果题', question: 'Candy prompt', answer: '21', enabled: true },
    { id: 'q2', title: '逻辑题', question: 'Logic?', answer: '48', enabled: true },
  ];
  const baseCatalog = {
    default_question_title: '糖果题',
    default_question: 'Candy prompt',
    default_answer: '21',
    default_questions: defaults,
  };

  // Fresh uninitialized instance seeds defaults for Create task.
  const fresh = resolveSharedQuestions({ ...baseCatalog, questions_revision: 'unset' });
  assert.equal(fresh.seededFromDefaults, true);
  assert.equal(fresh.revision, 'unset');
  assert.equal(fresh.questions.length, 2);

  // Explicit empty shared bank stays empty on Create task (never resurrects defaults).
  const emptyBank = resolveSharedQuestions({ ...baseCatalog, questions: [], questions_revision: 'rev-empty' });
  assert.equal(emptyBank.seededFromDefaults, false);
  assert.deepEqual(emptyBank.questions, []);
  assert.equal(emptyBank.revision, 'rev-empty');

  // Faster-polled task bank takes precedence over older catalog when revision moved past baseBankRevision.
  const moved = resolveSharedQuestions(
    { ...baseCatalog, questions: [defaults[0]], questions_revision: 'rev-1' },
    { question: 'Candy prompt', answer: '21', questions: defaults, questions_revision: 'rev-2' },
    'rev-1'
  );
  assert.equal(moved.revision, 'rev-2');
  assert.equal(moved.questions.length, 2);

  // Untouched bank edit omits questions & questions_revision so stale drafts never overwrite newer bank.
  const untouched = prepareSharedTaskSubmission({
    input: { ...config, question: 'Candy prompt', answer: '21', questions: defaults, questions_revision: 'rev-1' },
    name: 'Renamed',
    intervalMinutes: 30,
    isEdit: true,
    draftQuestions: defaults,
    bankDirty: false,
    seededFromDefaults: false,
    baseBankRevision: 'rev-1',
  }, en);
  assert.ok('payload' in untouched);
  assert.equal('questions' in untouched.payload, false);
  assert.equal('questions_revision' in untouched.payload, false);

  // Modified bank edit sends questions + baseBankRevision.
  const modified = prepareSharedTaskSubmission({
    input: { ...config, mode: 'iq', question: '', answer: '' },
    name: 'Edited',
    intervalMinutes: 15,
    isEdit: true,
    draftQuestions: [...defaults, { id: 'q3', title: '新题', question: 'Q3?', answer: '3', enabled: true }],
    bankDirty: true,
    seededFromDefaults: false,
    baseBankRevision: 'rev-2',
  }, en);
  assert.ok('payload' in modified);
  assert.equal(modified.payload.questions.length, 3);
  assert.equal(modified.payload.questions_revision, 'rev-2');

  // Emptying bank from a Basic task is blocked when another IQ task exists, allowed when none exists.
  const blockedEmpty = prepareSharedTaskSubmission({
    input: { ...config, mode: 'basic', question: '', answer: '' },
    name: 'Basic task',
    intervalMinutes: 15,
    isEdit: true,
    draftQuestions: [],
    bankDirty: true,
    seededFromDefaults: false,
    baseBankRevision: 'rev-2',
    otherIQTaskNames: ['哈基米'],
  }, en);
  assert.ok('issue' in blockedEmpty);
  assert.match(blockedEmpty.issue.message, /哈基米/);

  const allowedEmpty = prepareSharedTaskSubmission({
    input: { ...config, mode: 'basic', question: '', answer: '' },
    name: 'Basic task',
    intervalMinutes: 15,
    isEdit: true,
    draftQuestions: [],
    bankDirty: true,
    seededFromDefaults: false,
    baseBankRevision: 'rev-2',
    otherIQTaskNames: [],
  }, en);
  assert.ok('payload' in allowedEmpty);
  assert.deepEqual(allowedEmpty.payload.questions, []);
  assert.equal(allowedEmpty.payload.questions_revision, 'rev-2');
});

test('QuestionBankEditor clearly states shared scope before saving and shows stale reload notice', async () => {
  const i18n = createInstance();
  await i18n.init({
    lng: 'zh-CN', fallbackLng: 'en', keySeparator: false, initImmediate: false,
    resources: { en: { translation: {} }, 'zh-CN': { translation: {} } },
  });
  const catalog = {
    channels: [], timezone: 'UTC', default_question_title: '糖果题', default_question: 'Candy', default_answer: '21',
  };
  const render = (props = {}) => renderToStaticMarkup(createElement(
    I18nextProvider,
    { i18n },
    createElement(QuestionBankEditor, {
      id: 'qbank', questions: [original], openQuestion: null, onOpenQuestion: () => {},
      onChange: () => {}, catalog, disabled: false, issue: null, ...props,
    })
  ));
  const zh = render();
  assert.match(zh, /共用题库/);
  assert.match(zh, /同实例全部监控任务共用此题库/);
  assert.doesNotMatch(zh, /载入最新题库/);

  const zhStale = render({ stale: true, onReloadLatest: () => {} });
  assert.match(zhStale, /共用题库已在别处更新/);
  assert.match(zhStale, /载入最新题库/);

  await i18n.changeLanguage('en');
  const enStale = render({ stale: true, onReloadLatest: () => {} });
  assert.match(enStale, /Shared question bank/);
  assert.match(enStale, /Shared by all monitor tasks on this instance/);
  assert.match(enStale, /Load latest bank/);
});
