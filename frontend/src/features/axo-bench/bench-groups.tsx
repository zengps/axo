import { useMemo, useState } from 'react';
import { History, Loader2, Pencil, Play, SlidersHorizontal, Trash2 } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { cn } from '@/lib/utils';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { DropdownMenu, DropdownMenuCheckboxItem, DropdownMenuContent, DropdownMenuTrigger } from '@/components/ui/dropdown-menu';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Switch } from '@/components/ui/switch';
import { ConfirmDialog } from '@/components/confirm-dialog';
import { TargetPicker } from '@/features/axo-monitor/components/monitor-picker';
import type { Catalog, Target } from '@/features/axo-monitor/data/monitor';
import { useMonitorText } from '@/features/axo-monitor/lib/labels';
import {
  BENCH_INTERVAL_MAX,
  BENCH_INTERVAL_MIN,
  BENCH_INTERVAL_PRESETS,
  benchChannelCanRun,
  benchModels,
  cliNames,
  defaultCli,
  groupNameOverride,
  isValidScheduleInterval,
  keepaliveGroupName,
  storageKey,
  targetKey,
  useBenchChannels,
  useGroupAction,
  type BenchChannel,
  type BenchClients,
  type BenchGroup,
  type GroupInput,
  type Run,
  type Scope,
} from './data';
import { DeleteRunButton } from './delete-run';
import { keepaliveRunTitle, type NormalizedKeepaliveTask } from './keepalive-stats';
import { formatInterval, formatShortTime, ObservedProgress, RunStatus } from './shared';

const defaultDisplay = { quick: true, metrics: true, recent: true, motion: true };
export type BenchDisplay = typeof defaultDisplay;

export function useBenchDisplay(scope: Scope) {
  const { t } = useTranslation();
  const { text } = useMonitorText();
  const storage = `${storageKey(scope)}${scope.keepalive ? ':keepalive' : ''}:display`;
  const [display, setDisplay] = useState(() => {
    try {
      const saved = JSON.parse(localStorage.getItem(storage) ?? '{}');
      return Object.keys(defaultDisplay).reduce(
        (result, key) => {
          if (typeof saved?.[key] === 'boolean') result[key as keyof BenchDisplay] = saved[key];
          return result;
        },
        { ...defaultDisplay }
      );
    } catch {
      return defaultDisplay;
    }
  });
  const options = {
    ...(!scope.keepalive && { quick: text('Quick launch', '单渠道快捷启动') }),
    metrics: text('Run metrics', '运行指标'),
    recent: text('Recent results', '最近记录'),
    motion: text('Status animations', '状态动画'),
  };
  const menu = (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant='outline' size='sm' className='h-8 gap-1.5 text-xs'>
          <SlidersHorizontal />
          {text('Display', '显示设置')}
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align='end'>
        {(Object.keys(options) as (keyof BenchDisplay)[]).map((key) => (
          <DropdownMenuCheckboxItem
            key={key}
            checked={display[key]}
            onSelect={(event) => event.preventDefault()}
            onCheckedChange={(checked) => {
              const next = { ...display, [key]: checked };
              setDisplay(next);
              try {
                localStorage.setItem(storage, JSON.stringify(next));
              } catch {
                toast.error(t('bench.storageError'));
              }
            }}
          >
            {options[key]}
          </DropdownMenuCheckboxItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
  return { display, menu };
}

// The monitor picker uses numeric AXO IDs; the native runner takes GraphQL global IDs.
const localId = (id: string) => Number(id.slice(id.lastIndexOf('/') + 1));
function channelCatalog(channels: BenchChannel[]): Catalog {
  return {
    timezone: '',
    default_question: '',
    default_answer: '',
    channels: channels
      .map((channel) => ({
        id: localId(channel.id),
        name: channel.name,
        type: channel.type,
        enabled: channel.status === 'enabled',
        models: benchModels(channel),
        // Native dispatch pins the channel, never a credential within it.
        credentials: [{ id: '', label: '', enabled: true }],
      }))
      .sort((a, b) => a.name.localeCompare(b.name, undefined, { numeric: true }) || a.id - b.id),
  };
}

function groupInput(group: BenchGroup, enabled: boolean): GroupInput {
  return {
    id: group.id,
    name: group.name,
    enabled,
    interval_minutes: group.interval_minutes,
    targets: group.targets.map(({ channel_id, model, cli }) => ({ channel_id, model, cli })),
  };
}

export function GroupEditor({
  scope,
  group,
  clients,
  onClose,
}: {
  scope: Scope;
  group?: BenchGroup;
  clients: BenchClients;
  onClose: () => void;
}) {
  const { t, i18n } = useTranslation();
  const { text } = useMonitorText();
  const action = useGroupAction(scope);
  const query = useBenchChannels(scope, true);
  const catalog = useMemo(() => channelCatalog(query.data ?? []), [query.data]);
  const channels = useMemo(() => new Map(query.data?.map((ch) => [localId(ch.id), ch])), [query.data]);
  const [name, setName] = useState(() => groupNameOverride(group, scope.keepalive));
  const [minutes, setMinutes] = useState(String(group?.interval_minutes ?? 60));
  const [client, setClient] = useState<Run['cli'] | 'auto' | 'keep'>(group ? 'keep' : 'auto');
  const [targets, setTargets] = useState<Target[]>(
    () =>
      group?.targets.map((row) => ({
        channel_id: localId(row.channel_id),
        model: row.model,
        credential_id: '',
      })) ?? []
  );
  const [error, setError] = useState('');
  const pending = action.isPending;
  const title = scope.keepalive
    ? group
      ? text('Edit keepalive group', '编辑保活组')
      : text('Create keepalive rotation group', '新建保活轮询组')
    : group
      ? text('Edit task', '编辑任务')
      : text('Create task', '创建任务');
  const selection = useMemo(() => {
    const previous =
      client === 'keep' && group ? new Map(group.targets.map((row) => [targetKey(row.channel_id, row.model), row.cli])) : undefined;
    const selected: GroupInput['targets'] = [];
    for (const target of targets) {
      const channel = channels.get(target.channel_id);
      if (!channel || !benchChannelCanRun(channel, target.model)) {
        return { invalid: channel?.name ?? target.model, selected };
      }
      const preferred = defaultCli(channel.type, target.model);
      const auto = clients[preferred] ? preferred : clients.codex ? 'codex' : 'claude';
      const cli = client === 'keep' ? (previous?.get(targetKey(channel.id, target.model)) ?? auto) : client === 'auto' ? auto : client;
      selected.push({ channel_id: channel.id, model: target.model, cli });
    }
    return { selected, invalid: undefined };
  }, [channels, client, clients, group, targets]);
  const suggestedName = scope.keepalive && selection.invalid === undefined ? keepaliveGroupName(selection.selected) : '';

  function save() {
    if (!isValidScheduleInterval(Number(minutes))) return setError(t('bench.schedule.rangeError'));
    if (!targets.length) return setError(text('Select a channel and model.', '请先添加渠道和模型。'));
    const { selected, invalid } = selection;
    if (invalid !== undefined) return setError(`${invalid} · ${t('bench.status.targetUnavailable')}`);
    const groupName = name.trim() || suggestedName;
    if (!groupName) return setError(text('Enter a task name.', '请填写任务名称。'));
    setError('');
    action.mutate(
      { save: { id: group?.id, name: groupName, enabled: group?.enabled ?? false, interval_minutes: Number(minutes), targets: selected } },
      { onSuccess: onClose }
    );
  }
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !pending) onClose();
      }}
    >
      <DialogContent
        className='min-w-0 grid-cols-1 gap-3 p-4 sm:max-w-4xl sm:p-5'
        showCloseButton={!pending}
        onEscapeKeyDown={(event) => {
          if (
            pending ||
            (event.target instanceof Element && event.target.closest('[data-monitor-target-picker-open="true"], [data-dragging="true"]'))
          )
            event.preventDefault();
        }}
      >
        <DialogHeader className='pr-6'>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>
            {group
              ? text('Edits apply to future runs only.', '修改仅影响后续运行。')
              : scope.keepalive
                ? text(
                    'Choose multiple channels and models in one group. Its single schedule switch rotates through the saved order; per-channel schedules are optional.',
                    '把渠道和模型放进同一组后，由组头一个定时开关按顺序轮询。可在选择器里点“全选匹配”，不必逐个开启单渠道定时。'
                  )
                : text('Scheduling is off by default. Saving will not start a client.', '新任务默认关闭调度，保存不会启动客户端。')}
          </DialogDescription>
        </DialogHeader>
        <div className='grid gap-3 sm:grid-cols-[minmax(0,1fr)_minmax(16rem,1.35fr)_12rem]'>
          <div className='space-y-1.5'>
            <Label htmlFor='bench-group-name'>
              {scope.keepalive ? text('Group name (optional)', '保活组名称（选填）') : text('Task name', '任务名称')}
            </Label>
            <Input
              id='bench-group-name'
              autoFocus
              disabled={pending}
              value={name}
              placeholder={scope.keepalive ? suggestedName || text('Use client name', '按客户端自动命名') : undefined}
              onChange={(e) => setName(e.target.value)}
            />
          </div>
          <div className='space-y-1.5'>
            <Label htmlFor='bench-group-minutes'>{t('bench.schedule.interval')}</Label>
            <Input
              id='bench-group-minutes'
              type='number'
              min={BENCH_INTERVAL_MIN}
              max={BENCH_INTERVAL_MAX}
              step={1}
              value={minutes}
              disabled={pending}
              onChange={(e) => setMinutes(e.target.value)}
            />
            <div role='group' aria-label={t('bench.schedule.interval')} className='flex flex-wrap gap-1'>
              {BENCH_INTERVAL_PRESETS.map((preset) => (
                <Button
                  key={preset}
                  type='button'
                  size='sm'
                  variant={Number(minutes) === preset ? 'secondary' : 'outline'}
                  className='h-7 px-2 text-[11px] tabular-nums'
                  disabled={pending}
                  onClick={() => setMinutes(String(preset))}
                >
                  {formatInterval(preset, i18n.language)}
                </Button>
              ))}
            </div>
          </div>
          <div className='space-y-1.5'>
            <Label htmlFor='bench-group-client'>{t('bench.cli')}</Label>
            <Select value={client} onValueChange={(v: typeof client) => setClient(v)} disabled={pending}>
              <SelectTrigger id='bench-group-client' className='w-full'>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {group && <SelectItem value='keep'>{text('Keep existing clients', '保留原设置，新增自动')}</SelectItem>}
                <SelectItem value='auto'>{text('Match model', '按模型自动选择')}</SelectItem>
                {(['codex', 'claude'] as const).map((id) => (
                  <SelectItem key={id} value={id} disabled={!clients[id]}>
                    {cliNames[id]}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        </div>
        {query.isLoading ? (
          <p role='status'>{t('common.loading')}</p>
        ) : (
          query.data && (
            <TargetPicker
              bench
              defaultOpen={scope.keepalive && !group}
              catalog={catalog}
              disabled={pending}
              targets={targets}
              onChange={setTargets}
            />
          )
        )}
        <DialogFooter className='bg-background sticky -bottom-4 -mb-4 items-center border-t pt-3 pb-4 sm:-bottom-5 sm:-mb-5 sm:pb-5'>
          {(error || query.error || action.error) && (
            <p role='alert' className='text-destructive mr-auto text-sm wrap-anywhere'>
              {error || query.error?.message || action.error?.message}
            </p>
          )}
          <Button variant='outline' disabled={pending} onClick={onClose}>
            {t('common.actions.cancel')}
          </Button>
          <Button disabled={!query.data || pending} onClick={save}>
            {pending && <Loader2 className='motion-safe:animate-spin' />}
            {scope.keepalive ? text('Save group', '保存保活组') : text('Save task', '保存任务')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export function GroupBar({
  group,
  scope,
  running,
  disabled,
  canSchedule,
  canRunNext,
  onEdit,
  onHistory,
}: {
  group: BenchGroup;
  scope: Scope;
  running: boolean;
  disabled: boolean;
  canSchedule: boolean;
  canRunNext: boolean;
  onEdit: () => void;
  onHistory: () => void;
}) {
  const { t, i18n } = useTranslation();
  const { text } = useMonitorText();
  const [deleting, setDeleting] = useState(false);
  const action = useGroupAction(scope);
  const busy = action.isPending || disabled;
  const onError = (error: Error) => toast.error(error.message);
  return (
    <header className={cn('flex flex-wrap items-center justify-between gap-3 border-b px-4 py-4 sm:px-5', running && 'bg-sky-500/10')}>
      <div className='flex min-w-0 flex-wrap items-center gap-2'>
        <h2 className='mr-2 text-lg leading-snug font-bold tracking-tight wrap-anywhere sm:text-xl'>{group.name}</h2>
        {running && (
          <Badge className='bg-sky-600 text-white'>
            <Loader2 className='size-3 motion-safe:animate-spin' />
            {t('bench.status.running')}
          </Badge>
        )}
        <Badge variant='secondary' className='gap-1.5 font-normal'>
          <span className={cn('size-1.5 rounded-full', group.enabled ? 'bg-emerald-500' : 'bg-muted-foreground/50')} />
          {group.enabled
            ? t('bench.schedule.badge', { interval: formatInterval(group.interval_minutes, i18n.language) })
            : text('Schedule off', '调度关闭')}
        </Badge>
        <span className='text-muted-foreground text-xs'>
          {group.enabled && group.next_at
            ? t('bench.schedule.next', { time: formatShortTime(group.next_at, i18n.language) })
            : text(`${group.targets.length} targets`, `${group.targets.length} 个目标`)}
        </span>
      </div>
      <div className='flex flex-wrap items-center gap-1.5'>
        <label
          className='mr-1 flex items-center gap-1.5 text-xs'
          title={!canSchedule && !group.enabled ? t('bench.status.targetUnavailable') : undefined}
        >
          {text('Schedule', '调度')}
          <Switch
            checked={group.enabled}
            data-testid={`bench-group-schedule-${group.id}`}
            aria-label={text(`Enable schedule for ${group.name}`, `启用 ${group.name} 的定时`)}
            disabled={busy || (!canSchedule && !group.enabled)}
            onCheckedChange={(enabled) => action.mutate({ save: groupInput(group, enabled) }, { onError })}
          />
        </label>
        <Button size='sm' variant='outline' disabled={busy} onClick={onEdit}>
          <Pencil />
          {text('Edit', '编辑')}
        </Button>
        <Button size='sm' variant='ghost' onClick={onHistory}>
          <History />
          {text('History', '历史')}
        </Button>
        <Button size='sm' variant='ghost' disabled={busy} onClick={() => setDeleting(true)}>
          <Trash2 />
          {t('common.actions.delete')}
        </Button>
        <Button
          size='sm'
          disabled={busy || running || !canRunNext}
          onClick={() =>
            action.mutate(
              { next: group.id },
              {
                onSuccess: (result) => {
                  if (result)
                    toast.success(
                      t(scope.keepalive ? 'bench.reading.started' : 'bench.launchStarted', {
                        cli: cliNames[result.cli],
                        model: result.model,
                      })
                    );
                },
                onError,
              }
            )
          }
        >
          <Play />
          {text('Run next', '运行下个')}
        </Button>
      </div>
      {group.error && (
        <p role='alert' className='text-destructive basis-full text-xs wrap-anywhere'>
          {group.error}
        </p>
      )}
      {deleting && (
        <ConfirmDialog
          open
          destructive
          isLoading={action.isPending}
          onOpenChange={setDeleting}
          title={
            scope.keepalive
              ? text(`Delete ${group.name}?`, `删除保活组「${group.name}」？`)
              : text(`Delete ${group.name}?`, `删除任务「${group.name}」？`)
          }
          desc={
            scope.keepalive
              ? text(
                  'Only this rotation is removed. Tasks, history and individual schedules are kept.',
                  '只移除这组轮转，保留任务库、历史记录和单渠道定时。'
                )
              : text(
                  'Stops this rotation only. History, works and channel settings are kept.',
                  '只移除这组轮转计划，保留历史记录、作品和渠道配置。'
                )
          }
          cancelBtnText={t('common.actions.cancel')}
          confirmText={t('common.actions.delete')}
          handleConfirm={() => action.mutate({ remove: group.id }, { onError })}
        />
      )}
    </header>
  );
}

export function BenchHistory({
  title,
  runs,
  onClose,
  onDelete,
  keepalive = false,
  keepaliveTasks = [],
}: {
  title: string;
  runs: Run[];
  onClose: () => void;
  onDelete: (run: Run) => void;
  keepalive?: boolean;
  keepaliveTasks?: NormalizedKeepaliveTask[];
}) {
  const { i18n } = useTranslation();
  const { text } = useMonitorText();
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
    >
      <DialogContent className='min-w-0 grid-cols-1 sm:max-w-3xl'>
        <DialogHeader>
          <DialogTitle className='pr-5 wrap-anywhere'>{title}</DialogTitle>
          <DialogDescription>
            {text('Recent runs by channel and model, including manual runs.', '按渠道和模型显示近期记录，含手动运行。')}
          </DialogDescription>
        </DialogHeader>
        {runs.length === 0 ? (
          <p className='text-muted-foreground py-6 text-center text-sm'>{text('No runs yet', '暂无运行记录')}</p>
        ) : (
          <ul className='divide-y'>
            {runs.map((run) => (
              <li key={run.id} className='space-y-1 py-2 text-xs wrap-anywhere'>
                <div className='flex flex-wrap items-center gap-2'>
                  <strong className='text-sm'>{run.channel}</strong>
                  <code>{run.model}</code>
                  {keepalive && run.task_category && <Badge variant='outline'>{run.task_category}</Badge>}
                  <RunStatus status={run.status} artifact={run.artifact} showSavedWork={false} />
                  <time className='text-muted-foreground ml-auto'>{formatShortTime(run.created_at, i18n.language)}</time>
                  <DeleteRunButton run={run} onDelete={onDelete} />
                </div>
                <div className='text-muted-foreground flex flex-wrap items-center gap-x-3 gap-y-1'>
                  {keepalive ? keepaliveRunTitle(run, keepaliveTasks) : run.question}
                  <ObservedProgress run={run} />
                </div>
                {run.error && <p className='text-destructive'>{run.error}</p>}
              </li>
            ))}
          </ul>
        )}
      </DialogContent>
    </Dialog>
  );
}
