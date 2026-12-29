import { memo } from 'react';
import { useTranslation } from 'react-i18next';
import { IconClock, IconPlayerPlay } from '@tabler/icons-react';
import { cn } from '@/lib/utils';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { ChannelLimiterStats } from '../data/schema';
import type { SnapshotStatus } from '../hooks/use-snapshot-status';

interface ChannelLimiterCellProps {
  stats: ChannelLimiterStats | null | undefined;
  snapshotStatus?: SnapshotStatus;
}

/**
 * ChannelLimiterCell renders the live per-channel concurrency limiter state.
 * Historical probe bars are rendered by ChannelHealthCell and are deliberately
 * kept separate: this badge only describes the live limiter snapshot.
 *
 * Returns null when a no-limit channel has no active attempt. An active
 * no-limit snapshot is rendered as a live calling badge without capacity text.
 */
export const ChannelLimiterCell = memo(({ stats, snapshotStatus = 'loading' }: ChannelLimiterCellProps) => {
  const { t } = useTranslation();
  if (['loading', 'unavailable', 'denied', 'previous'].includes(snapshotStatus)) {
    return <span className='text-center text-[10px] text-muted-foreground'>{t(`channels.snapshot.${snapshotStatus}`)}</span>;
  }

  if (!stats || (stats.capacity <= 0 && stats.inFlight <= 0)) {
    return null;
  }

  const { inFlight, waiting, capacity, queueSize } = stats;
  const isFull = capacity > 0 && inFlight >= capacity;
  const queueIsFull = queueSize > 0 && waiting >= queueSize;
  const hasWaiting = capacity > 0 && waiting > 0;
  const status = isFull ? 'full' : inFlight > 0 ? 'active' : 'idle';
  const statusText = capacity > 0
    ? t(`channels.columns.limiterStatus.${status}`, { inFlight, capacity })
    : t('channels.columns.limiterStatus.activeUnlimited', { inFlight });
  const queueText = queueSize > 0
    ? t('channels.columns.limiterStatus.queued', { waiting, queueSize })
    : t('channels.columns.limiterStatus.queuedUnbounded', { waiting });

  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <div
          className='flex max-w-full min-w-0 flex-wrap items-center justify-center gap-1 focus-visible:outline-hidden focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-1'
          data-testid='channel-limiter'
          data-status={status}
          data-queue-state={hasWaiting ? (queueIsFull ? 'full' : 'queued') : 'empty'}
          tabIndex={0}
          role='group'
          aria-label={`${hasWaiting ? `${statusText}; ${queueText}` : statusText}; ${t(`channels.snapshot.${snapshotStatus}`)}`}
        >
          <span
            className={cn(
              'inline-flex max-w-full items-center gap-0.5 rounded border px-1 py-0.5 text-[10px] leading-none font-medium tabular-nums whitespace-nowrap',
              status === 'full' && 'border-red-500/70 bg-red-500/10 text-red-700 dark:border-red-400/70 dark:text-red-300',
              status === 'active' && 'border-sky-500/70 bg-sky-500/10 text-sky-700 dark:border-sky-400/70 dark:text-sky-300',
              status === 'idle' && 'border-muted-foreground/30 bg-muted/40 text-muted-foreground'
            )}
            data-testid='channel-limiter-status'
            data-state={status}
          >
            {inFlight > 0 ? <IconPlayerPlay className='h-3 w-3 shrink-0' aria-hidden /> : null}
            <span>{statusText}</span>
          </span>
          {hasWaiting && (
            <span
              className={cn(
                'inline-flex max-w-full items-center gap-0.5 rounded border px-1 py-0.5 text-[10px] leading-none font-medium tabular-nums whitespace-nowrap',
                queueIsFull
                  ? 'border-red-500/70 bg-red-500/10 text-red-700 dark:border-red-400/70 dark:text-red-300'
                  : 'border-amber-500/70 bg-amber-500/10 text-amber-700 dark:border-amber-400/70 dark:text-amber-300'
              )}
              data-testid='channel-limiter-queue'
              data-state={queueIsFull ? 'full' : 'queued'}
            >
              <IconClock className='h-3 w-3 shrink-0' aria-hidden />
              <span>{queueText}</span>
            </span>
          )}
          {snapshotStatus !== 'fresh' && <span className='text-center text-[10px] text-amber-700 dark:text-amber-300'>
            {t(`channels.snapshot.${snapshotStatus}`)}
          </span>}
        </div>
      </TooltipTrigger>
      <TooltipContent>
        <div className='space-y-1 text-xs'>
          <div>{t('channels.columns.limiterTooltip.status')}: {statusText}</div>
          <div>{t(`channels.snapshot.${snapshotStatus}`)}</div>
          {capacity > 0 && (
            <div>
              {t('channels.columns.limiterTooltip.inFlight')}: {inFlight}/{capacity}
            </div>
          )}
          {capacity > 0 && (queueSize > 0 ? (
            <div>
              {t('channels.columns.limiterTooltip.waiting')}: {waiting}/{queueSize}
            </div>
          ) : (
            <div className='text-muted-foreground'>
              {t('channels.columns.limiterTooltip.noQueue')}
            </div>
          ))}
        </div>
      </TooltipContent>
    </Tooltip>
  );
});

ChannelLimiterCell.displayName = 'ChannelLimiterCell';
