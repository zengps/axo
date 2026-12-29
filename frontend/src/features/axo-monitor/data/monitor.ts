import { useInfiniteQuery, useMutation, useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query';
import { apiRequest } from '@/lib/api-client';
import { questionFields, taskQuestions, uninitializedBankRevision } from '../lib/question-bank';

export type ProbeMode = 'basic' | 'iq';

export interface Target {
  channel_id: number;
  model: string;
  credential_id: string;
}

export interface MonitorQuestion {
  id: string;
  title?: string;
  question: string;
  answer: string;
  enabled: boolean;
}

export interface TaskInput {
  name: string;
  targets: Target[];
  interval_minutes: number;
  enabled: boolean;
  mode: ProbeMode;
  weekdays: number;
  start_hour: number;
  end_hour: number;
  question: string;
  answer: string;
  /** Ordered shared bank. Omitted on task saves that do not edit questions. */
  questions?: MonitorQuestion[];
  /** Optimistic concurrency token for the instance shared question bank. */
  questions_revision?: string;
}

export interface Task extends TaskInput {
  id: string;
  created_at: number;
  updated_at: number;
}

export interface CredentialView {
  id: string;
  label: string;
  enabled: boolean;
}

export interface ChannelView {
  id: number;
  name: string;
  type: string;
  enabled: boolean;
  models: string[];
  credentials: CredentialView[];
}

export interface Catalog {
  channels: ChannelView[];
  timezone: string;
  default_question_title?: string;
  default_question: string;
  default_answer: string;
  default_questions?: MonitorQuestion[];
  /** Instance shared question bank when initialized (including explicit []). */
  questions?: MonitorQuestion[];
  questions_revision?: string;
}

export interface Sample {
  id: string;
  task_id: string;
  target: Target;
  channel_name: string;
  credential_label: string;
  source: string;
  mode: ProbeMode;
  probed_at: number;
  latency_ms: number;
  ok: boolean;
  reply: string;
  error: string;
  question_id?: string;
  question_title?: string;
  question?: string;
  expected_answer?: string;
  iq_answer?: string;
  iq_correct?: boolean;
}

export interface History {
  total: number;
  success_rate: number;
  average_latency_ms: number;
  iq_total: number;
  iq_success_rate: number;
  recent: Sample[];
}

export interface Row {
  target: Target;
  channel_name: string;
  credential_label: string;
  channel_enabled: boolean;
  credential_enabled: boolean;
  credential_disabled?: boolean;
  available: boolean;
  configuration_error?: string;
  /** Server-selected next IQ item for this target, not a writable cursor. */
  next_question_id?: string;
  latest: Sample | null;
  history: History;
}

export interface TaskView extends Task {
  in_window: boolean;
  next_due_at: number;
  next_target?: Target;
  /** Target captured by the active probe; absent when the task is idle. */
  running_target?: Target;
  running: boolean;
  rows: Row[];
}

export interface RunInput {
  target?: Target;
  mode?: ProbeMode;
}

export interface HistoryPage {
  samples: Sample[];
  total: number;
  offset: number;
}

export function targetKey(target: Target): string {
  return JSON.stringify([target.channel_id, target.model, target.credential_id]);
}

// PUT is a full replacement. Never pass a TaskView's runtime fields in its body.
export function taskInput(task: TaskInput): TaskInput {
  const bank = task.questions?.map(({ id, title, question, answer, enabled }) => ({
    id, ...(title?.trim() ? { title: title.trim() } : {}), question, answer, enabled,
  }))
    ?? (task.question.trim() && task.answer.trim() ? taskQuestions(task) : undefined);
  return {
    name: task.name,
    targets: task.targets.map(({ channel_id, model, credential_id }) => ({ channel_id, model, credential_id })),
    interval_minutes: task.interval_minutes,
    enabled: task.enabled,
    mode: task.mode,
    weekdays: task.weekdays,
    start_hour: task.start_hour,
    end_hour: task.end_hour,
    ...(bank ? questionFields(bank) : { question: task.question, answer: task.answer }),
    ...(task.questions_revision ? { questions_revision: task.questions_revision } : {}),
  };
}

const base = '/admin/axo/monitor';
const taskPath = (id: string) => `/tasks/${encodeURIComponent(id)}`;
const request = <T>(path: string, options: Parameters<typeof apiRequest>[1] = {}): Promise<T> =>
  apiRequest<T>(`${base}${path}`, { ...options, requireAuth: true });

export type ChannelMonitorHealth = { model: string; probed_at: number; latency_ms: number; ok: boolean; not_applicable?: true };

export function useChannelMonitorHealth(enabled: boolean) {
  return useQuery({
    queryKey: [...monitorKeys.tasks, 'channel-health'],
    queryFn: () => request<Record<number, ChannelMonitorHealth>>('/channel-health'),
    enabled,
    refetchInterval: 10_000,
    refetchIntervalInBackground: false,
    retry: false,
  });
}

export const monitorApi = {
  catalog: () => request<Catalog>('/targets'),
  tasks: () => request<TaskView[]>('/tasks'),
  // Creation cannot arm a task, even if a caller accidentally supplies enabled=true.
  create: (input: TaskInput) => request<TaskView>('/tasks', { method: 'POST', body: { ...input, enabled: false } }),
  update: (id: string, input: TaskInput) => request<TaskView>(taskPath(id), { method: 'PUT', body: input }),
  schedule: (id: string, enabled: boolean) => request<TaskView>(`${taskPath(id)}/schedule`, { method: 'PUT', body: { enabled } }),
  delete: (id: string) => request<{ deleted: true }>(taskPath(id), { method: 'DELETE' }),
  run: (id: string, input: RunInput) => request<Sample>(`${taskPath(id)}/run`, { method: 'POST', body: input }),
  history: (id: string, target: Target | undefined, offset: number): Promise<HistoryPage> => {
    const params = new URLSearchParams({ offset: String(offset), limit: '200' });
    if (target) {
      params.set('channel_id', String(target.channel_id));
      params.set('model', target.model);
      params.set('credential_id', target.credential_id);
    }
    return request<HistoryPage>(`${taskPath(id)}/history?${params.toString()}`);
  },
};

export const monitorKeys = {
  tasks: ['axo', 'monitor', 'tasks'] as const,
  catalog: ['axo', 'monitor', 'targets'] as const,
  history: ['axo', 'monitor', 'history'] as const,
  writes: ['axo', 'monitor', 'write'] as const,
  run: ['axo', 'monitor', 'run'] as const,
};

async function invalidateResults(queryClient: QueryClient, id?: string, includeCatalog = false) {
  const invalidations = [
    queryClient.invalidateQueries({ queryKey: monitorKeys.tasks }),
    queryClient.invalidateQueries({ queryKey: id ? [...monitorKeys.history, id] : monitorKeys.history }),
  ];
  if (includeCatalog) {
    invalidations.push(queryClient.invalidateQueries({ queryKey: monitorKeys.catalog }));
  }
  await Promise.all(invalidations);
}

export function useMonitorCatalog() {
  return useQuery({
    queryKey: monitorKeys.catalog,
    queryFn: monitorApi.catalog,
    refetchInterval: 30_000,
    refetchIntervalInBackground: false,
    retry: false,
  });
}

export function useMonitorTasks() {
  return useQuery({
    queryKey: monitorKeys.tasks,
    queryFn: monitorApi.tasks,
    refetchInterval: 10_000,
    refetchIntervalInBackground: false,
    retry: false,
  });
}

export function useSaveMonitorTask() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationKey: monitorKeys.writes,
    mutationFn: (change: { id?: string; input: TaskInput } | { id: string; enabled: boolean }) => {
      if ('enabled' in change) return monitorApi.schedule(change.id, change.enabled);
      return change.id === undefined ? monitorApi.create(change.input) : monitorApi.update(change.id, change.input);
    },
    retry: false,
    onSuccess: (task) => {
      queryClient.setQueryData<TaskView[]>(monitorKeys.tasks, (tasks) => {
        if (!tasks) return tasks;
        const syncShared = (item: TaskView): TaskView => ({
          ...item,
          question: task.question,
          answer: task.answer,
          questions: task.questions,
          questions_revision: task.questions_revision,
        });
        return tasks.some((item) => item.id === task.id)
          ? tasks.map((item) => item.id === task.id ? task : syncShared(item))
          : [...tasks.map(syncShared), task];
      });
      if (task.questions_revision) {
        queryClient.setQueryData<Catalog>(monitorKeys.catalog, (catalog) => {
          if (!catalog) return catalog;
          const questions = task.questions !== undefined
            ? task.questions
            : (task.questions_revision !== uninitializedBankRevision && !task.question && !task.answer ? [] : catalog.questions);
          return {
            ...catalog,
            ...(questions !== undefined ? { questions } : {}),
            questions_revision: task.questions_revision,
          };
        });
      }
    },
    onSettled: (task, _error, variables) => invalidateResults(queryClient, task?.id ?? variables.id, true),
  });
}

export function useDeleteMonitorTask() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationKey: monitorKeys.writes,
    mutationFn: monitorApi.delete,
    retry: false,
    onSuccess: (_result, id) => {
      queryClient.setQueryData<TaskView[]>(monitorKeys.tasks, (tasks) => tasks?.filter((task) => task.id !== id));
      queryClient.removeQueries({ queryKey: [...monitorKeys.history, id] });
    },
    onSettled: (_result, _error, id) => invalidateResults(queryClient, id, true),
  });
}

export function useRunMonitorTarget() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationKey: monitorKeys.run,
    mutationFn: ({ id, input }: { id: string; input: RunInput }) => monitorApi.run(id, input),
    retry: false,
    onSettled: (_sample, _error, variables) => invalidateResults(queryClient, variables.id),
  });
}

export function useMonitorHistory(id: string, target?: Target) {
  return useInfiniteQuery({
    queryKey: [...monitorKeys.history, id, target ? targetKey(target) : 'all'],
    queryFn: ({ pageParam }) => monitorApi.history(id, target, pageParam),
    initialPageParam: 0,
    getNextPageParam: (page) => {
      const next = page.offset + page.samples.length;
      return page.samples.length > 0 && next < page.total ? next : undefined;
    },
    retry: false,
  });
}
