import { duplicateChannelLabels, targetKey, type BenchGroup, type Run, type Schedule } from './data';

export const statusFilters = ['all', 'running', 'scheduled', 'failed'] as const;
export type StatusFilter = (typeof statusFilters)[number];

export type NativeRate = {
  completed: number;
  failed: number;
  total: number;
  ratio: number | null;
};

export type StatusTargetRow = {
  key: string;
  channel_id: string;
  channel: string;
  model: string;
  cli: Run['cli'];
  schedules: Schedule[];
  groups: BenchGroup[];
  nativeRuns: Run[];
  recentNativeRuns: Run[];
  activeRun?: Run;
  latestNativeRun?: Run;
  rate: NativeRate;
  workCount: number;
  latestWorkId?: string;
  hasScheduleError: boolean;
  isFailed: boolean;
};

const newestFirst = (a: Run, b: Run) => (Date.parse(b.created_at) || 0) - (Date.parse(a.created_at) || 0);
const rateLimit = 10;

// Backend retains the newest 10 native non-running runs per (channel_id, model),
// stopped runs included. Keep that retention window, then exclude stopped and
// legacy runs from completed / (completed + failed).
export function computeNativeMonitorRate(runs: Run[]): NativeRate {
  const retained = runs
    .filter((run) => run.native === true && run.status !== 'running')
    .sort(newestFirst)
    .slice(0, rateLimit);
  let completed = 0;
  let failed = 0;
  for (const run of retained) {
    if (run.status === 'completed') completed++;
    else if (run.status === 'failed') failed++;
  }
  const total = completed + failed;
  return { completed, failed, total, ratio: total > 0 ? completed / total : null };
}

export function buildStatusTargets(runs: Run[], schedules: Schedule[], groups: BenchGroup[] = []) {
  const worksByTarget = new Map<string, { count: number; latestWorkId?: string; latestTime: number }>();
  const activeRuns: Run[] = [];
  let legacyWorkCount = 0;

  for (const run of runs) {
    if (run.status === 'running') activeRuns.push(run);
    if (!run.native && run.status !== 'running' && run.artifact) legacyWorkCount++;
    if (run.artifact) {
      const key = targetKey(run.channel_id, run.model);
      const created = Date.parse(run.created_at) || 0;
      const entry = worksByTarget.get(key);
      if (!entry) {
        worksByTarget.set(key, { count: 1, latestWorkId: run.id, latestTime: created });
      } else {
        entry.count++;
        if (created >= entry.latestTime) {
          entry.latestWorkId = run.id;
          entry.latestTime = created;
        }
      }
    }
  }
  activeRuns.sort(newestFirst);

  const groupedRuns = new Map<string, Run[]>();
  const groupedSchedules = new Map<string, Schedule[]>();
  const meta = new Map<string, { channel_id: string; channel: string; model: string }>();

  for (const run of runs) {
    if (run.native !== true && run.status !== 'running') continue;
    const key = targetKey(run.channel_id, run.model);
    let bucket = groupedRuns.get(key);
    if (!bucket) {
      bucket = [];
      groupedRuns.set(key, bucket);
    }
    bucket.push(run);
    if (!meta.has(key)) meta.set(key, { channel_id: run.channel_id, channel: run.channel, model: run.model });
  }

  for (const schedule of schedules) {
    const key = targetKey(schedule.channel_id, schedule.model);
    let bucket = groupedSchedules.get(key);
    if (!bucket) {
      bucket = [];
      groupedSchedules.set(key, bucket);
    }
    bucket.push(schedule);
    if (!meta.has(key)) {
      meta.set(key, { channel_id: schedule.channel_id, channel: schedule.channel, model: schedule.model });
    }
  }

  // The history belongs to the channel/model pair even if it appears in multiple rotations.
  const memberships = new Map<string, BenchGroup[]>();
  for (const group of groups) {
    for (const target of group.targets) {
      const key = targetKey(target.channel_id, target.model);
      const existing = memberships.get(key);
      if (existing) existing.push(group);
      else memberships.set(key, [group]);
      meta.set(key, target);
    }
  }

  const rows: StatusTargetRow[] = [];
  for (const [key, identity] of meta) {
    const nativeRuns = (groupedRuns.get(key) ?? []).sort(newestFirst);
    const targetSchedules = (groupedSchedules.get(key) ?? []).slice().sort((a, b) => a.cli.localeCompare(b.cli) || a.id.localeCompare(b.id));
    const activeRun = nativeRuns.find((run) => run.status === 'running');
    const latestNativeRun = nativeRuns[0];
    const workInfo = worksByTarget.get(key);
    const hasScheduleError = targetSchedules.some((item) => Boolean(item.error?.trim()));
    const isFailed = Boolean(latestNativeRun?.status === 'failed' || hasScheduleError);
    rows.push({
      key,
      channel_id: identity.channel_id,
      channel: identity.channel,
      model: identity.model,
      cli: activeRun?.cli ?? targetSchedules[0]?.cli ?? latestNativeRun?.cli ?? 'codex',
      schedules: targetSchedules,
      groups: memberships.get(key) ?? [],
      nativeRuns,
      recentNativeRuns: nativeRuns.slice(0, rateLimit).reverse(),
      activeRun,
      latestNativeRun,
      rate: computeNativeMonitorRate(nativeRuns),
      workCount: workInfo?.count ?? 0,
      latestWorkId: workInfo?.latestWorkId,
      hasScheduleError,
      isFailed,
    });
  }

  rows.sort((a, b) => {
    const activeDiff = Number(Boolean(b.activeRun)) - Number(Boolean(a.activeRun));
    if (activeDiff !== 0) return activeDiff;
    const failDiff = Number(b.isFailed) - Number(a.isFailed);
    if (failDiff !== 0) return failDiff;
    const schedDiff = Number(b.schedules.length > 0) - Number(a.schedules.length > 0);
    if (schedDiff !== 0) return schedDiff;
    const timeA = Date.parse(a.latestNativeRun?.created_at ?? a.schedules[0]?.next_at ?? '') || 0;
    const timeB = Date.parse(b.latestNativeRun?.created_at ?? b.schedules[0]?.next_at ?? '') || 0;
    if (timeB !== timeA) return timeB - timeA;
    return a.channel.localeCompare(b.channel) || a.model.localeCompare(b.model) || a.channel_id.localeCompare(b.channel_id);
  });

  const duplicateLabels = duplicateChannelLabels(rows);
  return { rows, activeRuns, duplicateLabels, legacyWorkCount };
}

export function filterStatusTargets(rows: StatusTargetRow[], search: string, filter: StatusFilter) {
  const words = search.toLowerCase().trim().split(/\s+/).filter(Boolean);
  const searched = words.length
    ? rows.filter((row) => {
        const states = row.nativeRuns.slice(0, 10);
        const runText = states
          .map((run) => `${run.task_category ?? ''} ${run.question ?? ''}`)
          .join(' ');
        const text = `${row.channel} ${row.model} ${row.channel_id} ${row.groups.map((g) => g.name).join(' ')} ${runText}`.toLowerCase();
        return words.every((word) => text.includes(word));
      })
    : rows;

  const counts: Record<StatusFilter, number> = {
    all: searched.length,
    running: 0,
    scheduled: 0,
    failed: 0,
  };
  const filtered: StatusTargetRow[] = [];
  for (const row of searched) {
    const isRunning = Boolean(row.activeRun);
    const isScheduled = row.schedules.length > 0 || row.groups.some((group) => group.enabled);
    if (isRunning) counts.running++;
    if (isScheduled) counts.scheduled++;
    if (row.isFailed) counts.failed++;
    if (
      filter === 'all' ||
      (filter === 'running' && isRunning) ||
      (filter === 'scheduled' && isScheduled) ||
      (filter === 'failed' && row.isFailed)
    ) {
      filtered.push(row);
    }
  }
  return { rows: filtered, counts };
}
