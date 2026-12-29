import { useMutation, useMutationState, useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query';
import { useAuthStore } from '@/stores/authStore';
import { useSelectedProjectId } from '@/stores/projectStore';
import { apiRequest } from '@/lib/api-client';

export type RoutingStrategy = 'adaptive' | 'failover' | 'circuit-breaker' | 'round-robin';
export type StickyMode = string;

export interface ApiPath {
  id: string;
  label: string;
  path: string;
}

export interface ApiKeyMetadata {
  id: number;
  name: string;
}

export interface ConfiguredMember {
  channel_id: number;
  channel_name: string;
  status: string;
  enabled: boolean;
  participation_enabled?: boolean;
  actual_models: string[];
  sources: string[];
  ordering_weight: number | null;
  association_priority: number | null;
  configured_order: number;
}

export interface GroupSummary {
  name: string;
  kinds: string[];
  channel_count: number;
  enabled_count: number;
  members: ConfiguredMember[];
}

export interface SystemPolicy {
  strategy: RoutingStrategy | string;
  sticky: StickyMode;
  strategy_source?: string;
  sticky_source?: string;
}

export interface GroupsSnapshot {
  captured_at: string;
  cache_version?: string | number | null;
  system_policy: SystemPolicy;
  api_paths: ApiPath[];
  api_keys: ApiKeyMetadata[];
  groups: GroupSummary[];
}

export interface ScorePart {
  id: string;
  value: number | null;
  detail?: string;
}

export interface PreviewMember extends ConfiguredMember {
  eligible: boolean;
  eligibility_reason?: string | null;
  rank_min: number | null;
  rank_max: number | null;
  score: number | null;
  score_max: number | null;
  score_parts: ScorePart[];
  request_count: number | null;
  consecutive_failures: number | null;
  last_failure_at: string | null;
  sticky_source: string | null;
  health: string | null;
  deferred: boolean;
  top_k_status: 'within' | 'possible' | 'outside' | 'excluded';
  notes: string[];
  recent_health?: {
    results: ('success' | 'failure' | 'canceled')[];
    check_successes?: number;
    weighted_rate?: number;
    avg_response_ms: number | null;
    avg_first_token_ms: number | null;
  };
}

export interface EffectivePolicy extends SystemPolicy {
  strategy_source: string;
  sticky_source: string;
}

export interface PreviewResponse {
  captured_at: string;
  inbound_model: string;
  mapped_model: string | null;
  api_path: string;
  effective_policy: EffectivePolicy;
  ranking_kind: 'contextual' | 'partial' | 'configured-only' | 'bounded-jitter' | string;
  unresolved_conditions: string[];
  top_k: number | null;
  recent_health_unavailable?: boolean;
  members: PreviewMember[];
}

export interface PreviewRequest {
  api_path: string;
  inbound_model: string;
  strategy?: RoutingStrategy;
  api_key_id?: number;
  trace_id?: string;
  thread_id?: string;
  stream: boolean;
  prompt_tokens?: number;
}

export interface ParticipationRequest {
  group: string;
  channel_id: number;
  enabled: boolean;
}

export interface RecentRoutingRequest {
  request_id: number;
  created_at: string;
  status: string;
  api_key_id: number | null;
  api_key_name: string;
  api_path: string;
  stream: boolean;
  trace_id: string | null;
  thread_id: string | null;
  executions: {
    execution_id: number;
    channel_id: number | null;
    channel_name: string;
    model: string;
    status: string;
  }[];
}

export interface RecentRoutingResponse {
  requests: RecentRoutingRequest[];
}
const base = '/admin/axo';
const groupsKey = ['axo', 'groups'];

function httpStatus(error: unknown) {
  return error && typeof error === 'object' && 'status' in error && typeof error.status === 'number' ? error.status : undefined;
}

export function isGroupAccessError(error: unknown) {
  const status = httpStatus(error);
  return status === 401 || status === 403;
}

export function isTransientGroupError(error: unknown) {
  const status = httpStatus(error);
  return status === 0 || status === 408 || status === 429 || (status !== undefined && status >= 500 && status < 600);
}

function canPoll({ state }: { state: { error: unknown } }) {
  return !state.error || isTransientGroupError(state.error);
}

function pollOptions(interval: number, staleTime: number) {
  return {
    retry: false,
    staleTime,
    refetchInterval: (query: Parameters<typeof canPoll>[0]): number | false => (canPoll(query) ? interval : false),
    refetchOnWindowFocus: canPoll,
    refetchOnReconnect: canPoll,
  };
}

// Configuration changes on edits, not on each routing tick. A successful PUT
// invalidates it immediately; manual refresh also bypasses the freshness window.
const indexReads = pollOptions(30_000, 30_000);
const liveReads = pollOptions(5_000, 10_000);
const previewReads = pollOptions(2_000, 10_000);

const request = async <T>(path: string, options: Parameters<typeof apiRequest>[1] = {}, projectId?: string | null): Promise<T> => {
  try {
    return await apiRequest<T>(`${base}${path}`, {
      ...options,
      headers: { ...(projectId ? { 'X-Project-ID': projectId } : {}), ...options.headers },
      requireAuth: true,
    });
  } catch (error) {
    // apiRequest wraps fetch aborts as status 0. A superseded read is not a
    // network failure (and even a late 401 must not reset a newer session).
    options.signal?.throwIfAborted();
    if (httpStatus(error) === 401) {
      useAuthStore.getState().auth.reset();
    }
    throw error;
  }
};

export const groupsApi = {
  snapshot: (projectId?: string | null, signal?: AbortSignal) => request<GroupsSnapshot>('/groups', { signal }, projectId),
  preview: (input: PreviewRequest, projectId?: string | null, signal?: AbortSignal) =>
    request<PreviewResponse>('/groups/preview', { method: 'POST', body: input, signal }, projectId),
  recent: (model: string, projectId?: string | null, signal?: AbortSignal) =>
    request<RecentRoutingResponse>(`/groups/recent?inbound_model=${encodeURIComponent(model)}`, { signal }, projectId),
  participation: (input: ParticipationRequest, projectId?: string | null) =>
    request<void>('/groups/participation', { method: 'PUT', body: input, responseType: 'none' }, projectId),
};

export function useGroupsSnapshot() {
  const projectId = useSelectedProjectId();
  return useQuery({
    queryKey: [...groupsKey, projectId],
    queryFn: ({ signal }) => groupsApi.snapshot(projectId, signal),
    ...indexReads,
  });
}

export function useGroupPreview(group: string | undefined, policy: SystemPolicy | undefined, input: PreviewRequest | null) {
  const projectId = useSelectedProjectId();
  return useQuery({
    queryKey: [...groupsKey, 'preview', projectId, group, policy?.strategy, policy?.sticky, input],
    queryFn: ({ signal }) => groupsApi.preview(input as PreviewRequest, projectId, signal),
    enabled: input !== null,
    ...previewReads,
  });
}

type ParticipationEdit = { input: ParticipationRequest; projectId: string | null };
const participationKeys = [...groupsKey, 'participation'];

// A successful PUT is authoritative for this switch. Reads started before the
// acknowledgement must not undo it. Fresh rankings are read in the background.
export async function saveGroupParticipation(client: QueryClient, { input, projectId }: ParticipationEdit) {
  await groupsApi.participation(input, projectId);
  const snapshot = { queryKey: [...groupsKey, projectId], exact: true };
  const previews = { queryKey: [...groupsKey, 'preview', projectId] };
  void client.cancelQueries(snapshot);
  void client.cancelQueries(previews);
  client.setQueryData<GroupsSnapshot>(
    snapshot.queryKey,
    (data) =>
      data && {
        ...data,
        groups: data.groups.map((group) =>
          group.name !== input.group
            ? group
            : {
                ...group,
                members: group.members.map((row) =>
                  row.channel_id === input.channel_id ? { ...row, participation_enabled: input.enabled } : row
                ),
              }
        ),
      }
  );
  // The selected group can be an alias for a different effective group.
  // Do not publish the switch in any other group's preview of this channel.
  client.setQueriesData<PreviewResponse>(previews, (data) => {
    if (!data || (data.mapped_model || data.inbound_model) !== input.group) return undefined;
    return {
      ...data,
      members: data.members.map((row) => (row.channel_id === input.channel_id ? { ...row, participation_enabled: input.enabled } : row)),
    };
  });
  void client.refetchQueries({ ...snapshot, type: 'active' });
  void client.invalidateQueries(previews);
  // Unmounted channel pages fetch fresh data when reopened; they do not gate this save.
  void client.invalidateQueries({ queryKey: ['channels'] });
  void client.invalidateQueries({ queryKey: ['channel', String(input.channel_id)] });
}

export function useGroupParticipation(group: string | undefined) {
  const projectId = useSelectedProjectId();
  const client = useQueryClient();
  const mutationKey = [...participationKeys, projectId];
  const edits = useMutationState({
    filters: { mutationKey: participationKeys, predicate: (m) => m.state.status !== 'idle' },
    select: ({ state }) => ({ ...(state.variables as ParticipationEdit), status: state.status, error: state.error }),
  });
  const { mutate } = useMutation({
    mutationKey,
    mutationFn: (edit: ParticipationEdit) => saveGroupParticipation(client, edit),
    retry: false,
    onError: (error, { projectId }) => {
      // A conflict or a lost acknowledgement does not tell us the stored value.
      if (isGroupAccessError(error)) return;
      void client.invalidateQueries({ queryKey: [...groupsKey, projectId], exact: true });
      void client.invalidateQueries({ queryKey: [...groupsKey, 'preview', projectId] });
    },
  });
  const pendingIds = new Set<number>();
  const errors = new Map<number, string>();
  for (const edit of edits) {
    if (edit.projectId !== projectId) continue;
    if (edit.status === 'pending') pendingIds.add(edit.input.channel_id);
    if (edit.input.group !== group) continue;
    if (edit.status === 'error') errors.set(edit.input.channel_id, errorMessage(edit.error));
    else errors.delete(edit.input.channel_id);
  }
  return {
    pendingIds,
    errors,
    save(channelId: number, enabled: boolean) {
      if (
        !group ||
        client.isMutating({
          mutationKey,
          exact: true,
          predicate: (m) => (m.state.variables as ParticipationEdit).input.channel_id === channelId,
        })
      )
        return;
      mutate({ input: { group, channel_id: channelId, enabled }, projectId });
    },
  };
}

export function useRecentRoutingRequests(model: string | null) {
  const projectId = useSelectedProjectId();
  return useQuery({
    queryKey: [...groupsKey, 'recent', projectId, model],
    queryFn: ({ signal }) => groupsApi.recent(model!, projectId, signal),
    enabled: model !== null && !!projectId,
    ...liveReads,
  });
}

export function errorMessage(error: unknown): string {
  const message = error instanceof Error ? error.message : String(error);
  const status = httpStatus(error);
  return status && !message.startsWith(`HTTP ${status}`) ? `HTTP ${status}: ${message}` : message;
}
