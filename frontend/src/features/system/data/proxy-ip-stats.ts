import { useSyncExternalStore } from 'react';
import { z } from 'zod';
import { onlineManager, useQuery } from '@tanstack/react-query';
import { getTokenFromStorage, useAuthStore } from '@/stores/authStore';
import { API_BASE_URL } from '@/lib/api-client';

export const IP_STATS_REFRESH_SECONDS = 30;

const regionSchema = z.string().regex(/^[A-Z]{2}$|^T1$/).optional();
const rowSchema = z.object({
  channel_id: z.number().int().positive(),
  name: z.string().trim(),
  ip: z.string().min(1).max(64),
  region: regionSchema.catch(undefined),
  success: z.number().int().nonnegative(),
  failure: z.number().int().nonnegative(),
  statuses: z.record(z.string().regex(/^\d{3}$/), z.number().int().positive()).optional(),
  avg_latency_ms: z.number().int().nonnegative(),
  avg_first_token_ms: z.number().int().nonnegative(),
  last_seen_at: z.iso.datetime({ offset: true }),
});
const statsSchema = z.object({
  days: z.number().int().min(1),
  started_at: z.iso.datetime({ offset: true }),
  save_failed: z.boolean(),
  rows: z.array(rowSchema),
});

export type ProxyIPStatRow = z.infer<typeof rowSchema>;
export interface ProxyIPStatsSnapshot {
  days: number;
  startedAt: string;
  saveFailed: boolean;
  rows: ProxyIPStatRow[];
}

class IPStatsAccessDenied extends Error {}

async function fetchStats(userId: string, days: number, signal: AbortSignal): Promise<ProxyIPStatsSnapshot> {
  const { accessToken, user } = useAuthStore.getState().auth;
  if (!accessToken || user?.isOwner !== true || !userId || user.id !== userId) throw new IPStatsAccessDenied();
  const response = await fetch(`${API_BASE_URL}/admin/axo/proxy-ip-stats?days=${days}`, {
    headers: { Authorization: `Bearer ${getTokenFromStorage() || accessToken}` },
    cache: 'no-store',
    signal,
  });
  if (response.status === 401 || response.status === 403) throw new IPStatsAccessDenied();
  if (!response.ok) throw new Error('IP statistics request failed');
  const result = statsSchema.safeParse(await response.json().catch(() => null));
  if (!result.success) throw new Error('Invalid IP statistics snapshot');
  return { days: result.data.days, startedAt: result.data.started_at, saveFailed: result.data.save_failed, rows: result.data.rows };
}

const subscribeOnline = (notify: () => void) => onlineManager.subscribe(notify);
const isOnline = () => onlineManager.isOnline();

export function useProxyIPStats(userId: string, days: number) {
  const online = useSyncExternalStore(subscribeOnline, isOnline, isOnline);
  return useQuery({
    queryKey: ['axo', 'egress', 'proxy-ip-stats', userId, days],
    queryFn: ({ signal }) => fetchStats(userId, days, signal),
    retry: false,
    staleTime: 0,
    refetchOnWindowFocus: false,
    refetchIntervalInBackground: false,
    refetchInterval: ({ state }) =>
      online && !(state.error instanceof IPStatsAccessDenied) ? IP_STATS_REFRESH_SECONDS * 1000 : false,
  });
}

// A failing exit first, then the busiest, then the most recent; the panel is
// the only reader, so the ordering lives beside it.
export function orderIPStatRows(rows: ProxyIPStatRow[]) {
  return [...rows].sort(
    (a, b) =>
      b.failure - a.failure ||
      b.success + b.failure - (a.success + a.failure) ||
      Date.parse(b.last_seen_at) - Date.parse(a.last_seen_at) ||
      a.channel_id - b.channel_id ||
      a.ip.localeCompare(b.ip)
  );
}
