import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import test from 'node:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { createInstance } from 'i18next';
import { I18nextProvider } from 'react-i18next';
import { createServer } from 'vite';

// Exercise the actual card and shared controls through the same SSR loader as recent-routing.test.mjs.
test('monitor controls stay editable during probes without allowing duplicate probes or active-task deletion', async () => {
  const server = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, watch: null },
    appType: 'custom',
  });
  try {
    const { TaskCard } = await server.ssrLoadModule('/src/features/axo-monitor/components/task-card.tsx');
    const i18n = createInstance();
    await i18n.init({
      lng: 'en', fallbackLng: 'en', keySeparator: false, initImmediate: false,
      resources: { en: { translation: {} }, 'zh-CN': { translation: {} } },
    });
    const targets = [
      { channel_id: 3, model: 'model-a', credential_id: 'credential-1' },
      { channel_id: 3, model: 'model-b', credential_id: 'credential-1' },
    ];
    const emptyHistory = { total: 0, success_rate: 0, average_latency_ms: 0, iq_total: 0, iq_success_rate: 0, recent: [] };
    const task = {
      id: 'task-1', name: 'Monitor fixture', created_at: 0, updated_at: 0,
      targets, interval_minutes: 10, enabled: true, mode: 'basic',
      weekdays: 0, start_hour: 0, end_hour: 0, question: 'Saved question', answer: 'Saved answer',
      in_window: true, next_due_at: 0, next_target: targets[1], running_target: targets[0], running: true,
      rows: targets.map((target) => ({
        target, channel_name: 'Fixture channel', credential_label: 'Fixture credential',
        channel_enabled: false, credential_enabled: false, available: true, latest: null, history: emptyHistory,
      })),
    };
    const catalog = {
      timezone: 'UTC', default_question: '', default_answer: '',
      channels: [{
        id: 3, name: 'Fixture channel', type: 'openai', enabled: false,
        models: ['model-a', 'model-b'],
        credentials: [{ id: 'credential-1', label: 'Fixture credential', enabled: false }],
      }],
    };
    const unexpectedAction = () => { throw new Error('Rendering must not launch or mutate a task'); };
    const render = (currentTask, overrides = {}) => renderToStaticMarkup(createElement(I18nextProvider, { i18n }, createElement(TaskCard, {
      task: currentTask, catalog, probeBusy: true, writeBusy: false,
      onToggle: unexpectedAction, onEdit: unexpectedAction, onDelete: unexpectedAction,
      onRun: unexpectedAction, onHistory: unexpectedAction, onSample: unexpectedAction,
      ...overrides,
    })));
    const renderedButtons = (html) => html.match(/<button\b[\s\S]*?<\/button>/g) ?? [];
    const namedButtons = (html, label) => {
      const matching = renderedButtons(html).filter((button) => button.replace(/<[^>]*>/g, '').trim() === label);
      assert.ok(matching.length > 0, `Missing rendered control: ${label}`);
      return matching;
    };
    const isDisabled = (button) => /\sdisabled=""/.test(button.match(/^<button\b[^>]*>/)?.[0] ?? '');
    const expectEnabled = (html, label) => namedButtons(html, label).forEach((button) => assert.equal(isDisabled(button), false, `${label} should be enabled`));
    const expectDisabled = (html, label) => namedButtons(html, label).forEach((button) => assert.equal(isDisabled(button), true, `${label} should be disabled`));
    const expectSwitch = (html, disabled) => {
      const control = renderedButtons(html).find((button) => /role="switch"/.test(button));
      assert.ok(control, 'Missing scheduling switch');
      assert.equal(isDisabled(control), disabled);
    };

    const active = render(task);
    expectEnabled(active, 'Edit');
    expectSwitch(active, false);
    expectDisabled(active, 'Run next');
    expectDisabled(active, 'Response check');
    expectDisabled(active, 'Answer check');
    expectDisabled(active, 'Delete');
    assert.match(active, />Route OFF<\/span>/);
    assert.doesNotMatch(active, /Fixture credential|Credential OFF|Credential ON/);
    assert.match(active, /data-monitor-task-running="true"/);
    assert.match(active, /data-monitor-group-running="true"/);
    assert.match(active, /data-monitor-row-active="true"/);
    assert.match(active, /data-monitor-row-next="true"/);
    assert.match(active, /Probing now/);
    assert.match(active, /bg-indigo-100/);
    assert.doesNotMatch(active, /Recent probe samples, newest on the right/);
    const taskDetails = active.match(/<details\b[^>]*>/g) ?? [];
    assert.equal(taskDetails.length, 0);

    const idleTask = { ...task, id: 'task-2', running: false, running_target: undefined };
    const unrelated = render(idleTask);
    expectEnabled(unrelated, 'Edit');
    expectEnabled(unrelated, 'Delete');
    expectSwitch(unrelated, false);
    expectDisabled(unrelated, 'Run next');
    expectDisabled(unrelated, 'Response check');
    expectDisabled(unrelated, 'Answer check');

    const ready = render(idleTask, { probeBusy: false });
    expectEnabled(ready, 'Run next');
    expectEnabled(ready, 'Response check');
    expectEnabled(ready, 'Answer check');
    expectSwitch(ready, false);
    assert.doesNotMatch(ready, /Next question:/, 'single-question cards need no extra hint');

    const stoppedCredential = render({
      ...idleTask,
      rows: [{ ...idleTask.rows[0], available: false, credential_disabled: true }],
    }, { probeBusy: false });
    expectDisabled(stoppedCredential, 'Response check');
    expectDisabled(stoppedCredential, 'Answer check');
    assert.match(stoppedCredential, /Credential disabled; no request sent/);

    const bankTask = {
      ...idleTask, question: '', answer: '', questions: [
        { id: 'off', question: 'Skipped prompt', answer: 'Skip', enabled: false },
        { id: 'a', question: 'Prompt A', answer: 'Expected A', enabled: true },
        { id: 'b', question: 'Prompt B', answer: 'Expected B', enabled: true },
      ],
      rows: idleTask.rows.map((row, i) => ({ ...row, next_question_id: i === 0 ? 'b' : 'a' })),
    };
    const bankCard = render(bankTask, { probeBusy: false });
    expectEnabled(bankCard, 'Answer check');
    assert.deepEqual([...bankCard.matchAll(/Next question: (\d+)/g)].map(([, n]) => n), ['3', '2']);
    assert.doesNotMatch(bankCard, /Prompt [AB]|Expected [AB]/, 'show position, not whole prompts or answers on every row');
    const pausedBank = render({ ...bankTask, mode: 'iq', question: 'Old scalar', answer: 'Old answer', questions: bankTask.questions.map((q) => ({ ...q, enabled: false })) }, { probeBusy: false });
    expectDisabled(pausedBank, 'Answer check');
    expectDisabled(pausedBank, 'Run next');
    expectEnabled(pausedBank, 'Response check');
    assert.doesNotMatch(pausedBank, /Next question:/);

    const unreportedManual = render(idleTask, { manualRunning: true });
    expectEnabled(unreportedManual, 'Edit');
    expectSwitch(unreportedManual, false);
    expectDisabled(unreportedManual, 'Delete');
    expectDisabled(unreportedManual, 'Run next');

    const writing = render(task, { writeBusy: true });
    expectDisabled(writing, 'Edit');
    expectDisabled(writing, 'Delete');
    expectSwitch(writing, true);

    const sample = {
      id: 'sample-1', task_id: task.id, target: targets[0], channel_name: 'Fixture channel', credential_label: 'Fixture credential',
      source: 'scheduled', mode: 'iq', probed_at: 1794614400000, latency_ms: 52634, ok: true,
      reply: 'Full response only in the chosen sample dialog', error: '',
      question: 'Captured question', expected_answer: 'Captured answer', iq_answer: 'Other answer', iq_correct: false,
    };
    const failed = { ...sample, id: 'sample-2', probed_at: sample.probed_at + 1000, ok: false };
    const success = { ...sample, id: 'sample-3', probed_at: sample.probed_at + 2000, iq_correct: true };
    const older = Array.from({ length: 12 }, (_, i) => ({ ...sample, id: `old-${i}`, probed_at: sample.probed_at - 1000 * (12 - i), latency_ms: 90000 }));
    const sampledTask = { ...task, rows: [{ ...task.rows[0], latest: success, history: { ...emptyHistory, total: 15, success_rate: 2 / 3, average_latency_ms: sample.latency_ms, iq_total: 2, iq_success_rate: 0.5, recent: [...older, sample, failed, success] } }, task.rows[1]] };
    const sampled = render(sampledTask);
    assert.match(sampled, /aria-label="Recent probe samples, newest on the right"/);
    assert.deepEqual([...sampled.matchAll(/<button\b[^>]*title="[^"]*52\.63 s"[^>]*>([✓!×])<\/button>/g)].map(([, symbol]) => symbol), ['×', '!', '✓']);
    assert.equal([...sampled.matchAll(/title="[^"]*90 s"/g)].length, 7);
    assert.doesNotMatch(sampled, /Full response only in the chosen sample dialog/);
    assert.doesNotMatch(sampled, /Captured question/);
    assert.match(sampled, /title="[^"]*52\.63 s"/);
    assert.match(sampled, /24h avg\. latency<\/dt><dd[^>]*>52\.63 s<\/dd>/);

    await i18n.changeLanguage('zh-CN');
    const chinese = render(task);
    expectEnabled(chinese, '编辑');
    expectSwitch(chinese, false);
    expectDisabled(chinese, '响应检测');
    expectDisabled(chinese, '答题校验');
    assert.doesNotMatch(chinese, /路由停用 ≠ 跳过监控/);
    assert.match(chinese, /正在测试/);
    assert.match(chinese, /下个/);
    const chineseSamples = render(sampledTask);
    assert.match(chineseSamples, /title="[^"]*52\.63 秒"/);
    assert.match(chineseSamples, /24 小时平均延迟<\/dt><dd[^>]*>52\.63 秒<\/dd>/);
    const { SampleDetails } = await server.ssrLoadModule('/src/features/axo-monitor/components/shared.tsx');
    const details = renderToStaticMarkup(createElement(I18nextProvider, { i18n }, createElement(SampleDetails, { sample })));
    assert.match(details, /<span>52\.63 秒<\/span>/);
    const noticeSample = { ...failed, iq_correct: undefined, error: 'probe_not_applicable: Allowed clients only.' };
    const noticeDetails = renderToStaticMarkup(createElement(I18nextProvider, { i18n }, createElement(SampleDetails, { sample: noticeSample })));
    assert.match(noticeDetails, /探针不适用/);
    assert.match(noticeDetails, /Allowed clients only/);
    assert.doesNotMatch(noticeDetails, /probe_not_applicable:|>失败<|>OK</);
  } finally {
    await server.close();
  }
});
