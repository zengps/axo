import type { TimePeriod } from '@/components/time-period-selector';
import type { DashboardRange } from '../data/dashboard';

export const DASHBOARD_SCOPES: readonly TimePeriod[] = ['allTime', 'month', 'week', 'day'];
export const DEFAULT_DASHBOARD_SCOPE: TimePeriod = 'allTime';

export function parseDashboardScope(value: unknown, fallback: TimePeriod = DEFAULT_DASHBOARD_SCOPE): TimePeriod {
  return typeof value === 'string' && (DASHBOARD_SCOPES as readonly string[]).includes(value)
    ? (value as TimePeriod)
    : fallback;
}

export function dashboardSearch(search: Record<string, unknown>): { scope?: TimePeriod } {
  return search.scope === undefined ? {} : { scope: parseDashboardScope(search.scope) };
}

export function dashboardRangeEndpoint(scope: TimePeriod): string {
  return `/admin/axo/dashboard-range?scope=${encodeURIComponent(scope)}`;
}

export interface TrendChartDatum {
  name: string;
  requests: number;
  tokens: number;
  cost: number;
}

export function trendDateLabel(date: string, scope: TimePeriod, locale: string): string {
  if (scope === 'day') return `${date}:00`;
  const [year, month, day] = date.split('-').map(Number);
  if (!year || !month || !day) return date;
  return new Date(Date.UTC(year, month - 1, day)).toLocaleDateString(locale, {
    month: '2-digit',
    day: '2-digit',
    timeZone: 'UTC',
  });
}

export function toTrendChartData(trend: DashboardRange['trend'] | undefined, scope: TimePeriod, locale: string): TrendChartDatum[] {
  return (trend ?? []).map((stat) => ({
    name: trendDateLabel(stat.date, scope, locale),
    requests: stat.count,
    tokens: stat.tokens,
    cost: stat.cost,
  }));
}
