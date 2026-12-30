import { memo } from 'react';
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

// 空格只占位置，不参与统计；短历史从右侧对齐。
const emptySlots = Array.from({ length: HEALTH_STRIP_LIMIT }, (_, index) => (
  <div key={`empty-${index}`} aria-hidden className='h-8 w-1.5 rounded-sm bg-gray-200 dark:bg-gray-700' />
));

export const ChannelHealthCell = memo(({ points, monitor, keepalives, now }: ChannelHealthCellProps) => {
  const { t } = useTranslation();
  const ticks = healthTicks(points, monitor, { keepalives, now });
  const padding = HEALTH_STRIP_LIMIT - ticks.length;

  return (
    <div className='flex items-center gap-0.5'>
      {emptySlots.map((empty, index) => {
        if (index < padding) return empty;
        const tick = ticks[index - padding];
        if (tick.kind !== 'point') {
          const sample = tick.kind === 'keepalive' ? tick.keepalive : tick.monitor;
          const notApplicable = tick.kind === 'monitor' && !sample.ok && tick.monitor.not_applicable;
          const status = notApplicable ? 'notApplicable' : sample.ok ? 'success' : 'failed';
          const label = t(`channels.columns.healthTooltip.${status}`);
          const successColor = tick.kind === 'keepalive' ? 'bg-blue-500' : 'bg-green-500';
          return (
            <Tooltip key={tick.kind === 'keepalive' ? `keepalive-${tick.keepalive.id}` : 'monitor'}>
              <TooltipTrigger asChild>
                <div
                  tabIndex={0}
                  role='img'
                  aria-label={label}
                  data-health-source={tick.kind}
                  data-keepalive={tick.kind === 'keepalive' ? (sample.ok ? 'ok' : 'failed') : undefined}
                  className={cn('h-8 w-1.5 cursor-help rounded-sm', notApplicable ? 'bg-muted-foreground/40' : sample.ok ? successColor : 'bg-red-500')}
                />
              </TooltipTrigger>
              <TooltipContent>
                <div className='text-xs tabular-nums'>{label} · {formatDuration(sample.latency_ms)}</div>
              </TooltipContent>
            </Tooltip>
          );
        }

        const point = tick.point;
        const tone = probeTone(point.successRequestCount, point.totalRequestCount);
        if (tone === 'empty') return empty;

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
              <dl className='grid grid-cols-[auto_auto] gap-x-4 gap-y-1 text-xs tabular-nums [&>dd]:text-right [&>dd]:font-medium'>
                <dt>{t('channels.columns.healthTooltip.calls')}</dt>
                <dd>{point.totalRequestCount}</dd>
                <dt>{t('channels.columns.healthTooltip.successRate')}</dt>
                <dd>{((point.successRequestCount / point.totalRequestCount) * 100).toFixed(1)}%</dd>
                {point.avgTimeToFirstTokenMs != null && (
                  <>
                    <dt>{t('channels.columns.healthTooltip.firstTokenLatency')}</dt>
                    <dd>{formatDuration(point.avgTimeToFirstTokenMs)}</dd>
                  </>
                )}
                {point.avgTokensPerSecond != null && (
                  <>
                    <dt>{t('channels.columns.healthTooltip.tokensPerSecond')}</dt>
                    <dd>{point.avgTokensPerSecond.toFixed(1)} tok/s</dd>
                  </>
                )}
              </dl>
            </TooltipContent>
          </Tooltip>
        );
      })}
    </div>
  );
});

ChannelHealthCell.displayName = 'ChannelHealthCell';
