import { memo } from 'react';
import { format } from 'date-fns';
import { useTranslation } from 'react-i18next';
import type { ChannelMonitorHealth } from '@/features/axo-monitor/data/monitor';
import { cn } from '@/lib/utils';
import { formatDuration } from '@/utils/format-duration';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import type { KeepaliveHealthSample } from '../data/keepalive-health';
import { ChannelProbePoint } from '../data/schema';
import { HEALTH_STRIP_LIMIT, healthTicks, probeTone } from '../utils/health-ticks';

interface ChannelHealthCellProps {
  points: ChannelProbePoint[];
  monitor?: ChannelMonitorHealth;
  keepalives?: readonly KeepaliveHealthSample[];
  /** Optional freshness reference for deterministic rendered output. */
  now?: number;
}

export const ChannelHealthCell = memo(({ points, monitor, keepalives, now }: ChannelHealthCellProps) => {
  const { t } = useTranslation();
  const ticks = healthTicks(points, monitor, { keepalives, limit: HEALTH_STRIP_LIMIT, now });

  if (ticks.length === 0) {
    return <span aria-hidden className='h-8' />;
  }

  return (
    <div className='flex items-center gap-0.5'>
      {ticks.map((tick, index) => {
        if (tick.kind === 'keepalive') {
          const sample = tick.keepalive;
          const label = t(sample.ok ? 'channels.columns.keepaliveOK' : 'channels.columns.keepaliveFailed');
          const source = t('channels.columns.keepaliveSource');
          const detail = `${format(new Date(sample.probed_at), 'MM-dd HH:mm:ss')} · ${sample.model} · ${formatDuration(sample.latency_ms)}`;
          return (
            <Tooltip key={`keepalive-${sample.id}`}>
              <TooltipTrigger asChild>
                <div
                  tabIndex={0}
                  role='img'
                  aria-label={`${source}: ${label} · ${detail}`}
                  data-health-source='keepalive'
                  data-keepalive={sample.ok ? 'ok' : 'failed'}
                  className={cn(
                    'h-8 w-1.5 cursor-help rounded-sm',
                    sample.ok ? 'bg-blue-500' : 'bg-red-500'
                  )}
                />
              </TooltipTrigger>
              <TooltipContent>
                <div className='space-y-1 text-xs'>
                  <div>{source}</div>
                  <div>{label}</div>
                  <div>{detail}</div>
                </div>
              </TooltipContent>
            </Tooltip>
          );
        }
        if (tick.kind === 'monitor') {
          const sample = tick.monitor;
          const notApplicable = !sample.ok && sample.not_applicable;
          const label = t(notApplicable ? 'channels.dialogs.test.notApplicable' : sample.ok ? 'channels.columns.monitorOK' : 'channels.columns.monitorFailed');
          return (
            <Tooltip key='monitor'>
              <TooltipTrigger asChild>
                <span
                  tabIndex={0}
                  aria-label={label}
                  data-health-source='monitor'
                  className={cn('mx-0.5 h-8 w-1.5 cursor-help rounded-sm', notApplicable ? 'bg-muted-foreground/40' : sample.ok ? 'bg-green-500' : 'bg-red-500')}
                />
              </TooltipTrigger>
              <TooltipContent>
                <div className='space-y-1 text-xs'>
                  <div>{t('channels.columns.monitorSource')}</div>
                  <div>{label}</div>
                  <div>{sample.model}</div>
                  <div>{format(new Date(sample.probed_at), 'MM-dd HH:mm:ss')} · {formatDuration(sample.latency_ms)}</div>
                </div>
              </TooltipContent>
            </Tooltip>
          );
        }

        const point = tick.point;
        const tone = probeTone(point.successRequestCount, point.totalRequestCount);
        if (tone === 'empty') return <span key={`point-${index}`} aria-hidden className='h-8 w-1.5' />;

        const probeTime = format(new Date(point.timestamp * 1000), 'MM-dd HH:mm');

        return (
          <Tooltip key={`point-${index}`}>
            <TooltipTrigger asChild>
              <div
                data-health-source='probe'
                className={cn(
                  'h-8 w-1.5 cursor-help rounded-sm',
                  tone === 'healthy' && 'bg-green-500',
                  tone === 'warning' && 'bg-yellow-500',
                  tone === 'error' && 'bg-red-500'
                )}
              />
            </TooltipTrigger>
            <TooltipContent>
              <div className='space-y-1 text-xs'>
                <div>{t('channels.columns.probeSource')}</div>
                <div>{t('channels.columns.healthTooltip.probeTime')}: {probeTime}</div>
                <div>{t('channels.columns.healthTooltip.successRate')}: {point.successRequestCount}/{point.totalRequestCount}</div>
                <div>{t('channels.columns.healthTooltip.firstTokenLatency')}: {point.avgTimeToFirstTokenMs != null ? formatDuration(point.avgTimeToFirstTokenMs) : '-'}</div>
                <div>{t('channels.columns.healthTooltip.tokensPerSecond')}: {point.avgTokensPerSecond != null ? point.avgTokensPerSecond.toFixed(1) : '-'}</div>
              </div>
            </TooltipContent>
          </Tooltip>
        );
      })}
    </div>
  );
});

ChannelHealthCell.displayName = 'ChannelHealthCell';
