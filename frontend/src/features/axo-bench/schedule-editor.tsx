import { useState } from 'react';
import { Clock, Loader2, Square, X } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import {
  BENCH_INTERVAL_MAX,
  BENCH_INTERVAL_MIN,
  BENCH_INTERVAL_PRESETS,
  cliNames,
  isValidScheduleInterval,
  type BenchClients,
  type Run,
} from './data';
import { formatInterval } from './shared';

export function ScheduleIntervalEditor({
  initialInterval = 60,
  initialCli,
  clients,
  isPending,
  stopPending = false,
  disabled = false,
  submitLabel,
  activeSummary,
  error,
  onSave,
  onStop,
  onCancel,
}: {
  initialInterval?: number;
  initialCli?: Run['cli'];
  clients?: BenchClients;
  isPending: boolean;
  stopPending?: boolean;
  disabled?: boolean;
  submitLabel: string;
  activeSummary?: string;
  error?: string;
  onSave: (intervalMinutes: number, cli?: Run['cli']) => void;
  onStop?: () => void;
  onCancel?: () => void;
}) {
  const { t, i18n } = useTranslation();
  const [raw, setRaw] = useState(String(initialInterval));
  const [cli, setCli] = useState<Run['cli'] | undefined>(initialCli);
  const parsed = Number(raw);
  const valid = raw.trim() !== '' && isValidScheduleInterval(parsed);
  const cliBlocked = Boolean(cli && clients && !clients[cli]);

  return (
    <div data-bench-schedule-panel='true' className='bg-muted/35 mt-2 space-y-3 rounded-xl border px-3 py-3 text-xs sm:px-4'>
      <div className='flex flex-wrap items-center justify-between gap-2'>
        <span className='text-muted-foreground inline-flex items-center gap-1.5 font-semibold'>
          <Clock className='size-4' aria-hidden />
          {t('bench.schedule.toggle')}
        </span>
        {activeSummary && <span className='text-emerald-700 dark:text-emerald-300'>{activeSummary}</span>}
        {onCancel && (
          <Button type='button' size='icon-sm' variant='ghost' className='size-8' aria-label={t('common.close')} onClick={onCancel}>
            <X className='size-4' />
          </Button>
        )}
      </div>
      <div className='flex min-w-0 flex-wrap items-end gap-2.5'>
        <label className='text-muted-foreground flex items-center gap-2 font-medium'>
          <span>{t('bench.schedule.interval')}</span>
          <Input
            type='number'
            min={BENCH_INTERVAL_MIN}
            max={BENCH_INTERVAL_MAX}
            step={1}
            value={raw}
            aria-label={t('bench.schedule.interval')}
            data-testid='bench-schedule-interval'
            disabled={disabled || isPending}
            onChange={(e) => setRaw(e.target.value)}
            className='bg-background h-9 w-24 px-2.5 font-mono text-sm tabular-nums'
          />
        </label>
        <div className='flex min-w-0 flex-wrap items-center gap-1.5' role='group' aria-label={t('bench.schedule.interval')}>
          {BENCH_INTERVAL_PRESETS.map((preset) => (
            <Button
              key={preset}
              type='button'
              size='sm'
              variant={parsed === preset ? 'secondary' : 'outline'}
              className={cn('h-8 px-3 text-xs tabular-nums', parsed === preset && 'font-semibold')}
              disabled={disabled || isPending}
              onClick={() => setRaw(String(preset))}
            >
              {formatInterval(preset, i18n.language)}
            </Button>
          ))}
        </div>
        {cli && clients && (
          <Select value={cli} onValueChange={(value: Run['cli']) => setCli(value)} disabled={disabled || isPending}>
            <SelectTrigger aria-label={t('bench.cli')} className='bg-background h-9 w-36 text-sm'>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {(Object.entries(cliNames) as [Run['cli'], string][]).map(([id, label]) => (
                <SelectItem key={id} value={id} disabled={!clients[id]}>
                  {label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
      </div>
      <div className='text-muted-foreground flex flex-wrap items-center justify-between gap-2 border-t pt-2.5 text-[11px]'>
        <span>{t('bench.schedule.hint')}</span>
        <div className='flex flex-wrap items-center gap-2'>
          {onStop && (
            <Button
              type='button'
              size='sm'
              variant='outline'
              className='text-destructive hover:text-destructive h-8 gap-1.5 px-3 text-xs'
              disabled={stopPending || isPending}
              onClick={onStop}
            >
              {stopPending ? <Loader2 className='size-3 motion-safe:animate-spin' /> : <Square className='size-3' />}
              {t('bench.schedule.stop')}
            </Button>
          )}
          <Button
            type='button'
            size='sm'
            className='h-8 gap-1.5 px-3 text-xs'
            data-testid='bench-schedule-save'
            disabled={disabled || isPending || !valid || cliBlocked}
            onClick={() => {
              if (!valid || cliBlocked) return;
              onSave(parsed, cli);
            }}
          >
            {isPending ? <Loader2 className='size-3 motion-safe:animate-spin' /> : <Clock className='size-3' />}
            {submitLabel}
          </Button>
        </div>
      </div>
      {!valid && (
        <p role='alert' className='text-destructive text-[11px]'>
          {t('bench.schedule.rangeError')}
        </p>
      )}
      {error && (
        <p role='alert' className='text-destructive text-[11px] break-words'>
          {error}
        </p>
      )}
    </div>
  );
}
