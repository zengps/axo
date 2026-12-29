import { useState, useSyncExternalStore } from 'react';
import { z } from 'zod';
import { onlineManager, useQuery } from '@tanstack/react-query';
import { getTokenFromStorage, useAuthStore } from '@/stores/authStore';
import { API_BASE_URL } from '@/lib/api-client';

const monthSchema = z.string().regex(/^\d{4}-(0[1-9]|1[0-2])$/);
const trafficSchema = z.object({
  month: monthSchema,
  current_month: monthSchema,
  months: z.array(monthSchema),
  started_at: z.iso.datetime({ offset: true }),
  save_failed: z.boolean(),
  rows: z.array(
    z.object({
      channel_id: z.number().int().positive(),
      name: z.string().trim(),
      upload_bytes: z.number().int().nonnegative(),
      download_bytes: z.number().int().nonnegative(),
    })
  ),
});

export interface ProxyTrafficSnapshot {
  calendar: { currentMonth: string; months: string[]; startedAt: string };
  rows: z.infer<typeof trafficSchema>['rows'];
  upload: number;
  download: number;
  saveFailed: boolean;
}

class TrafficAccessDenied extends Error {}

async function fetchTraffic(userId: string, month: string, signal: AbortSignal): Promise<ProxyTrafficSnapshot> {
  const { accessToken, user } = useAuthStore.getState().auth;
  if (!accessToken || user?.isOwner !== true || !userId || user.id !== userId) throw new TrafficAccessDenied();

  // An unqualified GET follows the server's month boundary, even across midnight in an open tab.
  const path = '/admin/axo/proxy-traffic' + (month ? `?month=${encodeURIComponent(month)}` : '');
  const response = await fetch(`${API_BASE_URL}${path}`, {
    headers: { Authorization: `Bearer ${getTokenFromStorage() || accessToken}` },
    cache: 'no-store',
    signal,
  });
  if (response.status === 401 || response.status === 403) throw new TrafficAccessDenied();
  if (!response.ok) throw new Error('Traffic request failed');

  return parseProxyTrafficSnapshot(await response.json().catch(() => null), month);
}

export function parseProxyTrafficSnapshot(raw: unknown, requestedMonth = ''): ProxyTrafficSnapshot {
  const result = trafficSchema.safeParse(raw);
  if (!result.success || result.data.month !== (requestedMonth || result.data.current_month)) throw new Error('Invalid traffic snapshot');
  const { current_month, months, started_at, rows, save_failed } = result.data;
  let upload = 0;
  let download = 0;
  for (const row of rows) {
    upload += row.upload_bytes;
    download += row.download_bytes;
  }
  const visibleRows = rows
    .filter((row) => row.name.length > 0)
    .sort((a, b) => b.upload_bytes + b.download_bytes - (a.upload_bytes + a.download_bytes) || a.channel_id - b.channel_id);
  const calendar = { currentMonth: current_month, months: months.sort().reverse(), startedAt: started_at };
  return { calendar, rows: visibleRows, upload, download, saveFailed: save_failed };
}

export const TRAFFIC_REFRESH_SECONDS = 30;

const subscribeOnline = (notify: () => void) => onlineManager.subscribe(notify);
const isOnline = () => onlineManager.isOnline();

export function useProxyTraffic(userId: string) {
  // Keep the month picker usable during a history request or error, never the other month's readings.
  const [selection, setSelection] = useState<{ month: string; calendar: ProxyTrafficSnapshot['calendar'] }>();
  const month = selection?.month ?? '';
  const online = useSyncExternalStore(subscribeOnline, isOnline, isOnline);
  const query = useQuery({
    queryKey: ['axo', 'egress', 'proxy-traffic', userId, month],
    queryFn: ({ signal }) => fetchTraffic(userId, month, signal),
    retry: false,
    staleTime: 0,
    refetchOnWindowFocus: false,
    refetchIntervalInBackground: false,
    refetchInterval: ({ state }) => (!month && online && !(state.error instanceof TrafficAccessDenied) ? TRAFFIC_REFRESH_SECONDS * 1000 : false),
  });
  const denied = query.error instanceof TrafficAccessDenied;
  const calendar = denied ? undefined : query.data?.calendar ?? selection?.calendar;
  return {
    calendar,
    month: month || calendar?.currentMonth || '',
    selectMonth: (value: string) => {
      if (calendar) setSelection({ month: value === calendar.currentMonth ? '' : value, calendar });
    },
    data: denied ? undefined : query.data,
    problem: denied ? 'denied' : !online || query.isPaused ? 'offline' : query.isError ? 'failed' : null,
    refreshing: query.isFetching,
    refresh: () => void query.refetch(),
  };
}
