import { useMemo, useState } from 'react';
import { Clock, Loader2, Play, ShieldCheck } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { cn } from '@/lib/utils';
import { Button } from '@/components/ui/button';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { AutoCompleteSelect } from '@/components/auto-complete-select';
import {
  benchChannelCanRun,
  benchChannelOptions,
  benchModels,
  cliNames,
  defaultCli,
  useBenchChannels,
  useDeleteSchedule,
  useLaunchBench,
  useSaveSchedule,
  type BenchClients,
  type Run,
  type Schedule,
  type Scope,
} from './data';
import { ScheduleIntervalEditor } from './schedule-editor';
import { formatInterval, formatShortTime } from './shared';

export function BenchControls({
  scope,
  initialRun,
  active,
  clients,
  schedules = [],
  scheduleUnavailable = false,
}: {
  scope: Scope;
  initialRun?: Run;
  active: boolean;
  clients: BenchClients;
  schedules?: Schedule[];
  scheduleUnavailable?: boolean;
}) {
  const { t, i18n } = useTranslation();
  const channels = useBenchChannels(scope, active);
  const launch = useLaunchBench(scope);
  const saveSchedule = useSaveSchedule(scope);
  const deleteSchedule = useDeleteSchedule(scope);
  const [channelId, setChannelId] = useState(initialRun?.channel_id ?? '');
  const [model, setModel] = useState(initialRun?.model ?? '');
  const pickCli = (preferred: Run['cli']): Run['cli'] => (clients[preferred] ? preferred : clients.codex ? 'codex' : 'claude');
  const [cli, setCli] = useState<Run['cli']>(() => pickCli(initialRun?.cli ?? 'codex'));
  const [scheduleOpen, setScheduleOpen] = useState(false);

  const items = useMemo(() => benchChannelOptions(channels.data ?? []), [channels.data]);
  const channel = channels.data?.find((item) => item.id === channelId);
  const models = useMemo(() => (channel ? benchModels(channel) : []), [channel]);
  const trimmedModel = model.trim();
  const targetAvailable = benchChannelCanRun(channel, trimmedModel);
  const canSchedule = targetAvailable;
  const existingSchedule =
    channel && trimmedModel
      ? (schedules.find((item) => item.channel_id === channel.id && item.model === trimmedModel && item.cli === cli) ??
        schedules.find((item) => item.channel_id === channel.id && item.model === trimmedModel))
      : undefined;

  function chooseChannel(id: string) {
    const next = channels.data?.find((item) => item.id === id);
    if (!next) return;
    const nextModel = benchModels(next)[0] ?? '';
    setChannelId(next.id);
    setModel(nextModel);
    setCli(pickCli(defaultCli(next.type, nextModel)));
  }

  function start() {
    if (!channel || !targetAvailable) return toast.error(t('bench.status.targetUnavailable'));
    if (!clients[cli]) return toast.error(t('bench.cliUnavailable', { cli: cliNames[cli] }));
    launch.mutate(
      { channel_id: channel.id, model: trimmedModel, cli },
      {
        onSuccess: () => toast.success(t('bench.launchStarted', { cli: cliNames[cli], model: trimmedModel })),
        onError: (error) => toast.error(error.message),
      }
    );
  }

  function saveOptInSchedule(intervalMinutes: number) {
    if (!channel || !canSchedule) return toast.error(t('bench.status.targetUnavailable'));
    if (!clients[cli]) return toast.error(t('bench.cliUnavailable', { cli: cliNames[cli] }));
    saveSchedule.mutate(
      { channel_id: channel.id, model: trimmedModel, cli, interval_minutes: intervalMinutes },
      {
        onSuccess: (saved) => {
          toast.success(
            t('bench.schedule.saved', {
              channel: saved.channel,
              model: saved.model,
              interval: formatInterval(saved.interval_minutes, i18n.language),
            })
          );
        },
        onError: (error) => toast.error(error.message),
      }
    );
  }

  function stopExistingSchedule() {
    if (!existingSchedule) return;
    deleteSchedule.mutate(existingSchedule.id, {
      onSuccess: () => toast.success(t('bench.schedule.stopped')),
      onError: (error) => toast.error(error.message),
    });
  }

  const activeSummary = existingSchedule
    ? t('bench.schedule.activeNote', {
        interval: formatInterval(existingSchedule.interval_minutes, i18n.language),
        time: formatShortTime(existingSchedule.next_at, i18n.language),
      })
    : undefined;

  return (
    <section aria-label={t('bench.desk')} className='bg-card rounded-xl border p-3 text-sm shadow-2xs'>
      <div className='flex flex-wrap items-center gap-2 2xl:flex-nowrap'>
        <div className='min-w-[11rem] flex-[1.3_1_12rem]'>
          <AutoCompleteSelect
            inputClassName='h-9 text-sm'
            items={items}
            isLoading={channels.isLoading}
            selectedValue={channelId}
            placeholder={t('bench.selectChannel')}
            emptyMessage={t('bench.noChannel')}
            onSelectedValueChange={chooseChannel}
          />
        </div>
        <div className='min-w-[10rem] flex-[1_1_10rem]'>
          <Select
            value={channelId && channels.isSuccess && channel && !targetAvailable ? '' : model || undefined}
            disabled={!models.length}
            onValueChange={setModel}
          >
            <SelectTrigger aria-label={t('bench.model')} className='h-9 w-full font-mono text-xs sm:text-sm'>
              <SelectValue placeholder={t('bench.model')} />
            </SelectTrigger>
            <SelectContent>
              {models.map((name) => (
                <SelectItem key={name} value={name}>
                  {name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <Select value={cli} onValueChange={(value: Run['cli']) => setCli(value)}>
          <SelectTrigger id='bench-cli' aria-label={t('bench.cli')} className='h-9 w-36 shrink-0 text-xs sm:text-sm'>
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
        <Button
          type='button'
          size='sm'
          data-testid='bench-launch'
          className='h-9 shrink-0 gap-1.5 px-4 text-sm'
          disabled={launch.isPending || !targetAvailable || !clients[cli]}
          title={channel && !targetAvailable ? t('bench.status.targetUnavailable') : undefined}
          onClick={start}
        >
          {launch.isPending ? <Loader2 className='size-3.5 motion-safe:animate-spin' /> : <Play className='size-3.5' />}
          {t('bench.launch')}
        </Button>
        <Button
          type='button'
          size='sm'
          variant={scheduleOpen ? 'secondary' : 'outline'}
          data-testid='bench-schedule-toggle'
          aria-expanded={scheduleOpen}
          disabled={scheduleUnavailable || (!!channelId && !canSchedule && !existingSchedule && !scheduleOpen)}
          title={
            scheduleUnavailable
              ? t('bench.schedule.disabledTitle')
              : channelId && !canSchedule
                ? t('bench.status.targetUnavailable')
                : undefined
          }
          className={cn(
            'h-9 shrink-0 gap-1.5 px-3 text-sm',
            existingSchedule && 'border-emerald-500/45 text-emerald-700 dark:text-emerald-300'
          )}
          onClick={() => setScheduleOpen((open) => !open)}
        >
          <Clock className='size-3.5' />
          {t('bench.schedule.toggle')}
        </Button>
        <Tooltip>
          <TooltipTrigger asChild>
            <Button
              type='button'
              size='icon-sm'
              variant='ghost'
              className='text-muted-foreground size-8 shrink-0'
              aria-label={t('bench.nativeHint')}
            >
              <ShieldCheck className='size-4' />
            </Button>
          </TooltipTrigger>
          <TooltipContent side='bottom' align='end' className='max-w-xs text-xs'>
            {t('bench.nativeHint')}
          </TooltipContent>
        </Tooltip>
      </div>
      {channelId && channels.isSuccess && !targetAvailable && (
        <p role='alert' className='text-destructive mt-2 text-xs'>
          {t(channel && !models.length ? 'bench.noModel' : 'bench.status.targetUnavailable')}
        </p>
      )}
      {scheduleOpen && !scheduleUnavailable && (
        <ScheduleIntervalEditor
          key={`${channelId}:${trimmedModel}:${existingSchedule?.id ?? 'new'}:${existingSchedule?.interval_minutes ?? ''}`}
          initialInterval={existingSchedule?.interval_minutes ?? 60}
          isPending={saveSchedule.isPending}
          stopPending={deleteSchedule.isPending}
          disabled={!canSchedule || !clients[cli]}
          submitLabel={t(existingSchedule ? 'bench.schedule.update' : 'bench.schedule.enable')}
          activeSummary={activeSummary}
          error={saveSchedule.error?.message ?? deleteSchedule.error?.message}
          onSave={saveOptInSchedule}
          onStop={existingSchedule ? stopExistingSchedule : undefined}
          onCancel={() => setScheduleOpen(false)}
        />
      )}
      {channels.error && (
        <p role='alert' className='text-destructive mt-1.5 text-xs break-words'>
          {channels.error.message}{' '}
          <Button size='sm' variant='link' className='h-auto p-0 text-xs' onClick={() => void channels.refetch()}>
            {t('common.refresh')}
          </Button>
        </p>
      )}
      {launch.error && (
        <p role='alert' className='text-destructive mt-1.5 text-xs break-words'>
          {launch.error.message}
        </p>
      )}
    </section>
  );
}
