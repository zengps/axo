import { z } from 'zod';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { graphqlRequest } from '@/gql/graphql';
import { getTokenFromStorage } from '@/stores/authStore';
import { apiRequest } from '@/lib/api-client';
import { channelSchema } from '@/features/channels/data/schema';

const endpoint = '/admin/axo/bench';

const phaseSchema = z.preprocess(
  (value) => (value === '' || value === null ? undefined : value),
  z.enum(['starting', 'request', 'waiting']).optional()
);

const runSchema = z.object({
  id: z.string(),
  channel_id: z.string(),
  channel: z.string(),
  model: z.string(),
  cli: z.enum(['claude', 'codex']),
  status: z.enum(['running', 'completed', 'failed', 'stopped']),
  created_at: z.string(),
  finished_at: z.string().optional(),
  error: z.string().optional(),
  artifact: z.boolean(),
  requests: z.number(),
  messages_sent: z.number().int().nonnegative().optional(),
  native: z.boolean().optional(),
  question: z.string().optional(),
  phase: phaseSchema,
  responses: z.number().optional(),
  tool_rounds: z.number().optional(),
  tool_calls: z.number().optional(),
  tool_calls_known: z.boolean().optional(),
  task_id: z.string().optional(),
  task_number: z.number().int().optional(),
  task_category: z.string().optional(),
  task_message_count: z.number().optional(),
  http_status: z.number().optional(),
  scheduled: z.boolean().optional(),
});

const scheduleSchema = z.object({
  id: z.string(),
  channel_id: z.string(),
  channel: z.string(),
  model: z.string(),
  cli: z.enum(['claude', 'codex']),
  interval_minutes: z.number(),
  next_at: z.string().optional().default(''),
  error: z.string().optional(),
});

const groupSchema = z.object({
  id: z.string(),
  name: z.string(),
  enabled: z.boolean(),
  interval_minutes: z.number(),
  next_at: z.string().nullish(),
  next_index: z.number().int().nonnegative(),
  error: z.string().optional(),
  targets: z.array(scheduleSchema.pick({ channel_id: true, channel: true, model: true, cli: true })),
});

const indexSchema = z.object({
  available: z.boolean(),
  clients: z.object({ claude: z.boolean(), codex: z.boolean() }),
  active_windows: z.number(),
  library_revision: z.string().optional(),
  library: z
    .object({
      papers: z.array(z.object({ id: z.string(), name: z.string() })),
      tasks: z.array(z.string()),
      requires_paper: z.array(z.boolean()),
      task_ids: z
        .array(z.string())
        .nullish()
        .transform((ids) => ids ?? []),
      task_categories: z
        .array(z.string())
        .nullish()
        .transform((categories) => categories ?? []),
      follow_up_messages: z
        .array(
          z
            .array(z.string())
            .nullish()
            .transform((messages) => messages ?? [])
        )
        .nullish()
        .transform((groups) => groups ?? []),
    })
    .optional(),
  groups: z
    .array(groupSchema)
    .nullish()
    .transform((groups) => groups ?? []),
  runs: z
    .array(runSchema)
    .nullable()
    .transform((runs) => runs ?? []),
  schedules: z
    .array(scheduleSchema)
    .nullable()
    .optional()
    .transform((schedules) => schedules ?? []),
  schedule_error: z.preprocess((value) => (value === '' || value === null ? undefined : value), z.string().optional()),
});

const channel = channelSchema.pick({ id: true, name: true, status: true, type: true, defaultTestModel: true, supportedModels: true });
const channelsSchema = z.object({
  edges: z.array(z.object({ node: channel })),
  pageInfo: z.object({ hasNextPage: z.boolean(), endCursor: z.string().nullish() }),
});

export type BenchChannel = z.infer<typeof channel>;
export type Run = z.infer<typeof runSchema>;
export type RunPhase = NonNullable<Run['phase']>;
export type Schedule = z.infer<typeof scheduleSchema>;
export type BenchIndex = z.infer<typeof indexSchema>;
export type BenchGroup = z.infer<typeof groupSchema>;
export type GroupInput = Pick<BenchGroup, 'name' | 'enabled' | 'interval_minutes'> & { id?: string; targets: LaunchInput[] };
export type BenchClients = BenchIndex['clients'];
export type Scope = { userId: string; projectId: string; keepalive?: boolean };
export type BenchPollMode = 'status' | 'works' | 'none';
export type LaunchInput = Pick<Run, 'channel_id' | 'model' | 'cli'>;
export type ScheduleInput = Pick<Schedule, 'channel_id' | 'model' | 'cli' | 'interval_minutes'>;

// The API pins model tests directly to a supported upstream model. Routing
// enablement is deliberately separate: an owner can monitor a disabled route.
export function benchModels(channel: BenchChannel): string[] {
  const models = new Set<string>();
  if (channel.defaultTestModel.trim() && channel.supportedModels.includes(channel.defaultTestModel)) {
    models.add(channel.defaultTestModel);
  }
  for (const model of channel.supportedModels) if (model.trim()) models.add(model);
  return [...models];
}

export function benchChannelCanRun(channel: BenchChannel | undefined, model: string): boolean {
  return !!channel && channel.status !== 'archived' && !!model.trim() && channel.supportedModels.includes(model);
}

export const cliNames = { claude: 'Claude Code', codex: 'Codex CLI' } as const;

export function keepaliveGroupName(targets: readonly Pick<Run, 'cli'>[]) {
  if (!targets.length) return '';
  const first = targets[0].cli;
  const label = targets.every(({ cli }) => cli === first) ? cliNames[first] : `${cliNames.codex} / ${cliNames.claude}`;
  return `${label} 分组`;
}

// Do not freeze a generated default into the editable override when the client changes.
export function groupNameOverride(group: BenchGroup | undefined, keepalive?: boolean) {
  if (!group || !keepalive) return group?.name ?? '';
  const { name, targets } = group;
  const legacy = targets.some((target) => {
    const prefix = target.channel;
    if (name === prefix) return targets.length === 1;
    return name.startsWith(prefix) && /^(?: 等 \d+ 个目标| \+ \d+ more)$/.test(name.slice(prefix.length));
  });
  return legacy || name === keepaliveGroupName(targets) ? '' : name;
}

export const BENCH_INTERVAL_MIN = 15;
export const BENCH_INTERVAL_MAX = 10080;
export const BENCH_INTERVAL_PRESETS = [15, 30, 60, 360, 720, 1440, 10080] as const;
export const BENCH_ACTIVE_POLL_MS = 3_000;
export const BENCH_IDLE_POLL_MS = 15_000;
export const BENCH_WORKS_ACTIVE_POLL_MS = 10_000;
export const BENCH_WORKS_IDLE_POLL_MS = 30_000;

export function isValidScheduleInterval(minutes: number): boolean {
  return Number.isInteger(minutes) && minutes >= BENCH_INTERVAL_MIN && minutes <= BENCH_INTERVAL_MAX;
}

export function normalizeChannelLabel(name: string): string {
  return name.trim().replace(/\s+/g, ' ');
}

export function targetKey(channelId: string, model: string): string {
  return `${channelId}\0${model}`;
}

export function duplicateChannelLabels(items: Iterable<{ channel_id: string; channel: string }>): Set<string> {
  const byLabel = new Map<string, Set<string>>();
  for (const item of items) {
    const label = normalizeChannelLabel(item.channel);
    let ids = byLabel.get(label);
    if (!ids) {
      ids = new Set();
      byLabel.set(label, ids);
    }
    ids.add(item.channel_id);
  }
  const duplicates = new Set<string>();
  for (const [label, ids] of byLabel) {
    if (ids.size > 1) duplicates.add(label);
  }
  return duplicates;
}

// Whitespace alone is not a visible distinction in the channel picker;
// distinct accounts with identical visible label and default model also show their channel ID.
export function benchChannelOptions(channels: BenchChannel[]) {
  const labels = channels.map(({ name }) => normalizeChannelLabel(name));
  const counts = new Map<string, number>();
  for (const name of labels) counts.set(name, (counts.get(name) ?? 0) + 1);
  const combined = channels.map((item, i) => {
    const name = labels[i];
    if (counts.get(name) === 1) return name;
    const model = benchModels(item)[0] || item.type;
    return `${name} · ${model}`;
  });
  const combinedCounts = new Map<string, number>();
  for (const label of combined) combinedCounts.set(label, (combinedCounts.get(label) ?? 0) + 1);
  return channels.map((item, i) => {
    const label = combined[i];
    return { value: item.id, label: combinedCounts.get(label) === 1 ? label : `${label} · ${item.id.slice(item.id.lastIndexOf('/') + 1)}` };
  });
}

export function defaultCli(type: string, model: string): Run['cli'] {
  return /claude|anthropic/i.test(`${type} ${model}`) ? 'claude' : 'codex';
}

export function benchPollInterval(data: BenchIndex | undefined, mode: BenchPollMode = 'status'): number | false {
  if (mode === 'none') return false;
  const active = Boolean(data && (data.active_windows > 0 || data.runs.some((run) => run.status === 'running')));
  if (mode === 'works') return active ? BENCH_WORKS_ACTIVE_POLL_MS : BENCH_WORKS_IDLE_POLL_MS;
  return active ? BENCH_ACTIVE_POLL_MS : BENCH_IDLE_POLL_MS;
}

// Old successful native archives completed every configured input. For an
// interrupted archive the plan is not evidence of how many inputs were sent.
export function progressCounts(run: Run) {
  const sent = run.messages_sent ?? (run.native && run.status === 'completed' ? (run.task_message_count ?? 1) : undefined);
  const replies = run.responses ?? (run.native ? 0 : undefined);
  const calls = run.tool_calls_known ? run.tool_calls : replies === 0 && run.messages_sent !== undefined ? 0 : undefined;
  return { requests: sent, responses: replies, toolCalls: calls };
}

export const BENCH_SCORE_MAX = 10;
const LEGACY_BENCH_SCORE_MAX = 5;
const LEGACY_BENCH_SCORE_SCALE = BENCH_SCORE_MAX / LEGACY_BENCH_SCORE_MAX;
const BENCH_SCORE_PATTERN = /^(10|[1-9])\/10$/;
const LEGACY_BENCH_SCORE_PATTERN = /^[1-5]$/;
const benchScoreChanges = new EventTarget();

export const storageKey = ({ userId, projectId }: Scope) => `axo:bench:${userId}:${projectId}`;
const indexKey = (scope: Scope) => ['bench', scope, 'index'];
const artifactKey = (scope: Scope, id: string) => ['bench', scope, 'artifact', id];
const coverKey = (scope: Scope, id: string) => ['bench', scope, 'cover', id];
export const benchScoreKey = (scope: Scope, id: string) => `${storageKey(scope)}:score:${id}`;
const auth = ({ projectId }: Scope) => ({ requireAuth: true, headers: { 'X-Project-ID': projectId } });

function isLegacyBenchScore(raw: string | null): boolean {
  return raw !== null && LEGACY_BENCH_SCORE_PATTERN.test(raw.trim());
}

export function formatBenchScore(score: number): string {
  return `${score}/${BENCH_SCORE_MAX}`;
}

export function parseBenchScore(raw: string | null): number {
  if (raw === null) return 0;
  const text = raw.trim();
  const modern = BENCH_SCORE_PATTERN.exec(text);
  if (modern) return Number(modern[1]);
  if (LEGACY_BENCH_SCORE_PATTERN.test(text)) return Number(text) * LEGACY_BENCH_SCORE_SCALE;
  return 0;
}

export function readBenchScore(scope: Scope, id: string): number {
  try {
    return parseBenchScore(localStorage.getItem(benchScoreKey(scope, id)));
  } catch {
    return 0;
  }
}

export function migrateBenchScore(scope: Scope, id: string): void {
  const key = benchScoreKey(scope, id);
  try {
    const raw = localStorage.getItem(key);
    if (!isLegacyBenchScore(raw)) return;
    localStorage.setItem(key, formatBenchScore(parseBenchScore(raw)));
  } catch {
    // Read-only or full storage still scales legacy 1..5 scores on read without losing them.
  }
}

export function writeBenchScore(scope: Scope, id: string, score: number): void {
  const key = benchScoreKey(scope, id);
  if (score === 0) {
    localStorage.removeItem(key);
    benchScoreChanges.dispatchEvent(new Event(key));
    return;
  }
  if (!Number.isInteger(score) || score < 1 || score > BENCH_SCORE_MAX) return;
  localStorage.setItem(key, formatBenchScore(score));
  benchScoreChanges.dispatchEvent(new Event(key));
}

export function clearBenchScore(scope: Scope, id: string): void {
  const key = benchScoreKey(scope, id);
  try {
    localStorage.removeItem(key);
    benchScoreChanges.dispatchEvent(new Event(key));
  } catch {
    // The archive is gone even when the browser disallows local ratings.
  }
}

export function subscribeBenchScore(scope: Scope, id: string, notify: () => void): () => void {
  const key = benchScoreKey(scope, id);
  benchScoreChanges.addEventListener(key, notify);
  const onStorage = (event: Event) => {
    const storageEvent = event as Partial<StorageEvent>;
    let currentStorage: Storage | undefined;
    try {
      currentStorage = localStorage;
    } catch {
      currentStorage = undefined;
    }
    if (storageEvent.storageArea && currentStorage && storageEvent.storageArea !== currentStorage) return;
    if (storageEvent.key == null || storageEvent.key === key) {
      notify();
    }
  };
  const target = typeof window !== 'undefined' && typeof window.addEventListener === 'function' ? window : undefined;
  target?.addEventListener('storage', onStorage);
  return () => {
    benchScoreChanges.removeEventListener(key, notify);
    target?.removeEventListener('storage', onStorage);
  };
}

const basePath = (scope: Scope) => (scope.keepalive ? `${endpoint}/keepalive` : endpoint);
const runPath = (scope: Scope, id: string) => `${basePath(scope)}/${encodeURIComponent(id)}`;

export function useBenchIndex(scope: Scope, mode: BenchPollMode = 'status') {
  const client = useQueryClient();
  return useQuery({
    queryKey: indexKey(scope),
    queryFn: async ({ signal, queryKey }): Promise<BenchIndex> => {
      const cached = scope.keepalive ? client.getQueryData<BenchIndex>(queryKey) : undefined;
      const revision = cached?.library && cached.library_revision;
      const path = revision ? `${basePath(scope)}?library_revision=${encodeURIComponent(revision)}` : basePath(scope);
      const data = indexSchema.parse(await apiRequest(path, { ...auth(scope), signal }));
      if (!data.library && revision && data.library_revision === revision) data.library = cached?.library;
      return data;
    },
    staleTime: 0,
    refetchInterval: (query) => benchPollInterval(query.state.data, mode),
    refetchIntervalInBackground: false,
    retry: false,
  });
}

// Only request fields needed to pick a single channel, including those off the current table page.
const channelQuery = `query BenchChannels($input: QueryChannelInput!) {
  queryChannels(input: $input) {
    edges { node { id name type status defaultTestModel supportedModels } }
    pageInfo { hasNextPage endCursor }
  }
}`;

export function useBenchChannels(scope: Scope, active: boolean) {
  return useQuery({
    queryKey: ['bench', scope, 'channels'],
    enabled: active,
    staleTime: 60_000,
    queryFn: async ({ signal }) => {
      const channels: BenchChannel[] = [];
      let after: string | undefined;
      do {
        const input = { first: 200, after, where: { statusIn: ['enabled', 'disabled'] } };
        const response = await graphqlRequest<{ queryChannels: unknown }>(channelQuery, { input }, auth(scope).headers, { signal });
        const { edges, pageInfo } = channelsSchema.parse(response.queryChannels);
        for (const { node } of edges) channels.push(node);
        after = pageInfo.hasNextPage ? (pageInfo.endCursor ?? undefined) : undefined;
      } while (after);
      return channels;
    },
    retry: false,
  });
}

const launchSchema = z.object({
  id: z.string().optional(),
  channel: z.string(),
  model: z.string(),
  cli: z.enum(['claude', 'codex']),
});
export type LaunchResult = z.infer<typeof launchSchema>;

export function useLaunchBench(scope: Scope) {
  const client = useQueryClient();
  return useMutation({
    networkMode: 'always',
    retry: false,
    mutationFn: async (body: LaunchInput & { reading_task?: number }): Promise<LaunchResult> =>
      launchSchema.parse(await apiRequest(`${basePath(scope)}/launch`, { ...auth(scope), method: 'POST', body })),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: indexKey(scope) });
    },
  });
}

type GroupAction = { save: GroupInput } | { next: string } | { remove: string };

export function useGroupAction(scope: Scope) {
  const client = useQueryClient();
  return useMutation({
    networkMode: 'always',
    retry: false,
    mutationFn: async (action: GroupAction) => {
      const path = `${basePath(scope)}/groups`;
      if ('save' in action) {
        await apiRequest(path, { ...auth(scope), method: 'POST', body: action.save });
      } else if ('next' in action) {
        return launchSchema.parse(await apiRequest(`${path}/${encodeURIComponent(action.next)}/next`, { ...auth(scope), method: 'POST' }));
      } else {
        await apiRequest(`${path}/${encodeURIComponent(action.remove)}`, {
          ...auth(scope),
          method: 'DELETE',
          expectedStatus: 204,
          responseType: 'none',
        });
      }
    },
    onSettled: () => client.invalidateQueries({ queryKey: indexKey(scope) }),
  });
}

export function useSaveSchedule(scope: Scope) {
  const client = useQueryClient();
  return useMutation({
    networkMode: 'always',
    retry: false,
    mutationFn: async (body: ScheduleInput): Promise<Schedule> =>
      scheduleSchema.parse(await apiRequest(`${basePath(scope)}/schedules`, { ...auth(scope), method: 'POST', body })),
    onSuccess: (saved) => {
      const key = indexKey(scope);
      client.setQueryData<BenchIndex>(key, (index) => {
        if (!index) return index;
        // Backend keeps one schedule per (channel_id, model) and mints a new ID on replace.
        const match = (item: Schedule) => item.id === saved.id || (item.channel_id === saved.channel_id && item.model === saved.model);
        const replaced = index.schedules.some(match)
          ? index.schedules.map((item) => (match(item) ? saved : item))
          : [...index.schedules, saved];
        return { ...index, schedules: replaced };
      });
      void client.invalidateQueries({ queryKey: key });
    },
  });
}

export function useDeleteSchedule(scope: Scope) {
  const client = useQueryClient();
  return useMutation({
    networkMode: 'always',
    retry: false,
    mutationFn: (id: string) =>
      apiRequest<void>(`${basePath(scope)}/schedules/${encodeURIComponent(id)}`, {
        ...auth(scope),
        method: 'DELETE',
        expectedStatus: 204,
        responseType: 'none',
      }),
    onSuccess: async (_, id) => {
      const key = indexKey(scope);
      await client.cancelQueries({ queryKey: key });
      client.setQueryData<BenchIndex>(key, (index) =>
        index ? { ...index, schedules: index.schedules.filter((item) => item.id !== id) } : index
      );
    },
  });
}

export function useDeleteRun(scope: Scope) {
  const client = useQueryClient();
  return useMutation({
    networkMode: 'always',
    retry: false,
    mutationFn: (id: string) =>
      apiRequest<void>(runPath(scope, id), {
        ...auth(scope),
        method: 'DELETE',
        expectedStatus: 204,
        responseType: 'none',
      }),
    onSuccess: async (_, id) => {
      const key = indexKey(scope);
      await client.cancelQueries({ queryKey: key });
      client.setQueryData<BenchIndex>(key, (index) => (index ? { ...index, runs: index.runs.filter((item) => item.id !== id) } : index));
      if (scope.keepalive) return;
      client.removeQueries({ queryKey: artifactKey(scope, id) });
      client.removeQueries({ queryKey: coverKey(scope, id) });
      clearBenchScore(scope, id);
    },
  });
}

export function useArtifact(scope: Scope, id: string) {
  return useQuery({
    queryKey: artifactKey(scope, id),
    queryFn: async ({ signal }) => {
      const result = await apiRequest(`${runPath(scope, id)}/artifact`, { ...auth(scope), signal });
      return z.object({ html: z.string() }).parse(result).html;
    },
    retry: false,
    refetchOnWindowFocus: false,
    gcTime: 0,
  });
}

export function useBenchCover(scope: Scope, id: string, enabled = true) {
  return useQuery({
    queryKey: coverKey(scope, id),
    enabled,
    queryFn: async ({ signal }) => {
      const headers: Record<string, string> = { 'X-Project-ID': scope.projectId };
      const token = getTokenFromStorage();
      if (token) headers.Authorization = `Bearer ${token}`;
      const response = await fetch(`${runPath(scope, id)}/cover`, { method: 'GET', headers, signal });
      if (!response.ok) throw new Error(`HTTP ${response.status}`);
      const contentType = response.headers.get('content-type') ?? '';
      if (!contentType.startsWith('image/')) throw new Error('Invalid cover image');
      return await response.blob();
    },
    staleTime: Infinity,
    refetchOnWindowFocus: false,
    retry: false,
  });
}
