import { duplicateChannelLabels, targetKey, type Run } from './data';

export const galleryFilters = ['groups', 'works', 'failed', 'missing', 'running'] as const;
type Filter = (typeof galleryFilters)[number];

export type GalleryHistoryTarget = {
  channelId: string;
  model: string;
  name: string;
  page: number;
};

export type GalleryState = {
  search: string;
  filter: Filter;
  page: number;
  history?: GalleryHistoryTarget;
};

export const initialGallery: GalleryState = { search: '', filter: 'groups', page: 1 };
export type GalleryRow = { run: Run; attempts: number; newerAttempt?: Run };

const newestFirst = (a: Run, b: Run) => (Date.parse(b.created_at) || 0) - (Date.parse(a.created_at) || 0);

// Search before grouping: an older run or question must still be discoverable.
// Group by (channel_id, model) so distinct account IDs never collapse even with identical labels.
export function galleryResults(
  runs: Run[],
  search: string,
  filter: Filter,
  target?: { channelId: string; model: string }
) {
  const duplicateLabels = duplicateChannelLabels(runs);
  const words = search.toLowerCase().trim().split(/\s+/).filter(Boolean);
  const groups = new Map<string, GalleryRow>();
  const attempts = new Map<string, number>();
  const rows: GalleryRow[] = [];
  const counts = { groups: 0, works: 0, failed: 0, missing: 0, running: 0 };

  for (const run of runs) {
    if (target !== undefined) {
      if (run.channel_id === target.channelId && run.model === target.model) {
        rows.push({ run, attempts: 1 });
      }
      continue;
    }
    const key = targetKey(run.channel_id, run.model);
    if (filter === 'groups') attempts.set(key, (attempts.get(key) ?? 0) + 1);
    if (words.length) {
      const text = `${run.channel} ${run.model} ${run.channel_id} ${run.question ?? ''}`.toLowerCase();
      if (!words.every((word) => text.includes(word))) continue;
    }
    const matches = {
      works: run.artifact,
      failed: run.status === 'failed',
      missing: !run.artifact && run.status !== 'running',
      running: run.status === 'running',
    };
    if (matches.works) counts.works++;
    if (matches.failed) counts.failed++;
    if (matches.missing) counts.missing++;
    if (matches.running) counts.running++;
    if (filter !== 'groups' && matches[filter]) rows.push({ run, attempts: 1 });

    const group = groups.get(key);
    if (!group) {
      groups.set(key, { run, attempts: 1 });
      continue;
    }
    if (filter !== 'groups') continue;
    const latest = group.newerAttempt ?? group.run;
    const newest = newestFirst(run, latest) < 0 ? run : latest;
    const preferRun = run.artifact === group.run.artifact ? newestFirst(run, group.run) < 0 : run.artifact;
    if (preferRun) group.run = run;
    group.newerAttempt = newest === group.run ? undefined : newest;
  }

  counts.groups = groups.size;
  if (filter === 'groups' && target === undefined) {
    const overview = Array.from(groups.values());
    for (const row of overview) {
      row.attempts = attempts.get(targetKey(row.run.channel_id, row.run.model)) ?? 1;
    }
    overview.sort((a, b) => Number(b.run.artifact) - Number(a.run.artifact) || newestFirst(a.run, b.run));
    return { rows: overview, counts, duplicateLabels };
  }
  return { rows: rows.sort((a, b) => newestFirst(a.run, b.run)), counts, duplicateLabels };
}

const pageSize = 12;
export function galleryPage(rows: GalleryRow[], requested: number) {
  const pages = Math.max(1, Math.ceil(rows.length / pageSize));
  const page = Math.max(1, Math.min(pages, requested));
  const offset = (page - 1) * pageSize;
  return { page, pages, items: rows.slice(offset, offset + pageSize) };
}
