import { useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { RefreshCw } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { cn } from '@/lib/utils';
import { usePermissions } from '@/hooks/usePermissions';
import { useAuthStore } from '@/stores/authStore';
import { formatRegion, type RowHealthDisplay } from '../data/proxy-health';
import { useProxyGeoLocation } from '../data/proxy-geo';
import { IP_STATS_REFRESH_SECONDS, orderIPStatRows, useProxyIPStats, type ProxyIPStatRow } from '../data/proxy-ip-stats';

const WINDOWS = [1, 7, 14] as const;

function ExitCell({ row }: { row: ProxyIPStatRow }) {
  const { t, i18n } = useTranslation();
  const display: RowHealthDisplay = {
    state: 'available',
    ip: row.ip,
    regionCode: row.region ?? null,
    checkedAt: row.last_seen_at,
    latencyMs: null,
    stale: false,
    checking: false,
  };
  const location = useProxyGeoLocation(display);
  const code = location?.country_code || row.region;
  const country = formatRegion(code, i18n.language) || location?.country;
  const flag = code && /^[A-Z]{2}$/.test(code) && code !== 'XX' ? code.toLowerCase() : null;
  return (
    <div className='min-w-0'>
      <span className='flex items-center gap-1.5'>
        {flag && <span aria-hidden='true' className={cn('fi shrink-0 rounded-sm', `fi-${flag}`)} />}
        <span className='truncate'>{[country, location?.city].filter(Boolean).join(' · ') || t('system.proxy.location.unknown')}</span>
      </span>
      <span className='text-muted-foreground font-mono text-xs tabular-nums'>{row.ip}</span>
    </div>
  );
}

export function ProxyIPStatsPanel() {
  const { t } = useTranslation();
  const { user, isOwner } = usePermissions();
  const auth = useAuthStore((state) => state.auth);
  const [days, setDays] = useState<(typeof WINDOWS)[number]>(7);
  const query = useProxyIPStats(user?.id ? String(user.id) : '', days);
  const data = query.data;
  const problem = query.isError ? (query.error instanceof Error && query.error.name === 'IPStatsAccessDenied' ? 'denied' : 'failed') : null;
  const refreshing = query.isFetching;
  const rows = useMemo(() => orderIPStatRows((data?.rows ?? []).filter((row) => row.name.trim().length > 0)), [data]);
  if (!auth.accessToken || auth.user?.isOwner !== true || !isOwner || !user?.id || auth.user.id !== user.id) return null;

  return (
    <section aria-labelledby='proxy-ip-stats-title' className='shadow-soft border-border bg-card rounded-2xl border p-4 sm:p-6'>
      <header className='mb-4 flex flex-wrap items-start justify-between gap-3'>
        <div className='min-w-0'>
          <h2 id='proxy-ip-stats-title' className='text-xl font-semibold'>{t('system.proxy.ipStats.title')}</h2>
          <p className='text-muted-foreground mt-1 text-sm'>{t('system.proxy.ipStats.description')}</p>
        </div>
        <div className='flex items-center gap-2'>
          <select
            aria-label={t('system.proxy.ipStats.window')}
            className='border-input bg-background text-foreground focus-visible:ring-ring h-9 w-32 rounded-md border px-2 text-sm font-medium focus-visible:ring-2 focus-visible:outline-none'
            value={days}
            onChange={(event) => setDays(Number(event.currentTarget.value) as (typeof WINDOWS)[number])}
          >
            {WINDOWS.map((value) => (
              <option key={value} value={value}>{t('system.proxy.ipStats.days', { count: value })}</option>
            ))}
          </select>
          <Button type='button' variant='outline' size='sm' className='h-9 sm:h-8' disabled={refreshing} onClick={() => void query.refetch()}>
            <RefreshCw aria-hidden='true' className={cn('size-3.5', refreshing && 'motion-safe:animate-spin')} />
            {t('system.proxy.refresh')}
          </Button>
        </div>
      </header>

      {problem && (
        <p role='alert' className='text-destructive mb-3 text-sm'>
          {t(`system.proxy.ipStats.problem.${problem}`)}
        </p>
      )}
      {data?.saveFailed && (
        <p role='alert' className='mb-3 text-sm text-amber-700 dark:text-amber-400'>{t('system.proxy.ipStats.saveFailed')}</p>
      )}

      {rows.length === 0 ? (
        <p role='status' className='text-muted-foreground flex min-h-24 items-center justify-center text-sm'>
          {!data && !problem ? t('common.loading') : t('system.proxy.ipStats.empty')}
        </p>
      ) : (
        <div className='overflow-x-auto'>
          <table className='w-full min-w-[46rem] border-collapse text-sm'>
            <thead>
              <tr className='text-muted-foreground border-border border-b text-left text-xs'>
                <th scope='col' className='py-2 pr-3 font-medium'>{t('system.proxy.ipStats.channel')}</th>
                <th scope='col' className='py-2 pr-3 font-medium'>{t('system.proxy.ipStats.exit')}</th>
                <th scope='col' className='py-2 pr-3 text-right font-medium'>{t('system.proxy.ipStats.success')}</th>
                <th scope='col' className='py-2 pr-3 text-right font-medium'>{t('system.proxy.ipStats.failure')}</th>
                <th scope='col' className='py-2 pr-3 text-right font-medium'>{t('system.proxy.ipStats.latency')}</th>
                <th scope='col' className='py-2 pr-3 text-right font-medium'>{t('system.proxy.ipStats.firstToken')}</th>
                <th scope='col' className='py-2 text-right font-medium'>{t('system.proxy.ipStats.lastSeen')}</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((row) => (
                <tr key={`${row.channel_id}|${row.ip}`} className='border-border/60 border-b last:border-0'>
                  <td className='py-2 pr-3'>
                    <span className='block truncate font-medium'>{row.name}</span>
                  </td>
                  <td className='py-2 pr-3'><ExitCell row={row} /></td>
                  <td className='py-2 pr-3 text-right tabular-nums'>{row.success}</td>
                  <td className={cn('py-2 pr-3 text-right tabular-nums', row.failure > 0 && 'text-destructive font-medium')}>
                    {row.failure}
                  </td>
                  <td className='py-2 pr-3 text-right tabular-nums'>{row.avg_latency_ms ? `${(row.avg_latency_ms / 1000).toFixed(1)} s` : '—'}</td>
                  <td className='py-2 pr-3 text-right tabular-nums'>{row.avg_first_token_ms ? `${(row.avg_first_token_ms / 1000).toFixed(1)} s` : '—'}</td>
                  <td className='text-muted-foreground py-2 text-right text-xs tabular-nums'>
                    {new Date(row.last_seen_at).toLocaleString()}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {data && (
        <footer className='text-muted-foreground mt-3 space-y-1 text-xs'>
          <p>{t('system.proxy.ipStats.scope', { seconds: IP_STATS_REFRESH_SECONDS })}</p>
        </footer>
      )}
    </section>
  );
}
