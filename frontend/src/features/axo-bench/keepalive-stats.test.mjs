import { createServer } from 'vite';
import assert from 'node:assert/strict';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

let vite;
let stats;
let data;

test.before(async () => {
  vite = await createServer({
    configFile: false,
    root: fileURLToPath(new URL('../../../', import.meta.url)),
    resolve: { alias: { '@': fileURLToPath(new URL('../../', import.meta.url)) } },
    esbuild: { jsx: 'automatic' },
    optimizeDeps: { noDiscovery: true, include: [] },
    server: { middlewareMode: true, hmr: false, ws: false, watch: null },
    appType: 'custom',
  });
  stats = await vite.ssrLoadModule('/src/features/axo-bench/keepalive-stats.ts');
  data = await vite.ssrLoadModule('/src/features/axo-bench/data.ts');
});

test.after(async () => {
  await vite?.close();
});

function completed(id, day, overrides = {}) {
  const created = new Date(Date.UTC(2026, 0, day, 10, 0, 0));
  const finished = new Date(created.getTime() + 5000);
  return {
    id,
    channel_id: 'alpha',
    channel: 'Alpha',
    model: 'Model-X',
    status: 'completed',
    created_at: created.toISOString(),
    finished_at: finished.toISOString(),
    task_id: 'task-paper',
    task_category: '论文',
    ...overrides,
  };
}

test('groups multi-channel and same-model samples by channel/model without mixing boundaries', () => {
  const runs = [
    completed('a1', 1, { channel_id: 'c1', channel: 'Channel A', model: 'gpt-5', tool_calls: 2, tool_calls_known: true }),
    completed('a2', 2, { channel_id: 'c1', channel: 'Channel A', model: 'gpt-5', tool_calls: 4, tool_calls_known: true }),
    completed('a3', 3, { channel_id: 'c1', channel: 'Channel A', model: 'gpt-5', tool_calls: 6, tool_calls_known: true }),
    completed('b1', 4, { channel_id: 'c2', channel: 'Channel B', model: 'gpt-5', tool_calls: 10, tool_calls_known: true }),
    completed('b2', 5, { channel_id: 'c2', channel: 'Channel B', model: 'gpt-5', tool_calls: 12, tool_calls_known: true }),
    completed('b3', 6, { channel_id: 'c2', channel: 'Channel B', model: 'gpt-5', tool_calls: 14, tool_calls_known: true }),
    completed('c1', 7, { channel_id: 'c1', channel: 'Channel A', model: 'claude-x', tool_calls: 9, tool_calls_known: true }),
  ];
  const summary = stats.computeTaskStatsById(runs).get('task-paper');
  assert.ok(summary);
  assert.equal(summary.overall.sampleCount, 7);
  assert.equal(summary.targets.length, 3);
  const byKey = new Map(summary.targets.map((row) => [row.key, row]));
  const a = byKey.get(data.targetKey('c1', 'gpt-5'));
  const b = byKey.get(data.targetKey('c2', 'gpt-5'));
  const c = byKey.get(data.targetKey('c1', 'claude-x'));
  assert.ok(a && b && c);
  assert.equal(a.stats.avgToolCalls, 4);
  assert.equal(a.stats.level, 'medium');
  assert.equal(b.stats.avgToolCalls, 12);
  assert.equal(b.stats.level, 'complex');
  assert.equal(c.stats.levelStatus, 'insufficient');
  assert.equal(c.stats.level, null);
});

test('excludes failed, stopped and running samples from averages and counts', () => {
  const runs = [
    completed('ok1', 1, { tool_calls: 4, tool_calls_known: true }),
    completed('ok2', 2, { tool_calls: 6, tool_calls_known: true }),
    completed('ok3', 3, { tool_calls: 8, tool_calls_known: true }),
    completed('fail', 4, { status: 'failed', tool_calls: 100, tool_calls_known: true }),
    completed('stop', 5, { status: 'stopped', tool_calls: 100, tool_calls_known: true }),
    completed('run', 6, { status: 'running', tool_calls: 100, tool_calls_known: true }),
  ];
  const summary = stats.computeTaskStatsById(runs).get('task-paper');
  assert.ok(summary);
  assert.equal(summary.overall.sampleCount, 3);
  assert.equal(summary.overall.avgToolCalls, 6);
  assert.equal(summary.overall.levelStatus, 'ready');
  assert.equal(summary.overall.level, 'medium');
});

test('unknown tool_calls returns unknown level and is never treated as zero', () => {
  const runs = [
    completed('u1', 1, { tool_calls: 12, tool_calls_known: false }),
    completed('u2', 2, { tool_calls: 12, tool_calls_known: false }),
    completed('u3', 3, { tool_calls: 12, tool_calls_known: false }),
  ];
  const summary = stats.computeTaskStatsById(runs).get('task-paper');
  assert.ok(summary);
  assert.equal(summary.overall.sampleCount, 3);
  assert.equal(summary.overall.knownToolCallsCount, 0);
  assert.equal(summary.overall.unknownToolCallsCount, 3);
  assert.equal(summary.overall.avgToolCalls, null);
  assert.equal(summary.overall.levelStatus, 'unknown');
  assert.equal(summary.overall.level, null);
});

test('mixed known and unknown tool calls averages known only and flags insufficient until 3 known samples', () => {
  const mixed = [
    completed('k1', 1, { tool_calls: 2, tool_calls_known: true }),
    completed('k2', 2, { tool_calls: 8, tool_calls_known: true }),
    completed('u1', 3, { tool_calls: 999, tool_calls_known: false }),
  ];
  const summary = stats.computeTaskStatsById(mixed).get('task-paper');
  assert.ok(summary);
  assert.equal(summary.overall.sampleCount, 3);
  assert.equal(summary.overall.knownToolCallsCount, 2);
  assert.equal(summary.overall.unknownToolCallsCount, 1);
  assert.equal(summary.overall.avgToolCalls, 5);
  assert.equal(summary.overall.levelStatus, 'insufficient');
  assert.equal(summary.overall.level, null);

  const allUnknown = [
    completed('u1', 1, { tool_calls_known: false }),
    completed('u2', 2, { tool_calls_known: false }),
    completed('u3', 3, { tool_calls_known: false }),
  ];
  const unknown = stats.computeTaskStatsById(allUnknown).get('task-paper');
  assert.ok(unknown);
  assert.equal(unknown.overall.avgToolCalls, null);
  assert.equal(unknown.overall.levelStatus, 'unknown');
  assert.equal(unknown.overall.level, null);
});

test('difficulty filters estimate from messages until measured tool calls determine the level', () => {
  const samples = [1, 2, 3].map((day) => completed('reading', day, { tool_calls: 11, tool_calls_known: true }));
  const overall = (runs) => stats.computeTaskStatsById(runs).get(runs[0].task_id).overall;
  assert.equal(stats.taskDifficulty(0), 'easy');
  assert.equal(stats.taskDifficulty(1, overall(samples.slice(1))), 'medium');
  assert.equal(stats.taskDifficulty(2), 'complex');
  assert.equal(stats.taskDifficulty(0, overall(samples)), 'complex');
  assert.equal(stats.taskDifficulty(3, overall(samples.map((run) => ({ ...run, tool_calls: 2 })))), 'easy');
});

test('level thresholds: <=3 easy, <=8 medium, >8 complex; underpowered never easy', () => {
  const classify = stats.classifyToolCallLevel;
  assert.deepEqual(classify(3, 3, 3), { status: 'ready', level: 'easy' });
  assert.deepEqual(classify(3.01, 3, 3), { status: 'ready', level: 'medium' });
  assert.deepEqual(classify(8, 3, 3), { status: 'ready', level: 'medium' });
  assert.deepEqual(classify(8.01, 3, 3), { status: 'ready', level: 'complex' });
  assert.deepEqual(classify(1, 2, 5), { status: 'insufficient', level: null });
  assert.deepEqual(classify(null, 0, 2), { status: 'unknown', level: null });
  assert.deepEqual(classify(null, 0, 0), { status: 'no_samples', level: null });
});

test('averages tool rounds, responses and duration; completed sample missing tool_rounds counts zero rounds', () => {
  const runs = [
    completed('r1', 1, {
      tool_calls: 3,
      tool_calls_known: true,
      tool_rounds: 2,
      responses: 3,
      created_at: '2026-01-01T10:00:00.000Z',
      finished_at: '2026-01-01T10:00:10.000Z',
    }),
    completed('r2', 2, {
      tool_calls: 7,
      tool_calls_known: true,
      responses: 2,
      created_at: '2026-01-02T10:00:00.000Z',
      finished_at: '2026-01-02T10:00:30.000Z',
    }),
    completed('r3', 3, {
      tool_calls: 9,
      tool_calls_known: true,
      tool_rounds: 4,
      responses: 4,
      created_at: '2026-01-03T10:00:00.000Z',
      finished_at: '2026-01-03T10:00:50.000Z',
    }),
  ];
  const summary = stats.computeTaskStatsById(runs).get('task-paper');
  assert.ok(summary);
  assert.equal(summary.overall.avgToolCalls, 19 / 3);
  assert.equal(summary.overall.avgToolRounds, 2);
  assert.equal(summary.overall.avgResponses, 3);
  assert.equal(summary.overall.avgDurationMs, 30000);
  assert.equal(summary.overall.level, 'medium');
});

test('library normalization derives requiresPaper from category and preserves original indices across categories', () => {
  const library = {
    tasks: ['paper first', 'code first', 'paper second', 'custom'],
    requires_paper: [false, false, false, false],
    task_ids: ['id-a', 'id-b', 'id-c', 'id-d'],
    task_categories: ['论文', '算法求解', '论文', '自由分类'],
    follow_up_messages: [['follow'], [], ['a', 'b'], []],
  };
  const normalized = stats.normalizeLibraryTasks(library);
  assert.deepEqual(
    normalized.map((t) => t.index),
    [0, 1, 2, 3]
  );
  assert.deepEqual(
    normalized.map((t) => t.requiresPaper),
    [true, false, true, false]
  );
  assert.deepEqual(
    normalized.map((t) => t.messageCount),
    [2, 1, 3, 1]
  );
  assert.equal(normalized[1].title, 'code first');

  const groups = stats.groupTasksByCategory(normalized, { alwaysIncludePaper: true });
  assert.deepEqual(
    groups.map((g) => g.category),
    ['论文', '算法求解', '自由分类']
  );
  assert.deepEqual(
    groups[0].tasks.map((t) => t.index),
    [0, 2]
  );
  assert.equal(groups[0].isPaper, true);
  assert.deepEqual(
    groups[1].tasks.map((t) => t.index),
    [1]
  );
  assert.equal(groups[1].isPaper, false);
});

test('normalization derives paper dependency only from category and derives concise title', () => {
  assert.equal(stats.normalizeTaskCategory('论文', false), '论文');
  assert.equal(stats.normalizeTaskCategory('数据对账', true), '数据对账');
  assert.equal(stats.normalizeTaskCategory(undefined, false), '通用任务');
  assert.equal(stats.deriveTaskTitle('## 标题行\n正文'), '标题行');
  assert.equal(stats.deriveTaskTitle('【高级 · 预约状态机回放】\n正文'), '预约状态机回放');
  assert.equal(stats.deriveTaskTitle('【系统与算法 · 预约状态机回放】\n正文'), '预约状态机回放');
  assert.equal(stats.deriveTaskTitle('【实验 · 切片】\n正文'), '切片');
  assert.equal(stats.deriveTaskTitle('  第一行很长的标题\n第二行', 6), '第一行很长…');
  assert.equal(stats.deriveTaskTitle('  '), '');
});

test('keepalive run labels prefer stable short task names and never display paper filenames', () => {
  const tasks = stats.normalizeLibraryTasks({
    tasks: ['【论文 · 研究问题与方法核查】\n详细要求', '【城市韧性 · 复合灾害规划】\n详细要求'],
    requires_paper: [true, false],
    task_ids: ['paper-id', 'climate-id'],
    task_categories: ['论文', '城市韧性'],
    follow_up_messages: [[], []],
  });
  assert.equal(
    stats.keepaliveRunTitle({ task_id: 'paper-id', task_number: 1, task_category: '论文', question: 'paper.pdf · 任务 1' }, tasks),
    '研究问题与方法核查'
  );
  assert.equal(
    stats.keepaliveRunTitle({ task_id: '', task_number: 2, task_category: '城市韧性', question: '气候简报.pdf · 任务 2' }, tasks),
    '复合灾害规划'
  );
  assert.equal(
    stats.keepaliveRunTitle({ task_id: '', task_number: 99, task_category: '论文', question: 'study.pdf · 任务 99' }, tasks),
    '第 99 项论文任务'
  );
});

test('draft validation limits follow-ups, messages, category and task text', () => {
  const ok = stats.validateTaskDraft({
    id: '',
    text: 'hello',
    category: '新分类',
    followUps: ['one'],
  });
  assert.equal(stats.hasTaskDraftIssue(ok), false);

  const bad = stats.validateTaskDraft({
    id: '',
    text: '',
    category: '',
    followUps: Array.from({ length: stats.KEEPALIVE_MAX_FOLLOW_UPS + 1 }, () => ''),
  });
  assert.equal(stats.hasTaskDraftIssue(bad), true);
  assert.equal(bad.text, 'empty');
  assert.equal(bad.category, 'empty');
  assert.equal(bad.followUpCount, 'too_many');
  assert.ok(bad.followUps.every((issue) => issue === 'empty'));
});
