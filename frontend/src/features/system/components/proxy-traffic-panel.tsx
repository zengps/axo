'use client';

import { memo, useMemo } from 'react';
import { ArrowDown, ArrowDownWideNarrow, ArrowUp, RefreshCw } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { useAuthStore } from '@/stores/authStore';
import { cn } from '@/lib/utils';
import { usePermissions } from '@/hooks/usePermissions';
import { Button } from '@/components/ui/button';
import { TRAFFIC_REFRESH_SECONDS, useProxyTraffic, type ProxyTrafficSnapshot } from '../data/proxy-traffic';

const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB', 'EB'];
const exactBytes = new Intl.NumberFormat();

function byteCount(bytes: number) {
  let amount = bytes;
  let unit = 0;
  while (amount >= 1024) {
    amount /= 1024;
    unit++;
  }
  return (
    <span className='whitespace-nowrap tabular-nums' title={`${exactBytes.format(bytes)} B`}>
      {Math.round(amount * 100) / 100} {units[unit]}
    </span>
  );
}

const TrafficUsage = memo(function TrafficUsage({ data }: { data: ProxyTrafficSnapshot }) {
  const { t } = useTranslation();
  const used = t('system.proxy.traffic.used');
  const upload = t('system.proxy.traffic.upload');
  const download = t('system.proxy.traffic.download');
  const up = <ArrowUp aria-hidden='true' className='size-3.5 text-sky-600 dark:text-sky-400' />;
  const down = <ArrowDown aria-hidden='true' className='size-3.5 text-emerald-600 dark:text-emerald-400' />;

  return (
    <>
      <dl data-testid='proxy-traffic-summary' className='bg-muted/40 grid grid-cols-2 items-end gap-3 rounded-xl p-4 @lg:grid-cols-3'>
        <div className='col-span-2 @lg:col-span-1'>
          <dt className='text-muted-foreground text-xs font-medium'>{t('system.proxy.traffic.total')}</dt>
          <dd data-testid='proxy-traffic-total' className='mt-1 text-2xl font-semibold tracking-tight'>
            {byteCount(data.upload + data.download)}
          </dd>
        </div>
        <div>
          <dt className='text-muted-foreground flex items-center gap-1 text-xs font-medium'>
            {up}
            {upload}
          </dt>
          <dd data-testid='proxy-traffic-upload' className='mt-1 text-base font-semibold @lg:text-lg'>
            {byteCount(data.upload)}
          </dd>
        </div>
        <div>
          <dt className='text-muted-foreground flex items-center gap-1 text-xs font-medium'>
            {down}
            {download}
          </dt>
          <dd data-testid='proxy-traffic-download' className='mt-1 text-base font-semibold @lg:text-lg'>
            {byteCount(data.download)}
          </dd>
        </div>
      </dl>

      {data.rows.length === 0 ? (
        <p data-testid='proxy-traffic-empty' className='text-muted-foreground py-4 text-center text-sm'>
          {t('system.proxy.traffic.empty')}
        </p>
      ) : (
        <div className='overflow-hidden rounded-xl border'>
          <table
            data-testid='proxy-traffic-table'
            aria-label={t('system.proxy.traffic.title')}
            className='block w-full table-fixed border-collapse text-sm @xl:table'
          >
            <thead className='bg-muted/40 text-muted-foreground block border-b text-xs @xl:table-header-group'>
              <tr className='grid grid-cols-2 @xl:table-row'>
                <th scope='col' className='px-3 py-2 text-left font-medium @xl:w-2/5'>
                  {t('system.proxy.traffic.channel')}
                </th>
                <th scope='col' aria-sort='descending' className='px-3 py-2 text-right font-medium'>
                  <span className='inline-flex items-center gap-1'>
                    {used}
                    <ArrowDownWideNarrow aria-hidden='true' className='size-3.5' />
                  </span>
                </th>
                <th scope='col' className='hidden px-3 py-2 text-right font-medium @xl:table-cell'>{upload}</th>
                <th scope='col' className='hidden px-3 py-2 text-right font-medium @xl:table-cell'>{download}</th>
              </tr>
            </thead>
            <tbody className='block @xl:table-row-group'>
              {data.rows.map((row) => (
                <tr
                  key={row.channel_id}
                  data-testid='proxy-traffic-row'
                  data-channel-id={row.channel_id}
                  className='hover:bg-muted/30 grid grid-cols-2 gap-y-1 border-b py-2 last:border-b-0 @xl:table-row'
                >
                  <th scope='row' className='px-3 text-left font-medium [overflow-wrap:anywhere] @xl:py-2.5'>
                    {row.name}
                  </th>
                  <td className='px-3 text-right font-semibold'>{byteCount(row.upload_bytes + row.download_bytes)}</td>
                  <td className='text-muted-foreground px-3 text-xs @xl:text-right @xl:text-sm'>
                    <span className='mr-1 inline-flex align-text-bottom @xl:hidden'>
                      {up}
                      <span className='sr-only'>{upload}</span>
                    </span>
                    {byteCount(row.upload_bytes)}
                  </td>
                  <td className='text-muted-foreground px-3 text-right text-xs @xl:text-sm'>
                    <span className='mr-1 inline-flex align-text-bottom @xl:hidden'>
                      {down}
                      <span className='sr-only'>{download}</span>
                    </span>
                    {byteCount(row.download_bytes)}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
});

function OwnerTraffic({ userId }: { userId: string }) {
  const { t, i18n } = useTranslation();
  const { calendar, month, selectMonth, data, problem, refreshing, refresh } = useProxyTraffic(userId);
  const startedAt = calendar?.startedAt;
  const since = useMemo(
    () => startedAt && new Date(startedAt).toLocaleString(i18n.language, {
      timeZone: 'Asia/Shanghai',
      dateStyle: 'medium',
      timeStyle: 'medium',
      hourCycle: 'h23',
    }),
    [startedAt, i18n.language]
  );

  return (
    <section
      data-testid='proxy-traffic-panel'
      aria-labelledby='proxy-traffic-title'
      className='shadow-soft border-border bg-card rounded-2xl border p-4 sm:p-6 @container min-w-0 space-y-4'
    >
      <header className='flex flex-wrap items-center justify-between gap-2'>
        <h2 id='proxy-traffic-title' className='text-xl font-semibold'>{t('system.proxy.traffic.title')}</h2>
        <div className='flex max-w-full items-center gap-2'>
          <select
            data-testid='proxy-traffic-month'
            aria-label={t('system.proxy.traffic.month')}
            className='border-input bg-background text-foreground focus-visible:ring-ring h-9 w-40 min-w-0 rounded-md border px-2 text-sm font-medium focus-visible:ring-2 focus-visible:outline-none disabled:opacity-50 sm:h-8'
            value={calendar ? month : ''}
            disabled={!calendar}
            onChange={(event) => selectMonth(event.currentTarget.value)}
          >
            {calendar ? (
              calendar.months.map((value) => (
                <option key={value} value={value}>
                  {value === calendar.currentMonth ? t('system.proxy.traffic.current', { month: value }) : value}
                </option>
              ))
            ) : (
              <option value=''>{t('system.proxy.traffic.month')}</option>
            )}
          </select>
          <Button
            type='button'
            variant='outline'
            size='sm'
            className='h-9 sm:h-8'
            data-testid='proxy-traffic-refresh'
            aria-label={t('system.proxy.traffic.refresh')}
            disabled={refreshing || problem === 'offline'}
            onClick={refresh}
          >
            <RefreshCw aria-hidden='true' className={cn('size-3.5', refreshing && 'motion-safe:animate-spin')} />
            {t('system.proxy.refresh')}
          </Button>
        </div>
      </header>

      {problem && (
        <div role='alert' data-testid='proxy-traffic-alert' className='text-destructive flex flex-wrap items-center gap-2 text-sm'>
          <span>{t(`system.proxy.traffic.problem.${problem}`)} {data && t('system.proxy.traffic.stale')}</span>
          {problem === 'failed' && (
            <Button type='button' variant='outline' size='sm' data-testid='proxy-traffic-retry' disabled={refreshing} onClick={refresh}>
              {t('common.buttons.retry')}
            </Button>
          )}
        </div>
      )}
      {data?.saveFailed && (
        <p role='alert' data-testid='proxy-traffic-save-warning' className='text-sm text-amber-700 dark:text-amber-400'>
          {t('system.proxy.traffic.saveFailed')}
        </p>
      )}
      {data && <TrafficUsage data={data} />}
      {!data && !problem && (
        <p role='status' className='text-muted-foreground flex min-h-32 items-center justify-center text-sm'>
          {t('common.loading')}
        </p>
      )}
      {since && (
        <footer className='text-muted-foreground space-y-1 text-xs leading-relaxed'>
          <p>
            {t('system.proxy.traffic.since', { time: since })}{' '}
            {month === calendar?.currentMonth && t('system.proxy.traffic.auto', { seconds: TRAFFIC_REFRESH_SECONDS })}
          </p>
          <p>{t('system.proxy.traffic.scope')}</p>
        </footer>
      )}
    </section>
  );
}

export function ProxyTrafficPanel() {
  const { user, isOwner } = usePermissions();
  const auth = useAuthStore((state) => state.auth);
  if (!auth.accessToken || auth.user?.isOwner !== true || !isOwner || !user?.id || auth.user.id !== user.id) return null;
  return <OwnerTraffic key={user.id} userId={user.id} />;
}
