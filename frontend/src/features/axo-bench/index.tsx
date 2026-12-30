import { useMemo, useState } from 'react';
import { Link } from '@tanstack/react-router';
import { AlertCircle, Clock, ExternalLink, FlaskConical, ArrowRight, History, Plus, Trophy, Loader2, Play, Search } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { useSelectedProjectId } from '@/stores/projectStore';
import { cn } from '@/lib/utils';
import { usePermissions } from '@/hooks/usePermissions';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardContent } from '@/components/ui/card';
import { Input } from '@/components/ui/input';
import { Switch } from '@/components/ui/switch';
import { Main } from '@/components/layout/main';
import { useMonitorText } from '@/features/axo-monitor/lib/labels';
import { BenchHistory, GroupBar, GroupEditor, useBenchDisplay, type BenchDisplay } from './bench-groups';
import { BenchHeader } from './bench-header';
import { BenchControls } from './controls';
import {
  benchChannelCanRun,
  cliNames,
  normalizeChannelLabel,
  progressCounts,
  targetKey,
  useBenchChannels,
  useBenchIndex,
  useDeleteSchedule,
  useLaunchBench,
  useSaveSchedule,
  type BenchClients,
  type BenchGroup,
  type Run,
  type Scope,
} from './data';
import { DeleteRunButton, DeleteRunDialog } from './delete-run';
import {
  computeTaskStatsById,
  findKeepaliveTask,
  formatMetricNumber,
  keepaliveRunTitle,
  normalizeLibraryTasks,
  taskDifficulty,
  type NormalizedKeepaliveTask,
  type TaskStatsSummary,
} from './keepalive-stats';
import { ReadingLibrary, TaskLevelBadge } from './reading-library';
import { ScheduleIntervalEditor } from './schedule-editor';
import { AccountIdBadge, formatInterval, formatShortTime, ObservedProgress, PhaseBadge, RunStatus } from './shared';
import { buildStatusTargets, filterStatusTargets, statusFilters, type StatusFilter, type StatusTargetRow } from './status';

function runFailure(run: Run) {
  return run.error?.trim() || (run.http_status && run.http_status >= 400 ? `HTTP ${run.http_status}` : '');
}

export default function BenchPage({ runId, keepalive }: { runId?: string; keepalive?: boolean }) {
  const { t } = useTranslation();
  const projectId = useSelectedProjectId();
  const { user } = usePermissions();
  if (!projectId || !user) return <Main role='status'>{t('bench.noProject')}</Main>;
  const scope = { userId: user.id, projectId, keepalive };
  return <BenchStatusWorkspace key={`${scope.userId}:${scope.projectId}:${!!keepalive}`} scope={scope} initialRunId={runId} />;
}

function BenchStatusWorkspace({ scope, initialRunId }: { scope: Scope; initialRunId?: string }) {
  const { t, i18n } = useTranslation();
  const index = useBenchIndex(scope, 'status');
  const { text } = useMonitorText();
  const { display, menu } = useBenchDisplay(scope);
  const channels = useBenchChannels(scope, !!index.data?.available);
  const channelById = useMemo(() => channels.data && new Map(channels.data.map((channel) => [channel.id, channel])), [channels.data]);
  const [editor, setEditor] = useState<BenchGroup | 'new'>();
  const available = !!index.data?.available;
  const [history, setHistory] = useState<{ title: string; keys: Set<string> }>();
  const launch = useLaunchBench(scope);
  const saveSchedule = useSaveSchedule(scope);
  const deleteSchedule = useDeleteSchedule(scope);
  const [search, setSearch] = useState('');
  const [filter, setFilter] = useState<StatusFilter>('all');
  const [editingScheduleKey, setEditingScheduleKey] = useState<string>();
  const [inspectedRunId, setInspectedRunId] = useState<string | undefined>(initialRunId);
  const [deleting, setDeleting] = useState<Run>();

  const runs = useMemo(() => index.data?.runs ?? [], [index.data?.runs]);
  const schedules = useMemo(() => index.data?.schedules ?? [], [index.data?.schedules]);
  const groups = index.data?.groups;
  const scheduleUnavailable = Boolean(index.data?.schedule_error?.trim());
  const totalWorks = useMemo(() => runs.filter((run) => run.artifact).length, [runs]);
  const {
    rows: allRows,
    activeRuns,
    duplicateLabels,
    legacyWorkCount,
  } = useMemo(() => buildStatusTargets(runs, schedules, groups), [runs, schedules, groups]);
  const { rows, counts } = useMemo(() => filterStatusTargets(allRows, search, filter), [allRows, search, filter]);
  const openWindows = scope.keepalive ? 0 : (index.data?.active_windows ?? 0);
  const library = index.data?.library;
  const keepaliveTasks = useMemo(() => (scope.keepalive && library ? normalizeLibraryTasks(library) : []), [scope.keepalive, library]);
  const statsByTaskId = useMemo(() => (scope.keepalive ? computeTaskStatsById(runs) : undefined), [scope.keepalive, runs]);
  const hasMaterial =
    !scope.keepalive || Boolean(library && (library.papers.length > 0 || keepaliveTasks.some((task) => !task.requiresPaper)));
  const sections = useMemo(() => groupRows(groups, rows, activeRuns), [groups, rows, activeRuns]);
  const historyRuns = useMemo(
    () =>
      history
        ? runs
            .filter((r) => r.native && history.keys.has(targetKey(r.channel_id, r.model)))
            .sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at))
        : [],
    [history, runs]
  );

  function validTarget(target: Pick<Run, 'channel_id' | 'model'>) {
    return benchChannelCanRun(channelById?.get(target.channel_id), target.model);
  }

  function launchTarget(row: StatusTargetRow) {
    if (!validTarget(row)) return toast.error(t('bench.status.targetUnavailable'));
    const clients = index.data?.clients;
    if (!clients?.[row.cli]) return toast.error(t('bench.cliUnavailable', { cli: cliNames[row.cli] }));
    launch.mutate(
      { channel_id: row.channel_id, model: row.model, cli: row.cli },
      {
        onSuccess: () =>
          toast.success(t(scope.keepalive ? 'bench.reading.started' : 'bench.launchStarted', { cli: cliNames[row.cli], model: row.model })),
        onError: (error) => toast.error(error.message),
      }
    );
  }

  function stopSchedule(id: string) {
    deleteSchedule.mutate(id, {
      onSuccess: () => toast.success(t('bench.schedule.stopped')),
      onError: (error) => toast.error(error.message),
    });
  }

  async function stopRowSchedules(row: StatusTargetRow) {
    const ids = [...new Set(row.schedules.map((schedule) => schedule.id))];
    if (!ids.length) return;
    const results = await Promise.allSettled(ids.map((id) => deleteSchedule.mutateAsync(id)));
    const failure = results.find((result) => result.status === 'rejected');
    if (failure?.status === 'rejected') {
      toast.error(failure.reason instanceof Error ? failure.reason.message : String(failure.reason));
    } else {
      toast.success(t('bench.schedule.stopped'));
    }
  }

  function toggleRowSchedule(row: StatusTargetRow, enabled: boolean) {
    if (!enabled) return void stopRowSchedules(row);
    const existing = row.schedules[0];
    saveRowSchedule(row, existing?.interval_minutes ?? 60, existing?.cli ?? row.cli);
  }

  function saveRowSchedule(row: StatusTargetRow, intervalMinutes: number, cli?: Run['cli']) {
    if (!validTarget(row)) return toast.error(t('bench.status.targetUnavailable'));
    const targetCli = cli ?? row.cli;
    const clients = index.data?.clients;
    if (!clients?.[targetCli]) return toast.error(t('bench.cliUnavailable', { cli: cliNames[targetCli] }));
    saveSchedule.mutate(
      { channel_id: row.channel_id, model: row.model, cli: targetCli, interval_minutes: intervalMinutes },
      {
        onSuccess: (saved) => {
          setEditingScheduleKey(undefined);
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

  function afterDelete(id: string) {
    setDeleting(undefined);
    if (inspectedRunId === id) setInspectedRunId(undefined);
  }

  return (
    <>
      <BenchHeader
        page={scope.keepalive ? 'keepalive' : 'status'}
        works={totalWorks}
        refreshing={index.isFetching || channels.isFetching}
        refresh={() => {
          void index.refetch();
          if (available) void channels.refetch();
        }}
        actions={
          index.data && (
            <>
              {menu}
              <Button size='sm' className='h-8' disabled={!index.data.available || scheduleUnavailable} onClick={() => setEditor('new')}>
                <Plus />
                {scope.keepalive ? text('Create rotation group', '新建轮询组') : text('Create task', '创建任务')}
              </Button>
            </>
          )
        }
      />

      <Main
        className={cn('flex min-w-0 grow flex-col gap-3 px-4 pt-1.5 pb-4', !display.motion && '[&_*]:animate-none! [&_*]:transition-none!')}
      >
        {index.isLoading && !index.data && (
          <p role='status' className='text-muted-foreground text-sm'>
            {t('common.loading')}
          </p>
        )}
        {index.error && !index.data && (
          <div
            role='alert'
            className='text-destructive border-destructive/30 flex flex-wrap items-center gap-2 rounded-xl border px-3 py-2 text-sm [overflow-wrap:anywhere]'
          >
            <span>{index.error.message}</span>
            <Button type='button' size='sm' variant='outline' onClick={() => void index.refetch()}>
              {t('common.refresh')}
            </Button>
          </div>
        )}
        {index.error && index.data && (
          <div
            role='alert'
            data-bench-stale-error='true'
            className='border-destructive/30 bg-destructive/5 text-destructive flex flex-wrap items-center justify-between gap-2 rounded-xl border px-3 py-2 text-xs'
          >
            <span className='[overflow-wrap:anywhere]'>
              {t('bench.staleError')} {index.error.message}
            </span>
            <Button type='button' size='sm' variant='outline' className='h-7 px-2 text-xs' onClick={() => void index.refetch()}>
              {t('common.refresh')}
            </Button>
          </div>
        )}

        {index.data?.schedule_error?.trim() && (
          <div
            role='alert'
            data-bench-schedule-error-global='true'
            className='border-destructive/35 bg-destructive/[0.06] text-destructive flex flex-wrap items-center gap-2 rounded-xl border px-3 py-2 text-xs [overflow-wrap:anywhere]'
          >
            <AlertCircle className='size-4 shrink-0' aria-hidden />
            <span className='font-medium'>
              {t('bench.schedule.unavailableError')}
              {index.data.schedule_error}
            </span>
          </div>
        )}
        {channels.error && (scope.keepalive || !display.quick) && (
          <div
            role='alert'
            className='border-destructive/35 bg-destructive/[0.06] text-destructive flex flex-wrap items-center gap-2 rounded-xl border px-3 py-2 text-xs [overflow-wrap:anywhere]'
          >
            <AlertCircle className='size-4 shrink-0' aria-hidden />
            <span>{channels.error.message}</span>
            <Button type='button' size='sm' variant='outline' className='h-7 px-2 text-xs' onClick={() => void channels.refetch()}>
              {t('common.refresh')}
            </Button>
          </div>
        )}

        {library && statsByTaskId && (
          <ReadingLibrary
            scope={scope}
            library={library}
            statsByTaskId={statsByTaskId}
            onChange={async () => {
              await index.refetch({ throwOnError: true });
            }}
          />
        )}
        {index.data && !index.data.available && (
          <p role='alert' className='text-muted-foreground rounded-xl border px-3 py-2 text-xs'>
            {t('bench.unavailable')}
          </p>
        )}
        {!scope.keepalive && index.data?.available && (
          <div hidden={!display.quick}>
            <BenchControls
              scope={scope}
              active={display.quick}
              clients={index.data.clients}
              schedules={schedules}
              scheduleUnavailable={scheduleUnavailable}
            />
          </div>
        )}

        {activeRuns.length > 0 && (
          <section
            role='status'
            data-bench-active-banner='true'
            className='space-y-2 rounded-xl border border-sky-300/90 bg-sky-50/75 px-4 py-3 text-sky-950 shadow-2xs dark:border-sky-800/80 dark:bg-sky-950/35 dark:text-sky-100'
          >
            <strong className='flex items-center gap-2 text-base font-semibold'>
              <Loader2 className='size-4 shrink-0 text-sky-600 motion-safe:animate-spin dark:text-sky-400' aria-hidden />
              {t('bench.activeBanner', { count: activeRuns.length })}
            </strong>
            <ul className='@container divide-y divide-sky-200/70 dark:divide-sky-800/60'>
              {activeRuns.map((run) => {
                const title = scope.keepalive ? keepaliveRunTitle(run, keepaliveTasks) : run.question;
                return (
                  <li
                    key={run.id}
                    className='grid min-w-0 grid-cols-1 items-center gap-x-6 gap-y-2.5 py-3 text-sm first:pt-0 last:pb-0 @min-[42rem]:grid-cols-[minmax(0,2fr)_minmax(0,3fr)] @min-[60rem]:grid-cols-[minmax(0,1fr)_minmax(0,1.1fr)_auto]'
                  >
                    <TargetIdentity target={run} duplicated={duplicateLabels.has(normalizeChannelLabel(run.channel))} inline />
                    <div className='flex min-w-0 flex-wrap items-center gap-x-4 gap-y-2 empty:hidden @min-[75rem]:gap-x-6'>
                      {run.scheduled && (
                        <Badge variant='outline' className='px-1.5 py-0 text-xs'>
                          {t('bench.source.scheduled')}
                        </Badge>
                      )}
                      {run.phase && <PhaseBadge phase={run.phase} />}
                      {scope.keepalive && run.task_category && (
                        <Badge variant='outline' className='max-w-full px-1.5 py-0 text-xs font-normal' title={run.task_category}>
                          <span className='truncate'>{run.task_category}</span>
                        </Badge>
                      )}
                      {title && (
                        <span className='min-w-0 flex-[1_1_6rem] truncate font-medium' title={title}>
                          {title}
                        </span>
                      )}
                    </div>
                    <div className='col-span-full flex min-w-0 flex-wrap items-center justify-between gap-x-6 gap-y-1 @min-[60rem]:col-[3/4]'>
                      <ObservedProgress run={run} className='items-center' />
                      <time className='text-muted-foreground whitespace-nowrap tabular-nums' dateTime={run.created_at}>
                        {formatShortTime(run.created_at, i18n.language)}
                      </time>
                    </div>
                  </li>
                );
              })}
            </ul>
          </section>
        )}

        {index.data && (
          <section aria-label={t('bench.status.title')} data-bench-status-list='true' className='min-w-0 space-y-3'>
            <div className='flex flex-wrap items-center gap-2 pt-1'>
              <h2 className='mr-1 text-sm font-semibold'>{t('bench.status.title')}</h2>
              <div className='relative order-last min-w-0 grow basis-52 sm:ml-auto sm:max-w-xs'>
                <Search className='text-muted-foreground pointer-events-none absolute top-2 left-2.5 size-4' />
                <Input
                  type='search'
                  className='h-8 pl-8 text-sm'
                  data-testid='bench-status-search'
                  aria-label={t(scope.keepalive ? 'bench.reading.search' : 'bench.status.search')}
                  placeholder={t(scope.keepalive ? 'bench.reading.search' : 'bench.status.search')}
                  value={search}
                  onChange={(e) => setSearch(e.target.value)}
                />
              </div>
              <div
                role='group'
                aria-label={t('bench.status.title')}
                className='bg-muted/70 inline-flex flex-wrap items-center gap-0.5 rounded-lg p-0.5'
              >
                {statusFilters.map((key) => (
                  <Button
                    key={key}
                    type='button'
                    variant='ghost'
                    size='sm'
                    aria-pressed={key === filter}
                    className={cn(
                      'h-7 gap-1 px-2.5 text-xs',
                      key === filter
                        ? 'bg-background dark:bg-card text-foreground hover:bg-background dark:hover:bg-card ring-border/60 shadow-2xs ring-1'
                        : 'text-muted-foreground hover:text-foreground'
                    )}
                    onClick={() => setFilter(key)}
                  >
                    {t(`bench.status.filter.${key}`)}
                    <span className='text-[11px] tabular-nums opacity-75'>{counts[key]}</span>
                  </Button>
                ))}
              </div>
              {openWindows > 0 && (
                <Badge variant='outline' className='text-muted-foreground font-normal tabular-nums'>
                  {t('bench.activeWindows', { count: openWindows })}
                </Badge>
              )}
            </div>

            {allRows.length === 0 ? (
              <div
                role='status'
                className='text-muted-foreground flex min-h-56 flex-col items-center justify-center gap-3 rounded-xl border border-dashed p-6 text-center text-sm'
              >
                <FlaskConical className='size-7 opacity-75' aria-hidden />
                <p>{t(scope.keepalive ? 'bench.reading.empty' : 'bench.status.empty')}</p>
                {legacyWorkCount > 0 && (
                  <div className='flex flex-wrap items-center justify-center gap-2 text-xs'>
                    <span>{t('bench.status.legacyHint', { count: legacyWorkCount })}</span>
                    <Button asChild size='sm' variant='outline' className='h-7 gap-1 px-2.5 text-xs'>
                      <Link to='/bench-works'>
                        <Trophy className='size-3.5' />
                        {t('sidebar.items.benchWorks')}
                      </Link>
                    </Button>
                  </div>
                )}
              </div>
            ) : rows.length === 0 ? (
              <div className='text-muted-foreground flex flex-wrap items-center justify-center gap-2 rounded-xl border border-dashed p-8 text-sm'>
                <span role='status'>{t('bench.status.noMatches')}</span>
                <Button
                  type='button'
                  variant='link'
                  size='sm'
                  onClick={() => {
                    setSearch('');
                    setFilter('all');
                  }}
                >
                  {t('common.clearFilters')}
                </Button>
              </div>
            ) : (
              sections.map(({ group, entries, running }) => (
                <Card
                  key={group?.id ?? 'single'}
                  className={cn('min-w-0 gap-0 overflow-hidden py-0 shadow-2xs', running && 'border-sky-400/65')}
                >
                  {group ? (
                    <GroupBar
                      group={group}
                      scope={scope}
                      running={running}
                      disabled={scheduleUnavailable}
                      canSchedule={available && hasMaterial && group.targets.every((target) => validTarget(target))}
                      canRunNext={available && hasMaterial && validTarget(group.targets[group.next_index])}
                      onEdit={() => setEditor(group)}
                      onHistory={() =>
                        setHistory({ title: group.name, keys: new Set(group.targets.map((v) => targetKey(v.channel_id, v.model))) })
                      }
                    />
                  ) : (
                    !!groups?.length && <h2 className='border-b px-5 py-4 text-lg font-bold'>{text('Other channels', '其他渠道')}</h2>
                  )}
                  <CardContent className='divide-y px-0'>
                    {entries.map(({ row, position }) => (
                      <TargetStatusRow
                        key={row.key}
                        row={row}
                        position={position}
                        next={group?.next_index === position}
                        display={display}
                        route={channelById?.get(row.channel_id)?.status}
                        historyOnly={!!channelById && !validTarget(row)}
                        onHistory={() => setHistory({ title: `${row.channel} · ${row.model}`, keys: new Set([row.key]) })}
                        duplicated={duplicateLabels.has(normalizeChannelLabel(row.channel))}
                        available={available && hasMaterial && validTarget(row)}
                        keepalive={scope.keepalive}
                        keepaliveTasks={keepaliveTasks}
                        statsByTaskId={statsByTaskId}
                        clients={index.data.clients}
                        scheduleUnavailable={scheduleUnavailable}
                        launching={launch.isPending}
                        savingSchedule={saveSchedule.isPending}
                        stoppingScheduleId={deleteSchedule.isPending ? deleteSchedule.variables : undefined}
                        schedulePending={deleteSchedule.isPending}
                        scheduleError={
                          editingScheduleKey === row.key ? (saveSchedule.error?.message ?? deleteSchedule.error?.message) : undefined
                        }
                        editingSchedule={editingScheduleKey === row.key}
                        inspectedRunId={inspectedRunId}
                        onRun={() => launchTarget(row)}
                        onToggleScheduleEditor={() => {
                          saveSchedule.reset();
                          deleteSchedule.reset();
                          setEditingScheduleKey((prev) => (prev === row.key ? undefined : row.key));
                        }}
                        onSaveSchedule={(minutes, cli) => saveRowSchedule(row, minutes, cli)}
                        onStopSchedule={stopSchedule}
                        onToggleTargetSchedule={(enabled) => toggleRowSchedule(row, enabled)}
                        onInspectRun={(id) => setInspectedRunId((prev) => (prev === id ? undefined : id))}
                        onDeleteRun={setDeleting}
                      />
                    ))}
                  </CardContent>
                </Card>
              ))
            )}
          </section>
        )}
      </Main>

      {editor && index.data && (
        <GroupEditor
          group={editor === 'new' ? undefined : editor}
          scope={scope}
          clients={index.data.clients}
          onClose={() => {
            setEditor(undefined);
            setSearch('');
            setFilter('all');
          }}
        />
      )}
      {history && (
        <BenchHistory
          title={history.title}
          runs={historyRuns}
          keepalive={scope.keepalive}
          keepaliveTasks={keepaliveTasks}
          onClose={() => setHistory(undefined)}
          onDelete={setDeleting}
        />
      )}
      {deleting && <DeleteRunDialog scope={scope} run={deleting} onCancel={() => setDeleting(undefined)} onDeleted={afterDelete} />}
    </>
  );
}

function groupRows(groups: BenchGroup[] | undefined, rows: StatusTargetRow[], activeRuns: Run[]) {
  type Section = { group?: BenchGroup; entries: { row: StatusTargetRow; position: number }[]; running: boolean };
  const sections: Section[] = [];
  const visible = new Map(rows.map((row) => [row.key, row]));
  const active = new Set(activeRuns.map((run) => targetKey(run.channel_id, run.model)));
  for (const group of groups ?? []) {
    const section: Section = { group, entries: [], running: false };
    group.targets.forEach((target, position) => {
      const key = targetKey(target.channel_id, target.model);
      if (active.has(key)) section.running = true;
      const row = visible.get(key);
      if (row) section.entries.push({ row: { ...row, cli: target.cli }, position });
    });
    if (section.entries.length) sections.push(section);
  }
  const others = rows.filter((row) => !row.groups.length);
  if (others.length) sections.push({ entries: others.map((row, position) => ({ row, position })), running: false });
  return sections;
}

function TargetIdentity({
  target,
  duplicated,
  leading,
  columns,
  inline = false,
  children,
}: {
  target: Pick<Run, 'channel' | 'channel_id' | 'model' | 'cli'>;
  duplicated: boolean;
  leading?: React.ReactNode;
  columns?: string;
  inline?: boolean;
  children?: React.ReactNode;
}) {
  return (
    <div className='@container min-w-0'>
      <div
        className={cn(
          'min-w-0 items-center gap-y-2',
          inline
            ? 'flex flex-wrap gap-x-4'
            : 'grid grid-cols-[minmax(0,1fr)_6.5rem] gap-x-6 @min-[32rem]:grid-cols-[11rem_minmax(0,1fr)_6.5rem]',
          columns
        )}
      >
        <div className={cn('flex min-w-0 items-center gap-3', !inline && 'col-span-full @min-[32rem]:col-span-1')}>
          {leading}
          <h3 title={target.channel} className='text-foreground truncate text-base font-semibold tracking-tight'>
            {target.channel}
          </h3>
          {duplicated && <AccountIdBadge id={target.channel_id} />}
        </div>
        <span
          data-bench-target-model='true'
          title={target.model}
          className='bg-muted/75 text-foreground/85 w-fit max-w-full min-w-0 truncate rounded-md px-2 py-0.5 font-mono text-[13px]'
        >
          {target.model}
        </span>
        <div
          className={cn(
            'contents',
            columns && '@min-[48rem]:col-[3/-1] @min-[48rem]:flex @min-[48rem]:min-w-0 @min-[48rem]:items-center @min-[48rem]:gap-3'
          )}
        >
          <Badge
            data-bench-target-cli='true'
            variant='outline'
            className='text-muted-foreground justify-self-start px-1.5 py-0 text-xs font-normal'
          >
            {cliNames[target.cli]}
          </Badge>
          {children && (
            <div className='col-span-full flex min-w-0 flex-1 flex-wrap items-center gap-x-4 gap-y-2 empty:hidden'>{children}</div>
          )}
        </div>
      </div>
    </div>
  );
}

function TargetStatusRow({
  row,
  display,
  position,
  next,
  route,
  historyOnly,
  onHistory,
  keepalive,
  keepaliveTasks,
  statsByTaskId,
  duplicated,
  available,
  clients,
  scheduleUnavailable,
  launching,
  savingSchedule,
  stoppingScheduleId,
  schedulePending,
  scheduleError,
  editingSchedule,
  inspectedRunId,
  onRun,
  onToggleScheduleEditor,
  onSaveSchedule,
  onStopSchedule,
  onToggleTargetSchedule,
  onInspectRun,
  onDeleteRun,
}: {
  row: StatusTargetRow;
  display: BenchDisplay;
  position: number;
  next: boolean;
  route?: string;
  historyOnly: boolean;
  onHistory: () => void;
  keepalive?: boolean;
  keepaliveTasks: NormalizedKeepaliveTask[];
  statsByTaskId?: ReadonlyMap<string, TaskStatsSummary>;
  duplicated: boolean;
  available: boolean;
  clients: BenchClients;
  scheduleUnavailable: boolean;
  launching: boolean;
  savingSchedule: boolean;
  stoppingScheduleId?: string;
  schedulePending: boolean;
  scheduleError?: string;
  editingSchedule: boolean;
  inspectedRunId?: string;
  onRun: () => void;
  onToggleScheduleEditor: () => void;
  onSaveSchedule: (intervalMinutes: number, cli?: Run['cli']) => void;
  onStopSchedule: (scheduleId: string) => void;
  onToggleTargetSchedule: (enabled: boolean) => void;
  onInspectRun: (runId: string) => void;
  onDeleteRun: (run: Run) => void;
}) {
  const { t, i18n } = useTranslation();
  const { text } = useMonitorText();
  const active = Boolean(row.activeRun);
  const scheduled = row.schedules.length > 0;
  const rowState = active ? 'active' : row.isFailed ? 'failed' : scheduled ? 'scheduled' : 'idle';
  const focusRun = row.activeRun ?? row.latestNativeRun;
  const inspectedRun = inspectedRunId ? row.nativeRuns.find((run) => run.id === inspectedRunId) : undefined;
  const primarySchedule = row.schedules[0];
  const latestFailure = focusRun?.status === 'failed' ? focusRun : undefined;
  const completedHasRecentCheck = keepalive && display.recent && row.recentNativeRuns.length > 0 && focusRun?.status === 'completed';
  // Keep every row on the same tracks, even with no recent runs or different actions.
  const targetColumns = cn(
    '@min-[48rem]:grid-cols-[11rem_minmax(0,1fr)_17.5rem_8.75rem]',
    display.metrics && display.recent && '@min-[74rem]:grid-cols-[11rem_minmax(0,1fr)_17.5rem_8.75rem_21.5rem]'
  );
  const task = keepalive && focusRun ? findKeepaliveTask(focusRun, keepaliveTasks) : undefined;
  const focusTitle = task?.title ?? (focusRun && keepalive ? keepaliveRunTitle(focusRun, keepaliveTasks) : focusRun?.question);
  const category = focusRun?.task_category || task?.category;
  const taskId = task?.id || focusRun?.task_id;
  const stats = taskId ? statsByTaskId?.get(taskId)?.overall : undefined;
  const messages = task?.messageCount ?? focusRun?.task_message_count;
  const level = messages ? taskDifficulty(messages - 1, stats) : stats?.level;
  const statusContent = (
    <>
      {next && !active && (
        <Badge className='border-indigo-400/50 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300'>
          <ArrowRight className='size-3' />
          {text('Next', '下个')}
        </Badge>
      )}
      {historyOnly ? (
        <Badge variant='secondary' title={t('bench.status.targetUnavailable')} className='text-xs'>
          {t('bench.status.targetUnavailableShort')}
        </Badge>
      ) : (
        route === 'disabled' && (
          <span title={t('bench.status.routeDisabledMonitorActive')} className='text-xs text-amber-700 dark:text-amber-300'>
            {t('bench.status.routeDisabledMonitorActiveShort')}
          </span>
        )
      )}
      {!focusRun && !historyOnly && <span className='text-muted-foreground text-xs'>{text('Not run yet', '尚未运行')}</span>}
      {focusRun && !completedHasRecentCheck && (!keepalive || focusRun.status !== 'running') && (
        <RunStatus status={focusRun.status} artifact={focusRun.artifact} showSavedWork={false} />
      )}
      {!keepalive && row.activeRun?.phase && <PhaseBadge phase={row.activeRun.phase} />}
      {!keepalive && focusRun?.scheduled && (
        <Badge variant='outline' className='px-1.5 py-0 text-[11px] font-normal'>
          {t('bench.source.scheduled')}
        </Badge>
      )}
    </>
  );

  return (
    <section
      data-bench-target-row='true'
      data-bench-channel-id={row.channel_id}
      data-bench-model={row.model}
      data-bench-row-state={rowState}
      className={cn(
        '@container relative space-y-3 px-4 py-3.5 transition-colors sm:px-5',
        active &&
          'bg-sky-50/70 before:pointer-events-none before:absolute before:inset-y-0 before:left-0 before:w-1 before:bg-sky-500 dark:bg-sky-950/25',
        !active && next && 'bg-indigo-500/[0.05] before:absolute before:inset-y-0 before:left-0 before:w-1 before:bg-indigo-500/80',
        !active && !next && scheduled && 'before:absolute before:inset-y-0 before:left-0 before:w-1 before:bg-emerald-500/65'
      )}
    >
      <TargetIdentity
        target={row}
        duplicated={duplicated}
        columns={targetColumns}
        leading={
          !keepalive && (
            <span
              className={cn(
                'inline-flex h-5 min-w-6 items-center justify-center rounded-full px-1.5 text-[11px] font-semibold tabular-nums',
                active ? 'bg-sky-600 text-white' : next ? 'bg-indigo-600 text-white' : 'bg-muted text-muted-foreground'
              )}
            >
              {position + 1}
            </span>
          )
        }
      >
        {statusContent}
        <div className='ml-auto flex max-w-full flex-wrap items-center justify-end gap-1.5'>
          {keepalive && (!row.groups.some((group) => group.enabled) || scheduled) && (
            <>
              {row.schedules.map((schedule) => (
                <span
                  key={schedule.id}
                  data-bench-schedule-summary='true'
                  className='inline-flex max-w-full items-center gap-1 rounded-md border border-emerald-500/30 bg-emerald-500/10 px-2 py-1 text-[11px] text-emerald-800 tabular-nums dark:text-emerald-200'
                  title={schedule.error || undefined}
                >
                  <Clock className='size-3 shrink-0' aria-hidden />
                  <span className='font-medium'>
                    {t('bench.schedule.badge', { interval: formatInterval(schedule.interval_minutes, i18n.language) })}
                  </span>
                  {row.schedules.length > 1 && <span className='opacity-80'>· {cliNames[schedule.cli]}</span>}
                  {schedule.next_at && (
                    <span className='text-muted-foreground'>
                      · {t('bench.schedule.next', { time: formatShortTime(schedule.next_at, i18n.language) })}
                    </span>
                  )}
                </span>
              ))}
              <label className='text-muted-foreground inline-flex shrink-0 items-center gap-1.5 text-xs'>
                <span>{t('bench.schedule.toggle')}</span>
                <Switch
                  checked={scheduled}
                  data-testid={`bench-row-schedule-toggle-${row.channel_id}:${row.model}`}
                  aria-label={
                    scheduled
                      ? t('bench.schedule.stopLabel', { channel: row.channel, model: row.model })
                      : `${t('bench.schedule.toggle')}: ${row.channel} · ${row.model}`
                  }
                  disabled={scheduleUnavailable || schedulePending || (!available && !scheduled)}
                  onCheckedChange={onToggleTargetSchedule}
                />
              </label>
              {scheduled && (
                <Button
                  type='button'
                  size='sm'
                  variant={editingSchedule ? 'secondary' : 'outline'}
                  className='h-7 gap-1 px-2 text-xs'
                  data-testid={`bench-row-schedule-${row.channel_id}:${row.model}`}
                  aria-expanded={editingSchedule}
                  disabled={scheduleUnavailable || schedulePending}
                  onClick={onToggleScheduleEditor}
                >
                  <Clock className='size-3' />
                  {t('bench.schedule.edit')}
                </Button>
              )}
            </>
          )}
          <Button
            type='button'
            size='sm'
            variant='outline'
            className='h-7 gap-1 px-2 text-xs'
            data-testid={`bench-row-run-${row.channel_id}:${row.model}`}
            disabled={!available || !clients[row.cli] || launching || active}
            title={historyOnly ? t('bench.status.targetUnavailable') : undefined}
            onClick={onRun}
          >
            <Play className='size-3' />
            {t('bench.runNow')}
          </Button>
          {!keepalive && (
            <Button
              type='button'
              size='sm'
              variant={editingSchedule ? 'secondary' : 'outline'}
              hidden={!!row.groups.length && !scheduled}
              className='h-7 gap-1 px-2 text-xs'
              data-testid={`bench-row-schedule-${row.channel_id}:${row.model}`}
              aria-expanded={editingSchedule}
              disabled={(!available && !scheduled) || scheduleUnavailable}
              title={scheduleUnavailable ? t('bench.schedule.disabledTitle') : undefined}
              onClick={onToggleScheduleEditor}
            >
              <Clock className='size-3' />
              {t(scheduled ? 'bench.schedule.edit' : 'bench.schedule.toggle')}
            </Button>
          )}
          <Button
            type='button'
            size='sm'
            variant='ghost'
            className='h-7 gap-1 px-2 text-xs'
            onClick={onHistory}
            disabled={!row.nativeRuns.length}
          >
            <History />
            {text('History', '历史')}
          </Button>
          {row.workCount > 0 && (
            <Button asChild size='sm' variant='ghost' className='h-7 gap-1 px-2 text-xs'>
              <Link to='/bench-works' search={{ channel: row.channel_id, model: row.model }}>
                <Trophy className='size-3' />
                {t('bench.status.works', { count: row.workCount })}
              </Link>
            </Button>
          )}
        </div>
      </TargetIdentity>

      {!keepalive && row.schedules.length > 0 && (
        <div className='flex flex-wrap items-center gap-2 text-xs'>
          {row.schedules.map((sched) => (
            <div
              key={sched.id}
              data-bench-schedule-id={sched.id}
              className='flex w-full min-w-0 flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-lg border border-emerald-500/35 bg-emerald-500/10 px-3 py-2 text-emerald-800 sm:px-3.5 dark:border-emerald-500/40 dark:bg-emerald-500/15 dark:text-emerald-200'
            >
              <div className='flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-xs'>
                <Clock className='size-4 shrink-0' aria-hidden />
                <span className='font-semibold'>
                  {t('bench.schedule.badge', { interval: formatInterval(sched.interval_minutes, i18n.language) })}
                </span>
                {row.schedules.length > 1 && <span className='opacity-85'>· {cliNames[sched.cli]}</span>}
                {sched.next_at && (
                  <span className='tabular-nums opacity-85'>
                    · {t('bench.schedule.next', { time: formatShortTime(sched.next_at, i18n.language) })}
                  </span>
                )}
              </div>
              <label className='text-destructive flex shrink-0 items-center gap-2 text-xs font-medium'>
                <span>{t('bench.schedule.stop')}</span>
                <Switch
                  checked
                  data-testid={`bench-schedule-stop-${sched.id}`}
                  aria-label={t('bench.schedule.stopLabel', { channel: sched.channel, model: sched.model })}
                  disabled={stoppingScheduleId === sched.id || scheduleUnavailable}
                  onCheckedChange={(enabled) => {
                    if (!enabled) onStopSchedule(sched.id);
                  }}
                />
              </label>
            </div>
          ))}
        </div>
      )}

      {row.schedules.map((sched) =>
        sched.error?.trim() ? (
          <p
            key={`${sched.id}-err`}
            role='alert'
            data-bench-schedule-error='true'
            className='text-destructive flex items-start gap-1.5 text-xs [overflow-wrap:anywhere] whitespace-pre-wrap'
          >
            <AlertCircle className='mt-0.5 size-3.5 shrink-0' aria-hidden />
            <span>
              {t('bench.schedule.errorPrefix')}
              {sched.error}
            </span>
          </p>
        ) : null
      )}

      {editingSchedule && !scheduleUnavailable && (
        <ScheduleIntervalEditor
          key={`${row.key}:${primarySchedule?.id ?? 'new'}:${primarySchedule?.interval_minutes ?? ''}`}
          initialInterval={primarySchedule?.interval_minutes ?? 60}
          initialCli={primarySchedule?.cli ?? row.cli}
          clients={clients}
          disabled={!available}
          isPending={savingSchedule}
          stopPending={Boolean(primarySchedule && stoppingScheduleId === primarySchedule.id)}
          submitLabel={t(primarySchedule ? 'bench.schedule.update' : 'bench.schedule.enable')}
          error={scheduleError}
          onSave={onSaveSchedule}
          onCancel={onToggleScheduleEditor}
        />
      )}

      {focusRun && (display.metrics || display.recent) && (
        <div className={cn('grid min-w-0 items-start gap-x-4 gap-y-2.5', targetColumns)}>
          {display.metrics && (
            <dl className='grid min-w-0 grid-cols-[minmax(0,1fr)_auto] gap-x-4 gap-y-2 text-sm @min-[32rem]:grid-cols-[11rem_minmax(0,1fr)] @min-[48rem]:col-span-4 @min-[48rem]:grid-cols-subgrid [&_dd]:mt-0.5 [&_dd]:min-h-6 [&_dd]:leading-6'>
              <div>
                <dt className='text-muted-foreground' title={t('bench.status.rateHint')}>
                  {t('bench.status.rateLabel')}
                </dt>
                <dd className='text-[15px] font-semibold tabular-nums' data-bench-target-rate='true'>
                  {row.rate.ratio !== null ? (
                    <>
                      {Math.round(row.rate.ratio * 100)}%{' '}
                      <span className='text-muted-foreground font-normal'>
                        ({row.rate.completed}/{row.rate.total})
                      </span>
                    </>
                  ) : (
                    '—'
                  )}
                </dd>
              </div>
              <div className='@container/task min-w-0 @max-[32rem]:col-span-2'>
                <dt className='text-muted-foreground'>{t(keepalive ? 'bench.reading.material' : 'bench.status.questionLabel')}</dt>
                <dd
                  className={cn(
                    'min-w-0 items-center font-medium',
                    keepalive
                      ? 'grid grid-cols-[minmax(0,1fr)_auto] gap-x-1 gap-y-0.5 @min-[16.5rem]/task:grid-cols-[4.5rem_minmax(0,1fr)_4.5rem]'
                      : 'flex'
                  )}
                  data-bench-target-question='true'
                  title={focusTitle || undefined}
                >
                  {keepalive && category && (
                    <Badge variant='outline' title={category} className='col-start-1 row-start-1 max-w-full justify-self-start px-1.5 py-0 text-xs font-normal'>
                      <span className='truncate'>{category}</span>
                    </Badge>
                  )}
                  <span
                    className={cn(
                      'min-w-0 truncate',
                      keepalive && 'col-span-full row-start-2 text-center @min-[16.5rem]/task:col-[2/3] @min-[16.5rem]/task:row-start-1'
                    )}
                  >
                    {focusTitle || '—'}
                  </span>
                  {keepalive && level && (
                    <TaskLevelBadge
                      level={level}
                      className='col-[-2/-1] row-start-1 justify-self-end text-xs'
                      title={stats?.level
                        ? t('reading.stats.avgTools', { value: formatMetricNumber(stats.avgToolCalls) })
                        : text(`Estimated from ${messages} messages`, `按 ${messages} 条消息预估`)}
                    />
                  )}
                </dd>
              </div>
              <div className='min-w-0 @max-[32rem]:col-span-2'>
                <dt className='text-muted-foreground'>{t('bench.status.progressLabel')}</dt>
                <dd className='font-medium'>
                  <ObservedProgress run={focusRun} />
                </dd>
              </div>
              <div className='@max-[32rem]:col-start-2 @max-[32rem]:row-start-1 @min-[32rem]:@max-[48rem]:col-start-1 @min-[32rem]:@max-[48rem]:row-start-2'>
                <dt className='text-muted-foreground'>{t('bench.status.lastRunLabel')}</dt>
                <dd className='font-medium tabular-nums'>
                  {row.latestNativeRun ? (
                    <time dateTime={row.latestNativeRun.created_at}>{formatShortTime(row.latestNativeRun.created_at, i18n.language)}</time>
                  ) : (
                    '—'
                  )}
                </dd>
              </div>
            </dl>
          )}

          {display.recent && row.recentNativeRuns.length > 0 && (
            <div
              className={cn(
                'col-span-full flex min-w-0 items-center gap-2',
                display.metrics && '@min-[74rem]:col-span-1 @min-[74rem]:justify-end'
              )}
              role='group'
              aria-label={t('bench.status.recentAria')}
            >
              <span className='text-muted-foreground shrink-0 text-sm'>{t('bench.status.recentLabel')}</span>
              <div className='flex flex-wrap items-center gap-1' data-bench-recent-strip='true'>
                {row.recentNativeRuns.map((run) => {
                  const selected = inspectedRun?.id === run.id;
                  const statusText = t(`bench.status.${run.status}`);
                  const details = [
                    formatShortTime(run.created_at, i18n.language),
                    statusText,
                    keepalive ? keepaliveRunTitle(run, keepaliveTasks) : run.question,
                    ...Object.entries(progressCounts(run)).map(([key, count]) => `${t(`bench.progress.${key}`)} ${count ?? '—'}`),
                    !keepalive && runFailure(run),
                  ]
                    .filter(Boolean)
                    .join(' · ');
                  return (
                    <Button
                      key={run.id}
                      type='button'
                      size='icon'
                      variant='ghost'
                      aria-label={details}
                      aria-pressed={selected}
                      title={details}
                      onClick={() => onInspectRun(run.id)}
                      className={cn(
                        'size-6 shrink-0 rounded-sm border p-0 text-xs focus-visible:ring-inset',
                        run.status === 'completed' &&
                          'border-emerald-500/50 bg-emerald-500/20 text-emerald-700 hover:bg-emerald-500/30 dark:text-emerald-300',
                        run.status === 'failed' && 'border-destructive/50 bg-destructive/20 text-destructive hover:bg-destructive/30',
                        run.status === 'running' && 'border-sky-500/50 bg-sky-500/20 text-sky-700 hover:bg-sky-500/30 dark:text-sky-300',
                        run.status === 'stopped' && 'border-muted-foreground/30 bg-muted text-muted-foreground',
                        selected && 'ring-primary ring-2 ring-offset-1'
                      )}
                    >
                      {run.status === 'completed' ? '✓' : run.status === 'failed' ? '!' : run.status === 'running' ? '…' : '—'}
                    </Button>
                  );
                })}
              </div>
            </div>
          )}
        </div>
      )}

      {!keepalive && latestFailure && !inspectedRun && (
        <div
          data-bench-failure-reason='true'
          className='border-destructive/25 bg-destructive/[0.04] text-destructive flex items-center gap-2 rounded-lg border py-0.5 pr-1 pl-2.5 text-sm'
        >
          <AlertCircle className='size-3.5 shrink-0' aria-hidden />
          <span className='min-w-0 grow py-1 [overflow-wrap:anywhere] whitespace-pre-wrap'>
            {runFailure(latestFailure) || t('bench.status.unknownError')}
          </span>
          <DeleteRunButton run={latestFailure} onDelete={onDeleteRun} className='h-6 shrink-0 gap-1 px-2 text-xs' />
        </div>
      )}

      {inspectedRun && (
        <div data-bench-inspected-run={inspectedRun.id} className='bg-muted/35 space-y-1.5 rounded-lg border px-3 py-2 text-sm'>
          <div className='flex flex-wrap items-center justify-between gap-2'>
            <div className='flex flex-wrap items-center gap-2'>
              <RunStatus status={inspectedRun.status} artifact={inspectedRun.artifact} showSavedWork={false} />
              {inspectedRun.status === 'running' && inspectedRun.phase && <PhaseBadge phase={inspectedRun.phase} />}
              <span className='text-muted-foreground'>{cliNames[inspectedRun.cli]}</span>
              <span className='text-muted-foreground'>{t(inspectedRun.scheduled ? 'bench.source.scheduled' : 'bench.source.manual')}</span>
              <time className='text-muted-foreground tabular-nums' dateTime={inspectedRun.created_at}>
                {formatShortTime(inspectedRun.created_at, i18n.language)}
              </time>
            </div>
            <div className='flex items-center gap-1'>
              {inspectedRun.artifact && (
                <Button asChild size='sm' variant='outline' className='h-6 gap-1 px-2 text-[11px]'>
                  <Link to='/bench-works' search={{ run: inspectedRun.id }}>
                    <ExternalLink className='size-3' />
                    {t('bench.status.openWork')}
                  </Link>
                </Button>
              )}
              <DeleteRunButton run={inspectedRun} onDelete={onDeleteRun} className='h-6 shrink-0 gap-1 px-2 text-xs' />
            </div>
          </div>
          <div className='flex flex-wrap items-center gap-x-3 gap-y-1'>
            {keepalive && inspectedRun.task_category && (
              <Badge variant='outline' className='px-1.5 py-0 text-xs font-normal'>
                {inspectedRun.task_category}
              </Badge>
            )}
            {(keepalive ? keepaliveRunTitle(inspectedRun, keepaliveTasks) : inspectedRun.question) && (
              <span>
                <span className='text-muted-foreground'>{t(keepalive ? 'bench.reading.material' : 'bench.status.questionLabel')}: </span>
                <span className='font-medium'>
                  {keepalive ? keepaliveRunTitle(inspectedRun, keepaliveTasks) : inspectedRun.question}
                </span>
              </span>
            )}
            <ObservedProgress run={inspectedRun} />
          </div>
          {(runFailure(inspectedRun) || inspectedRun.status === 'failed') && (
            <p className='text-destructive [overflow-wrap:anywhere] whitespace-pre-wrap'>
              {runFailure(inspectedRun) || t('bench.status.unknownError')}
            </p>
          )}
        </div>
      )}
    </section>
  );
}
