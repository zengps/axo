import { targetKey, type BenchIndex, type Run } from './data';

export const PAPER_CATEGORY = '论文';
export const DEFAULT_NON_PAPER_CATEGORY = '通用任务';
export const DEFAULT_CATEGORY_SUGGESTIONS = [
  PAPER_CATEGORY,
  '数据工程',
  '系统与算法',
  '城市韧性',
  '能源系统',
  '生态数据',
  '公共卫生',
  '供应链',
  '公共服务',
  '平台工程',
  '科学计算',
  DEFAULT_NON_PAPER_CATEGORY,
] as const;

export const KEEPALIVE_MIN_TASKS = 1;
export const KEEPALIVE_MAX_TASKS = 500;
export const KEEPALIVE_MAX_TASK_CHARS = 2000;
export const KEEPALIVE_MAX_FOLLOW_UPS = 10;
export const KEEPALIVE_MAX_CATEGORY_CHARS = 40;

export const KEEPALIVE_LEVEL_MIN_SAMPLES = 3;
export const KEEPALIVE_EASY_MAX_TOOL_CALLS = 3;
export const KEEPALIVE_MEDIUM_MAX_TOOL_CALLS = 8;

export type KeepaliveLibrary = NonNullable<BenchIndex['library']>;

export type NormalizedKeepaliveTask = {
  index: number;
  id: string;
  text: string;
  category: string;
  requiresPaper: boolean;
  followUps: string[];
  messageCount: number;
  title: string;
};

export type KeepaliveCategoryGroup<T extends { category: string; index: number } = NormalizedKeepaliveTask> = {
  category: string;
  isPaper: boolean;
  tasks: T[];
};

export type KeepaliveTaskDraft = {
  id: string;
  text: string;
  category: string;
  followUps: string[];
};

export type TaskTextIssue = 'empty' | 'long' | 'nul';
export type CategoryIssue = 'empty' | 'long' | 'invalid';

export type TaskDraftIssue = {
  category?: CategoryIssue;
  text?: TaskTextIssue;
  followUpCount?: 'too_many';
  followUps: Array<TaskTextIssue | undefined>;
};

export type KeepaliveDifficultyLevel = 'easy' | 'medium' | 'complex';
export type KeepaliveLevelStatus = 'no_samples' | 'unknown' | 'insufficient' | 'ready';

export type KeepaliveSampleStats = {
  sampleCount: number;
  knownToolCallsCount: number;
  unknownToolCallsCount: number;
  avgToolCalls: number | null;
  avgToolRounds: number | null;
  avgResponses: number | null;
  avgDurationMs: number | null;
  durationCount: number;
  levelStatus: KeepaliveLevelStatus;
  level: KeepaliveDifficultyLevel | null;
  latestAt: number;
};

export type TargetTaskStats = {
  key: string;
  channel_id: string;
  channel: string;
  model: string;
  stats: KeepaliveSampleStats;
};

export type TaskStatsSummary = {
  taskId: string;
  overall: KeepaliveSampleStats;
  targets: TargetTaskStats[];
};

export type KeepaliveStatsRun = Pick<
  Run,
  | 'channel_id'
  | 'channel'
  | 'model'
  | 'status'
  | 'created_at'
  | 'finished_at'
  | 'responses'
  | 'tool_rounds'
  | 'task_id'
  | 'tool_calls'
  | 'tool_calls_known'
>;

// Count Unicode code points so UI validation matches Go's utf8.RuneCountInString.
export function runeLength(value: string): number {
  return Array.from(value).length;
}

export function isPaperCategory(category: string): boolean {
  return category.trim() === PAPER_CATEGORY;
}

export function normalizeTaskCategory(category: string | undefined, requiresPaper?: boolean): string {
  const trimmed = category?.trim();
  if (trimmed) return trimmed;
  return requiresPaper ? PAPER_CATEGORY : DEFAULT_NON_PAPER_CATEGORY;
}

const LEGACY_TASK_TITLES: Record<string, string> = {
  '请用中文概括这篇论文的研究问题、方法和主要发现，并指出一项研究局限。': '研究问题与方法概括',
  '请写一则读书笔记：作者最重要的结论是什么？哪一段证据最能支持它？': '核心论断与证据笔记',
  '请为组会准备三个讨论问题，分别涉及研究动机、实验设计和结果的适用范围。': '组会讨论问题设计',
};

export function deriveTaskTitle(text: string, maxChars = 48): string {
  const lines = text.split(/\r?\n/);
  let firstLine = '';
  for (const line of lines) {
    const trimmed = line.trim();
    if (trimmed) {
      const plain = trimmed
        .replace(/^#+\s*/, '')
        .replace(/\s+/g, ' ')
        .trim();
      const heading = /^【([^】]+)】$/.exec(plain)?.[1];
      const separator = heading?.indexOf('·') ?? -1;
      const shortHeading = separator >= 0 ? heading?.slice(separator + 1).trim() : undefined;
      firstLine = LEGACY_TASK_TITLES[plain] ?? shortHeading ?? plain;
      break;
    }
  }
  if (!firstLine) return '';
  const runes = Array.from(firstLine);
  if (runes.length <= maxChars) return firstLine;
  return `${runes.slice(0, Math.max(1, maxChars - 1)).join('')}…`;
}

export function findKeepaliveTask(run: Pick<Run, 'task_id' | 'task_number'>, tasks: readonly NormalizedKeepaliveTask[]) {
  // Task numbers can be reused. Only legacy records without an ID may use the position.
  if (run.task_id) return tasks.find((item) => item.id === run.task_id);
  return run.task_number && run.task_number > 0 ? tasks[run.task_number - 1] : undefined;
}

export function keepaliveRunTitle(
  run: Pick<Run, 'task_id' | 'task_number' | 'task_category' | 'question'>,
  tasks: readonly NormalizedKeepaliveTask[]
): string {
  const task = findKeepaliveTask(run, tasks);
  if (task) return task.title;

  const legacyQuestion = run.question?.trim() ?? '';
  if (run.task_category === PAPER_CATEGORY) {
    return run.task_number ? `第 ${run.task_number} 项论文任务` : '论文任务';
  }
  if (run.task_number) {
    return run.task_category ? `${run.task_category} · 第 ${run.task_number} 项` : `第 ${run.task_number} 项任务`;
  }
  if (/\.(?:pdf|md|txt)(?:\s|$)/i.test(legacyQuestion)) return '论文任务';
  return legacyQuestion;
}
export function normalizeLibraryTasks(
  library: Pick<KeepaliveLibrary, 'tasks' | 'requires_paper' | 'task_ids' | 'task_categories' | 'follow_up_messages'>
): NormalizedKeepaliveTask[] {
  return library.tasks.map((text, index) => {
    const category = normalizeTaskCategory(library.task_categories?.[index], library.requires_paper?.[index]);
    const followUps = (library.follow_up_messages?.[index] ?? []).slice();
    return {
      index,
      id: library.task_ids?.[index] ?? '',
      text,
      category,
      requiresPaper: isPaperCategory(category),
      followUps,
      messageCount: 1 + followUps.length,
      title: deriveTaskTitle(text),
    };
  });
}

export function groupTasksByCategory<T extends { category: string; index: number }>(
  tasks: readonly T[],
  options?: { alwaysIncludePaper?: boolean }
): KeepaliveCategoryGroup<T>[] {
  const byCategory = new Map<string, T[]>();
  const order: string[] = [];
  if (options?.alwaysIncludePaper) {
    byCategory.set(PAPER_CATEGORY, []);
    order.push(PAPER_CATEGORY);
  }
  for (const task of tasks) {
    const category = task.category.trim() || DEFAULT_NON_PAPER_CATEGORY;
    let bucket = byCategory.get(category);
    if (!bucket) {
      bucket = [];
      byCategory.set(category, bucket);
      order.push(category);
    }
    bucket.push(task);
  }
  return order.map((category) => ({
    category,
    isPaper: isPaperCategory(category),
    tasks: (byCategory.get(category) ?? []).slice().sort((a, b) => a.index - b.index),
  }));
}

export function collectCategoryChoices(categories: readonly string[]): string[] {
  const seen = new Set<string>();
  const ordered: string[] = [];
  const add = (value: string) => {
    const trimmed = value.trim();
    if (!trimmed || seen.has(trimmed)) return;
    seen.add(trimmed);
    ordered.push(trimmed);
  };
  add(PAPER_CATEGORY);
  for (const category of categories) add(category);
  for (const preset of DEFAULT_CATEGORY_SUGGESTIONS) add(preset);
  return ordered;
}

export function validateCategoryName(value: string): CategoryIssue | undefined {
  if (/[\r\n\0]/.test(value)) return 'invalid';
  const trimmed = value.trim();
  if (!trimmed) return 'empty';
  if (runeLength(trimmed) > KEEPALIVE_MAX_CATEGORY_CHARS) return 'long';
  return undefined;
}

export function validateTaskMessage(value: string): TaskTextIssue | undefined {
  if (value.includes('\0')) return 'nul';
  const trimmed = value.trim();
  if (!trimmed) return 'empty';
  if (runeLength(trimmed) > KEEPALIVE_MAX_TASK_CHARS) return 'long';
  return undefined;
}

export function validateTaskDraft(task: KeepaliveTaskDraft): TaskDraftIssue {
  const category = validateCategoryName(task.category);
  const text = validateTaskMessage(task.text);
  const followUpCount = task.followUps.length > KEEPALIVE_MAX_FOLLOW_UPS ? 'too_many' : undefined;
  const followUps = task.followUps.map((message) => validateTaskMessage(message));
  return { category, text, followUpCount, followUps };
}

export function hasTaskDraftIssue(issue: TaskDraftIssue): boolean {
  return Boolean(issue.category || issue.text || issue.followUpCount || issue.followUps.some((item) => item !== undefined));
}

export function taskDifficulty(followUpCount: number, stats?: KeepaliveSampleStats): KeepaliveDifficultyLevel {
  return stats?.level ?? (followUpCount === 0 ? 'easy' : followUpCount === 1 ? 'medium' : 'complex');
}

export function classifyToolCallLevel(
  avgToolCalls: number | null,
  knownToolCallsCount: number,
  sampleCount: number
): { status: KeepaliveLevelStatus; level: KeepaliveDifficultyLevel | null } {
  if (sampleCount <= 0) return { status: 'no_samples', level: null };
  if (knownToolCallsCount <= 0 || avgToolCalls === null) return { status: 'unknown', level: null };
  if (knownToolCallsCount < KEEPALIVE_LEVEL_MIN_SAMPLES) return { status: 'insufficient', level: null };
  if (avgToolCalls <= KEEPALIVE_EASY_MAX_TOOL_CALLS) return { status: 'ready', level: 'easy' };
  if (avgToolCalls <= KEEPALIVE_MEDIUM_MAX_TOOL_CALLS) return { status: 'ready', level: 'medium' };
  return { status: 'ready', level: 'complex' };
}

function isKnownToolCalls(run: KeepaliveStatsRun): boolean {
  return run.tool_calls_known === true && typeof run.tool_calls === 'number' && Number.isFinite(run.tool_calls) && run.tool_calls >= 0;
}

function completedDurationMs(run: KeepaliveStatsRun): number | null {
  if (!run.finished_at) return null;
  const start = Date.parse(run.created_at);
  const end = Date.parse(run.finished_at);
  if (!Number.isFinite(start) || !Number.isFinite(end) || end < start) return null;
  return end - start;
}

export function aggregateKeepaliveRuns(runs: readonly KeepaliveStatsRun[]): KeepaliveSampleStats {
  let sampleCount = 0;
  let knownToolCallsCount = 0;
  let toolCallsSum = 0;
  let toolRoundsSum = 0;
  let responsesCount = 0;
  let responsesSum = 0;
  let durationCount = 0;
  let durationSum = 0;
  let latestAt = 0;

  for (const run of runs) {
    if (run.status !== 'completed') continue;
    sampleCount += 1;
    const created = Date.parse(run.created_at);
    const finished = run.finished_at ? Date.parse(run.finished_at) : NaN;
    const stamp = Number.isFinite(finished) ? finished : Number.isFinite(created) ? created : 0;
    if (stamp > latestAt) latestAt = stamp;

    if (isKnownToolCalls(run)) {
      knownToolCallsCount += 1;
      toolCallsSum += run.tool_calls as number;
    }

    // Backend omits zero tool_rounds via Go omitempty; completed runs without tool rounds have 0.
    const rounds = typeof run.tool_rounds === 'number' && Number.isFinite(run.tool_rounds) && run.tool_rounds >= 0 ? run.tool_rounds : 0;
    toolRoundsSum += rounds;

    if (typeof run.responses === 'number' && Number.isFinite(run.responses) && run.responses >= 0) {
      responsesCount += 1;
      responsesSum += run.responses;
    }

    const duration = completedDurationMs(run);
    if (duration !== null) {
      durationCount += 1;
      durationSum += duration;
    }
  }

  const unknownToolCallsCount = sampleCount - knownToolCallsCount;
  const avgToolCalls = knownToolCallsCount > 0 ? toolCallsSum / knownToolCallsCount : null;
  const avgToolRounds = sampleCount > 0 ? toolRoundsSum / sampleCount : null;
  const avgResponses = responsesCount > 0 ? responsesSum / responsesCount : null;
  const avgDurationMs = durationCount > 0 ? durationSum / durationCount : null;
  const { status: levelStatus, level } = classifyToolCallLevel(avgToolCalls, knownToolCallsCount, sampleCount);

  return {
    sampleCount,
    knownToolCallsCount,
    unknownToolCallsCount,
    avgToolCalls,
    avgToolRounds,
    avgResponses,
    avgDurationMs,
    durationCount,
    levelStatus,
    level,
    latestAt,
  };
}

export function computeTaskStatsById(runs: readonly KeepaliveStatsRun[]): Map<string, TaskStatsSummary> {
  const runsByTask = new Map<string, KeepaliveStatsRun[]>();
  for (const run of runs) {
    if (run.status !== 'completed') continue;
    const taskId = run.task_id?.trim();
    if (!taskId) continue;
    let list = runsByTask.get(taskId);
    if (!list) {
      list = [];
      runsByTask.set(taskId, list);
    }
    list.push(run);
  }

  const summaries = new Map<string, TaskStatsSummary>();
  for (const [taskId, taskRuns] of runsByTask) {
    const byTarget = new Map<
      string,
      { channel_id: string; channel: string; model: string; latestStamp: number; runs: KeepaliveStatsRun[] }
    >();
    for (const run of taskRuns) {
      const key = targetKey(run.channel_id, run.model);
      const stamp = Date.parse(run.finished_at ?? run.created_at) || 0;
      let bucket = byTarget.get(key);
      if (!bucket) {
        bucket = {
          channel_id: run.channel_id,
          channel: run.channel,
          model: run.model,
          latestStamp: stamp,
          runs: [],
        };
        byTarget.set(key, bucket);
      } else if (stamp >= bucket.latestStamp) {
        bucket.channel = run.channel;
        bucket.latestStamp = stamp;
      }
      bucket.runs.push(run);
    }

    const targets: TargetTaskStats[] = [];
    for (const [key, bucket] of byTarget) {
      targets.push({
        key,
        channel_id: bucket.channel_id,
        channel: bucket.channel,
        model: bucket.model,
        stats: aggregateKeepaliveRuns(bucket.runs),
      });
    }

    targets.sort(
      (a, b) =>
        b.stats.sampleCount - a.stats.sampleCount ||
        b.stats.knownToolCallsCount - a.stats.knownToolCallsCount ||
        b.stats.latestAt - a.stats.latestAt ||
        a.channel.localeCompare(b.channel, undefined, { numeric: true }) ||
        a.model.localeCompare(b.model) ||
        a.channel_id.localeCompare(b.channel_id)
    );

    summaries.set(taskId, {
      taskId,
      overall: aggregateKeepaliveRuns(taskRuns),
      targets,
    });
  }

  return summaries;
}

export function formatMetricNumber(value: number | null): string {
  if (value === null || !Number.isFinite(value)) return '—';
  const rounded = Math.round(value * 10) / 10;
  return Number.isInteger(rounded) ? String(rounded) : rounded.toFixed(1);
}

export function formatElapsedMs(ms: number | null, language: string): string {
  if (ms === null || !Number.isFinite(ms) || ms < 0) return '—';
  if (ms < 1000) return `${Math.round(ms)}ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)}s`;
  const totalSeconds = Math.round(ms / 1000);
  const minutes = Math.floor(totalSeconds / 60);
  const seconds = totalSeconds % 60;
  const zh = language.toLowerCase().startsWith('zh');
  return zh ? `${minutes}分${seconds}秒` : `${minutes}m ${seconds}s`;
}
