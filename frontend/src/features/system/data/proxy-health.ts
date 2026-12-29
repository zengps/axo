import { useCallback, useState, useSyncExternalStore } from 'react';
import { onlineManager, useIsFetching, useMutation, useQuery, useQueryClient, type UseMutationResult } from '@tanstack/react-query';
import { z } from 'zod';
import { API_BASE_URL } from '@/lib/api-client';
import { getTokenFromStorage, useAuthStore } from '@/stores/authStore';
import { usePermissions } from '@/hooks/usePermissions';
import { inspectPresetAddress } from './proxy-preset-address';

const healthEndpoint = '/admin/axo/proxy-health';
const checkEndpoint = '/admin/axo/proxy-health/check';
const scheduleEndpoint = '/admin/axo/proxy-health/schedule';
export const proxyHealthQueryKey = ['axo', 'egress', 'proxy-health'] as const;
export const activeProxyHealthQueries = { queryKey: proxyHealthQueryKey, type: 'active' } as const;

export const PROXY_HEALTH_INTERVALS = [0, 15, 30, 60] as const;
export type ProxyHealthInterval = (typeof PROXY_HEALTH_INTERVALS)[number];
export type ProxyHealthStatus = 'unchecked' | 'available' | 'unavailable';

const subscribeOnline = (notify: () => void) => onlineManager.subscribe(notify);
const isOnline = () => onlineManager.isOnline();

const optionalTrimmedString = (value: unknown) => (typeof value === 'string' && value.trim() ? value.trim() : undefined);

const canonicalAddressSchema = z
  .string()
  .regex(/^(?:[a-z0-9._-]+|\[[a-f0-9:.]+\]):\d{1,5}$/i)
  .refine((value) => {
    const port = Number(value.slice(value.lastIndexOf(':') + 1));
    return Number.isInteger(port) && port >= 1 && port <= 65535;
  });

const healthRowSchema = z.object({
  id: z.string().min(1).max(256),
  address: canonicalAddressSchema,
  status: z.enum(['unchecked', 'available', 'unavailable']).catch('unchecked'),
  ip: z.preprocess(optionalTrimmedString, z.string().max(64).regex(/^[0-9a-fA-F:.]+$/).optional()).catch(undefined),
  region: z
    .preprocess((value) => {
      const text = optionalTrimmedString(value);
      return text ? text.toUpperCase() : undefined;
    }, z.string().regex(/^[A-Z]{2}$|^T1$/).optional())
    .catch(undefined),
  checked_at: z
    .preprocess(
      optionalTrimmedString,
      z.string().refine((value) => !Number.isNaN(Date.parse(value))).optional()
    )
    .catch(undefined),
  latency_ms: z
    .preprocess((value) => (value === null || value === undefined ? undefined : value), z.number().finite().nonnegative().optional())
    .catch(undefined),
  checking: z.boolean().optional().catch(undefined),
  stale: z.boolean().optional().catch(undefined),
});

const intervalSchema = z
  .number()
  .int()
  .refine((value): value is ProxyHealthInterval => value === 0 || value === 15 || value === 30 || value === 60);

const healthSnapshotSchema = z.object({
  interval_minutes: intervalSchema,
  running: z.boolean(),
  rows: z.preprocess((value) => (value === null || value === undefined ? [] : value), z.array(healthRowSchema)),
});

export type ProxyHealthRow = z.infer<typeof healthRowSchema>;
export type ProxyHealthSnapshot = z.infer<typeof healthSnapshotSchema>;

export type ProxyHealthProblem = 'denied' | 'offline' | 'failed';
export type ProxyHealthScheduleProblem = 'denied' | 'offline' | 'failed';
export class ProxyHealthError extends Error {
  constructor(
    readonly status: number,
    readonly problem: ProxyHealthProblem
  ) {
    super(problem);
    this.name = 'ProxyHealthError';
  }
}

export function canonicalHealthAddress(address: string): string {
  // Health rows are already canonical server-issued host:port values. Re-run the
  // same parser used for inventory joins so IPv4-mapped IPv6 forms normalize
  // identically; never reconstruct an address from a host or port guess.
  return inspectPresetAddress(`http://${address}`)?.endpoint ?? '';
}

const regionNamesCache = new Map<string, Intl.DisplayNames | null>();

// Region MUST be derived only from the backend's measured IP trace `region` field, never from a node or preset name.
export function formatRegion(code: string | undefined | null, language: string): string | null {
  if (!code) return null;
  const normalized = code.trim().toUpperCase();
  if (!/^[A-Z]{2}$|^T1$/.test(normalized)) return null;
  if (normalized === 'T1' || normalized === 'XX') return normalized;
  const locale = language.toLowerCase().startsWith('zh') ? 'zh-CN' : 'en';
  let display = regionNamesCache.get(locale);
  if (display === undefined) {
    try {
      display =
        typeof Intl !== 'undefined' && typeof Intl.DisplayNames === 'function'
          ? new Intl.DisplayNames([locale], { type: 'region', style: 'short' })
          : null;
    } catch {
      display = null;
    }
    regionNamesCache.set(locale, display);
  }
  if (!display) return normalized;
  try {
    const localized = display.of(normalized);
    if (!localized || localized.toUpperCase() === normalized) return normalized;
    return `${localized} (${normalized})`;
  } catch {
    return normalized;
  }
}

export function formatSampleTime(
  iso: string | undefined | null,
  language: string,
  nowMs = Date.now()
): { compact: string; full: string } | null {
  if (!iso) return null;
  const ms = Date.parse(iso);
  if (Number.isNaN(ms)) return null;
  const date = new Date(ms);
  const now = new Date(nowMs);
  const locale = language.toLowerCase().startsWith('zh') ? 'zh-CN' : 'en-US';
  const sameDay =
    date.getFullYear() === now.getFullYear() && date.getMonth() === now.getMonth() && date.getDate() === now.getDate();
  try {
    const compact = sameDay
      ? date.toLocaleTimeString(locale, { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false })
      : date.toLocaleString(locale, { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false });
    const full = date.toLocaleString(locale, {
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
      hour12: false,
    });
    return { compact, full };
  } catch {
    const fallback = iso.slice(0, 19).replace('T', ' ');
    return { compact: fallback, full: fallback };
  }
}

export function isHealthRowStale(
  row: Pick<ProxyHealthRow, 'checked_at' | 'stale'>,
  intervalMinutes: ProxyHealthInterval,
  nowMs = Date.now()
): boolean {
  if (row.stale) return true;
  if (!row.checked_at) return false;
  const checkedMs = Date.parse(row.checked_at);
  if (Number.isNaN(checkedMs)) return true;
  // A manual sample is still only a diagnostic snapshot. With scheduling off,
  // expire it after one hour rather than leaving an old green badge forever.
  const maxAgeMs = intervalMinutes > 0
    ? intervalMinutes * 2 * 60_000 + 2 * 60_000
    : 60 * 60_000;
  return nowMs - checkedMs > maxAgeMs;
}

export type RowHealthDisplayState =
  | 'available'
  | 'unavailable'
  | 'unchecked'
  | 'checking'
  | 'loading'
  | 'stale'
  | 'unknown';

export interface RowHealthDisplay {
  state: RowHealthDisplayState;
  ip: string | null;
  regionCode: string | null;
  checkedAt: string | null;
  latencyMs: number | null;
  stale: boolean;
  checking: boolean;
}

export function deriveRowHealthDisplay(
  health: Pick<ProxyHealthState, 'verified' | 'loading' | 'problem' | 'intervalMinutes'>,
  row: ProxyHealthRow | undefined,
  isRowChecking: boolean,
  nowMs = Date.now()
): RowHealthDisplay {
  if (health.problem === 'denied') {
    return { state: 'unknown', ip: null, regionCode: null, checkedAt: null, latencyMs: null, stale: false, checking: false };
  }
  if (health.loading) {
    return { state: 'loading', ip: null, regionCode: null, checkedAt: null, latencyMs: null, stale: false, checking: false };
  }
  if (isRowChecking || (health.verified && row?.checking === true)) {
    return {
      state: 'checking',
      ip: null,
      regionCode: null,
      checkedAt: row?.checked_at ?? null,
      latencyMs: null,
      stale: false,
      checking: true,
    };
  }
  if (!health.verified) {
    if (row && (row.status === 'available' || row.status === 'unavailable' || row.checked_at)) {
      return {
        state: 'stale',
        ip: null,
        regionCode: null,
        checkedAt: row.checked_at ?? null,
        latencyMs: row.latency_ms ?? null,
        stale: true,
        checking: false,
      };
    }
    return { state: 'unknown', ip: null, regionCode: null, checkedAt: null, latencyMs: null, stale: false, checking: false };
  }
  if (!row || row.status === 'unchecked') {
    return { state: 'unchecked', ip: null, regionCode: null, checkedAt: null, latencyMs: null, stale: false, checking: false };
  }
  const interval = health.intervalMinutes ?? 0;
  if (row.status === 'unavailable') {
    const stale = isHealthRowStale(row, interval, nowMs);
    return {
      state: stale ? 'stale' : 'unavailable',
      ip: null,
      regionCode: null,
      checkedAt: row.checked_at ?? null,
      latencyMs: row.latency_ms ?? null,
      stale,
      checking: false,
    };
  }
  // Never show green "available" without a valid probe timestamp or when stale.
  if (!row.checked_at) {
    return { state: 'unchecked', ip: null, regionCode: null, checkedAt: null, latencyMs: null, stale: false, checking: false };
  }
  if (isHealthRowStale(row, interval, nowMs)) {
    return {
      state: 'stale',
      ip: null,
      regionCode: null,
      checkedAt: row.checked_at,
      latencyMs: row.latency_ms ?? null,
      stale: true,
      checking: false,
    };
  }
  return {
    state: 'available',
    ip: row.ip ?? null,
    regionCode: row.region ?? null,
    checkedAt: row.checked_at,
    latencyMs: row.latency_ms ?? null,
    stale: false,
    checking: false,
  };
}

async function healthRequest(
  path: string,
  options: { userId: string | undefined; method?: 'GET' | 'PUT' | 'POST'; body?: Record<string, unknown> }
): Promise<{ status: number; data: unknown }> {
  const { accessToken, user } = useAuthStore.getState().auth;
  if (!accessToken || user?.isOwner !== true || !options.userId || user.id !== options.userId) throw new ProxyHealthError(403, 'denied');
  const method = options.method ?? 'GET';
  if (method !== 'GET' && !isOnline()) throw new ProxyHealthError(0, 'offline');

  const headers: Record<string, string> = { 'Content-Type': 'application/json' };
  const token = getTokenFromStorage() || accessToken;
  if (token) headers.Authorization = `Bearer ${token}`;

  let response: Response;
  try {
    response = await fetch(`${API_BASE_URL}${path}`, {
      method,
      headers,
      ...(options.body && method !== 'GET' ? { body: JSON.stringify(options.body) } : {}),
    });
  } catch {
    throw new ProxyHealthError(0, isOnline() ? 'failed' : 'offline');
  }

  let parsedBody: unknown = null;
  try {
    const contentType = response.headers?.get?.('content-type') ?? '';
    if (!contentType || contentType.includes('application/json')) {
      parsedBody = await response.json();
    }
  } catch {
    parsedBody = null;
  }

  if (!response.ok) {
    const status = response.status === 401 ? 403 : response.status;
    // Never forward server/upstream error messages into React Query state or DOM.
    if (status === 403) throw new ProxyHealthError(403, 'denied');
    throw new ProxyHealthError(status, 'failed');
  }

  return { status: response.status, data: parsedBody };
}

async function fetchProxyHealth(userId: string | undefined): Promise<ProxyHealthSnapshot> {
  const { data } = await healthRequest(healthEndpoint, { userId, method: 'GET' });
  const parsed = healthSnapshotSchema.safeParse(data);
  if (!parsed.success) throw new ProxyHealthError(0, 'failed');
  return parsed.data;
}

type ScheduleRequest = { userId: string; intervalMinutes: ProxyHealthInterval };

async function updateProxyHealthSchedule({ userId, intervalMinutes }: ScheduleRequest): Promise<ProxyHealthSnapshot | null> {
  if (!intervalSchema.safeParse(intervalMinutes).success) throw new ProxyHealthError(400, 'failed');
  const { data } = await healthRequest(scheduleEndpoint, { userId, method: 'PUT', body: { interval_minutes: intervalMinutes } });
  const parsed = healthSnapshotSchema.safeParse(data);
  return parsed.success ? parsed.data : null;
}

async function triggerCheckAll({ userId }: { userId: string }): Promise<void> {
  await healthRequest(checkEndpoint, { userId, method: 'POST', body: { all: true } });
}

export interface ProxyHealthState {
  intervalMinutes: ProxyHealthInterval | null;
  running: boolean;
  rows?: ProxyHealthRow[];
  verified: boolean;
  loading: boolean;
  refreshing: boolean;
  problem: ProxyHealthProblem | null;
  schedulePending: boolean;
  scheduleProblem: ProxyHealthScheduleProblem | null;
  checkAllPending: boolean;
  isRowChecking: (rowId?: string) => boolean;
  refresh: () => Promise<void>;
  checkAll: () => void;
  setSchedule: (interval: ProxyHealthInterval) => void;
  scheduleMutation: UseMutationResult<ProxyHealthSnapshot | null, Error, ScheduleRequest>;
}

// One observer per page/provider, never one poller per table cell. GET never probes.
export function useProxyHealth(enabled = true): ProxyHealthState {
  const client = useQueryClient();
  const online = useSyncExternalStore(subscribeOnline, isOnline, isOnline);
  const { user, isOwner } = usePermissions();
  const auth = useAuthStore((state) => state.auth);
  const allowed = enabled && !!auth.accessToken && auth.user?.isOwner === true && isOwner && auth.user.id === user?.id;
  const userId = user?.id;
  const queryKey = [...proxyHealthQueryKey, userId] as const;
  const fetching = useIsFetching({ queryKey, exact: true, type: 'active' });

  const [scheduleError, setScheduleError] = useState<{ userId: string; problem: ProxyHealthScheduleProblem } | null>(null);
  const scheduleProblem = scheduleError && scheduleError.userId === userId ? scheduleError.problem : null;
  const query = useQuery({
    queryKey,
    enabled: allowed,
    queryFn: async () => {
      const snapshot = await fetchProxyHealth(userId);
      setScheduleError((current) => current?.userId === userId ? null : current);
      return snapshot;
    },
    retry: false,
    staleTime: 0,
    refetchOnWindowFocus: false,
    refetchIntervalInBackground: false,
    refetchInterval: (state) => {
      if (!allowed || !isOnline()) return false;
      const err = state.state.error;
      if (err instanceof ProxyHealthError && err.problem === 'denied') return false;
      const data = state.state.data;
      if (data?.running) return 2000;
      if (data && data.interval_minutes > 0) return 60_000;
      return false;
    },
  });

  const denied = !allowed || scheduleProblem === 'denied' || (query.error instanceof ProxyHealthError && query.error.problem === 'denied');
  const snapshot = denied ? undefined : query.data;
  const verified = online && !denied && query.isSuccess && query.fetchStatus !== 'paused';

  const scheduleMutation = useMutation({
    mutationKey: [...queryKey, 'schedule'],
    mutationFn: updateProxyHealthSchedule,
    retry: false,
    networkMode: 'always',
    onMutate: ({ userId: requestUserId }) => {
      setScheduleError((current) => current?.userId === requestUserId ? null : current);
    },
    onSuccess: (nextSnapshot, { userId: requestUserId }) => {
      setScheduleError((current) => current?.userId === requestUserId ? null : current);
      // Variables capture the identity at dispatch; a later render must not re-key this reply.
      const requestKey = [...proxyHealthQueryKey, requestUserId] as const;
      if (nextSnapshot) {
        client.setQueryData(requestKey, nextSnapshot);
      } else {
        void client.invalidateQueries({ queryKey: requestKey, exact: true });
      }
    },
    onError: (error, { userId: requestUserId }) => {
      const problem: ProxyHealthScheduleProblem =
        error instanceof ProxyHealthError && (error.problem === 'denied' || error.problem === 'offline')
          ? error.problem
          : 'failed';
      if (useAuthStore.getState().auth.user?.id === requestUserId) setScheduleError({ userId: requestUserId, problem });
    },
  });

  const checkAllMutation = useMutation({
    mutationKey: [...queryKey, 'check-all'],
    mutationFn: triggerCheckAll,
    retry: false,
    networkMode: 'always',
    onSuccess: (_data, { userId: requestUserId }) => {
      const requestKey = [...proxyHealthQueryKey, requestUserId] as const;
      void client.invalidateQueries({ queryKey: requestKey, exact: true });
    },
  });

  const isRowChecking = useCallback(
    (rowId?: string) => verified && !!rowId && (snapshot?.rows.some((row) => row.id === rowId && row.checking === true) ?? false),
    [snapshot?.rows, verified]
  );

  const refresh = useCallback(async () => {
    setScheduleError(null);
    await client.refetchQueries(activeProxyHealthQueries);
  }, [client]);

  const { mutate: mutateSchedule } = scheduleMutation;
  const { mutate: mutateCheckAll } = checkAllMutation;

  const setSchedule = useCallback(
    (interval: ProxyHealthInterval) => {
      if (allowed && userId) mutateSchedule({ userId, intervalMinutes: interval });
    },
    [mutateSchedule, allowed, userId]
  );

  const checkAll = useCallback(() => {
    if (allowed && userId) mutateCheckAll({ userId });
  }, [mutateCheckAll, allowed, userId]);

  return {
    intervalMinutes: snapshot?.interval_minutes ?? null,
    running: verified && snapshot?.running === true,
    rows: snapshot?.rows,
    verified,
    loading: online && !denied && query.isPending,
    refreshing: fetching > 0,
    problem: denied ? 'denied' : !online ? 'offline' : query.isError ? 'failed' : null,
    schedulePending: scheduleMutation.isPending && scheduleMutation.variables?.userId === userId,
    scheduleProblem,
    checkAllPending: checkAllMutation.isPending && checkAllMutation.variables?.userId === userId,
    isRowChecking,
    refresh,
    checkAll,
    setSchedule,
    scheduleMutation,
  };
}
