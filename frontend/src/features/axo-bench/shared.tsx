import { useCallback, useEffect, useSyncExternalStore } from 'react';
import { Loader2, Star } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { cn } from '@/lib/utils';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import {
  BENCH_SCORE_MAX,
  migrateBenchScore,
  progressCounts,
  readBenchScore,
  subscribeBenchScore,
  writeBenchScore,
  type Run,
  type RunPhase,
  type Scope,
} from './data';

export function RunStatus({ status, artifact, showSavedWork = true }: Pick<Run, 'status' | 'artifact'> & { showSavedWork?: boolean }) {
  const { t } = useTranslation();
  return (
    <Badge
      variant='outline'
      className={cn(
        'px-1.5 py-0 text-xs leading-5 font-medium',
        status === 'running' && 'border-sky-500/30 bg-sky-500/10 text-sky-700 dark:text-sky-300',
        status === 'completed' && 'border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300',
        status === 'failed' && 'text-destructive border-destructive/30 bg-destructive/10',
        status === 'stopped' && 'text-muted-foreground'
      )}
    >
      {t(`bench.status.${status}`)}
      {showSavedWork && status === 'failed' && artifact && ` · ${t('bench.savedWork')}`}
    </Badge>
  );
}

export function PhaseBadge({ phase }: { phase: RunPhase }) {
  const { t } = useTranslation();
  return (
    <Badge
      variant='outline'
      data-bench-phase={phase}
      className='border-sky-500/35 bg-sky-500/12 px-1.5 py-0 text-xs leading-5 font-medium text-sky-700 dark:text-sky-300'
    >
      <Loader2 className='size-3 motion-safe:animate-spin' aria-hidden />
      {t(`bench.phase.${phase}`)}
    </Badge>
  );
}

export function AccountIdBadge({ id, className }: { id: string; className?: string }) {
  const { t } = useTranslation();
  const label = id.slice(id.lastIndexOf('/') + 1);
  return (
    <span
      data-bench-account-id={id}
      title={t('bench.accountId', { id: label })}
      className={cn(
        'bg-muted text-muted-foreground inline-flex shrink-0 items-center rounded px-1.5 py-0.5 font-mono text-[11px] leading-4',
        className
      )}
    >
      {label}
    </span>
  );
}

export function ObservedProgress({ run, className, card = false }: { run: Run; className?: string; card?: boolean }) {
  const { t } = useTranslation();
  return (
    <span
      data-bench-observed-progress='true'
      title={t('bench.progress.hint')}
      className={cn(
        'tabular-nums',
        card
          ? 'bg-muted/55 grid grid-cols-3 divide-x rounded-lg py-2 text-[13px] leading-5'
          : 'inline-flex max-w-full flex-wrap items-baseline gap-x-4 gap-y-1 text-sm leading-6',
        className
      )}
    >
      {Object.entries(progressCounts(run)).map(([key, count]) => (
        <span
          key={key}
          className={
            card
              ? 'flex min-w-0 flex-col items-center justify-center gap-x-1.5 @min-[19rem]:flex-row @min-[19rem]:items-baseline'
              : 'inline-flex items-baseline gap-1 whitespace-nowrap'
          }
        >
          <span className='text-muted-foreground font-normal'>{t(`bench.progress.${key}`)}</span>{' '}
          <span data-bench-metric={key} className={cn('text-foreground text-[15px] font-semibold', !card && 'min-w-[3ch] text-right')}>
            {count ?? '—'}
          </span>
        </span>
      ))}
    </span>
  );
}

export function formatInterval(minutes: number, language: string): string {
  const zh = language.toLowerCase().startsWith('zh');
  if (minutes >= 1440 && minutes % 1440 === 0) {
    const days = minutes / 1440;
    return zh ? `${days} 天` : `${days}d`;
  }
  if (minutes >= 60 && minutes % 60 === 0) {
    const hours = minutes / 60;
    return zh ? `${hours} 小时` : `${hours}h`;
  }
  return zh ? `${minutes} 分钟` : `${minutes}m`;
}

export function formatShortTime(iso: string | undefined, language: string): string {
  if (!iso) return '—';
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) return '—';
  return new Date(parsed).toLocaleString(language, {
    month: 'numeric',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  });
}

const SCORE_GROUPS = [
  [1, 2, 3, 4, 5],
  [6, 7, 8, 9, 10],
] as const;

export function Score({ scope, id, compact = false, className }: { scope: Scope; id: string; compact?: boolean; className?: string }) {
  const { t } = useTranslation();
  const { userId, projectId } = scope;
  const subscribe = useCallback((notify: () => void) => subscribeBenchScore({ userId, projectId }, id, notify), [userId, projectId, id]);
  const getSnapshot = useCallback(() => readBenchScore({ userId, projectId }, id), [userId, projectId, id]);
  const score = useSyncExternalStore(subscribe, getSnapshot, () => 0);

  useEffect(() => {
    migrateBenchScore({ userId, projectId }, id);
  }, [userId, projectId, id, score]);

  function rate(value: number) {
    try {
      writeBenchScore({ userId, projectId }, id, value === score ? 0 : value);
    } catch {
      toast.error(t('bench.storageError'));
    }
  }

  return (
    <div
      role='group'
      aria-label={t('bench.score')}
      data-bench-score={score}
      className={cn('flex max-w-full min-w-0 flex-wrap items-center gap-y-0.5', className)}
    >
      {!compact && <span className='text-muted-foreground mr-1 shrink-0 text-xs sm:mr-1.5'>{t('bench.score')}</span>}
      <div className='flex max-w-full min-w-0 flex-wrap items-center gap-x-0.5 gap-y-0.5 sm:gap-x-1'>
        {SCORE_GROUPS.map((group) => (
          <span key={group[0]} className='inline-flex shrink-0 items-center'>
            {group.map((value) => {
              const label = t('bench.points', { value, max: BENCH_SCORE_MAX });
              return (
                <Button
                  key={value}
                  type='button'
                  size='icon-sm'
                  variant='ghost'
                  className={
                    compact
                      ? 'group/star h-7 w-4 rounded-sm p-0 @min-[18rem]:w-[18px] @min-[21rem]:w-5'
                      : 'group/star h-6 w-[18px] rounded-sm p-0 sm:h-7 sm:w-6'
                  }
                  onClick={() => rate(value)}
                  aria-pressed={score === value}
                  aria-label={label}
                  title={label}
                >
                  <Star
                    className={cn(
                      'size-3 sm:size-3.5',
                      value <= score ? 'fill-amber-400 text-amber-500' : 'text-muted-foreground/70 group-hover/star:text-amber-500/90'
                    )}
                  />
                </Button>
              );
            })}
          </span>
        ))}
      </div>
      {score > 0 && (
        <span
          data-bench-score-value={score}
          className={cn('text-muted-foreground shrink-0 font-medium tabular-nums', compact ? 'ml-1 text-[11px]' : 'ml-1 text-xs sm:ml-1.5')}
        >
          {score}/{BENCH_SCORE_MAX}
        </span>
      )}
    </div>
  );
}
