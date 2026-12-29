import { useRef, useState } from 'react';
import { useIsMutating } from '@tanstack/react-query';
import { Loader2, Plus, Radar, RefreshCw } from 'lucide-react';
import { toast } from 'sonner';
import { ConfirmDialog } from '@/components/confirm-dialog';
import { Header } from '@/components/layout/header';
import { Main } from '@/components/layout/main';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Skeleton } from '@/components/ui/skeleton';
import {
  monitorKeys, useDeleteMonitorTask, useMonitorCatalog, useMonitorTasks, useRunMonitorTarget,
  useSaveMonitorTask, type ProbeMode, type Sample, type Target, type TaskView,
} from './data/monitor';
import { useMonitorText } from './lib/labels';
import { HistoryDialog } from './components/history-dialog';
import { ErrorNotice, resolveTargetParts, SampleDialog, sampleOutcome } from './components/shared';
import { TaskCard } from './components/task-card';
import { TaskDialog } from './components/task-dialog';

export default function MonitorPage() {
  const { text } = useMonitorText();
  const catalog = useMonitorCatalog();
  const tasks = useMonitorTasks();
  const toggle = useSaveMonitorTask();
  const remove = useDeleteMonitorTask();
  const run = useRunMonitorTarget();
  const writing = useIsMutating({ mutationKey: monitorKeys.writes }) > 0;
  const manualRunning = useIsMutating({ mutationKey: monitorKeys.run }) > 0;
  const anyRunning = tasks.data?.some((task) => task.running) ?? false;
  const probeBusy = manualRunning || anyRunning;
  const [editing, setEditing] = useState<TaskView | 'new' | null>(null);
  const [deleting, setDeleting] = useState<TaskView | null>(null);
  const [history, setHistory] = useState<{ task: TaskView; target?: Target } | null>(null);
  const [sample, setSample] = useState<Sample | null>(null);
  const launchedTask = useRef<string | null>(null);
  const deletingTask = tasks.data?.find((task) => task.id === deleting?.id) ?? deleting;
  const editingTask = editing && editing !== 'new' ? tasks.data?.find((task) => task.id === editing.id) ?? editing : undefined;
  const historyTask = history ? tasks.data?.find((task) => task.id === history.task.id) ?? history.task : undefined;
  const deletingRunning = Boolean(deletingTask?.running || (deletingTask && run.isPending && run.variables?.id === deletingTask.id));
  const activeTask = tasks.data?.find((task) => task.running);
  const activeTarget = activeTask?.running_target ?? (!activeTask && run.isPending ? run.variables?.input.target : undefined);
  const activeTargetParts = activeTarget ? resolveTargetParts(activeTarget, catalog.data, activeTask) : null;
  const completedSample = run.data;
  const startProbe = (task: TaskView, target?: Target, mode?: ProbeMode) => {
    if (launchedTask.current || probeBusy || writing) return;
    launchedTask.current = task.id;
    run.reset();
    run.mutate({ id: task.id, input: { ...(target ? { target } : {}), ...(mode ? { mode } : {}) } }, {
      onSettled: () => { launchedTask.current = null; },
    });
  };

  return (
    <>
      <Header className='h-auto min-h-16'>
        <div className='flex min-w-0 w-full flex-wrap items-center justify-between gap-2'>
          <h1 className='flex min-w-0 items-center gap-2 text-lg font-bold tracking-tight'><Radar aria-hidden='true' />{text('AxonHub Monitor', 'AxonHub 监控')}</h1>
          <div className='flex flex-wrap gap-2'>
            <Button type='button' variant='outline' size='sm' disabled={catalog.isFetching || tasks.isFetching} onClick={() => { void catalog.refetch(); void tasks.refetch(); }}>
              <RefreshCw />{text('Refresh', '刷新')}
            </Button>
            <Button type='button' size='sm' disabled={!catalog.data || writing} onClick={() => setEditing('new')}><Plus />{text('Create task', '创建任务')}</Button>
          </div>
        </div>
      </Header>
      <Main className='min-w-0 space-y-3 py-4'>
        {catalog.isLoading && <p role='status' className='text-sm text-muted-foreground'>{text('Loading target catalog…', '正在加载目标目录…')}</p>}
        {catalog.error && <ErrorNotice error={catalog.error} onRetry={() => { void catalog.refetch(); }} />}
        {tasks.error && <ErrorNotice error={tasks.error} onRetry={() => { void tasks.refetch(); }} />}
        {toggle.error && <ErrorNotice error={toggle.error} />}
        {run.error && <ErrorNotice error={run.error} />}
        {probeBusy && (
          <div
            role='status'
            data-monitor-active-banner='true'
            className='flex min-w-0 flex-wrap items-center gap-x-6 gap-y-2 rounded-lg border border-sky-300/90 bg-sky-50/75 px-4 py-3.5 text-sky-950 shadow-2xs sm:px-5 dark:border-sky-800/80 dark:bg-sky-950/35 dark:text-sky-100'
          >
            <strong className='inline-flex items-center gap-2.5 text-base font-semibold sm:text-lg'>
              <Loader2 aria-hidden='true' className='size-5 shrink-0 text-sky-600 motion-safe:animate-spin dark:text-sky-400' />
              {text('One probe is active', '一个探针运行中')}
            </strong>
            {(activeTask || activeTargetParts) && (
              <div className='flex min-w-0 max-w-full flex-wrap items-center gap-x-4 gap-y-1.5 text-foreground [overflow-wrap:anywhere]'>
                {activeTask ? (
                  <span className='max-w-full rounded-md bg-sky-600/12 px-2.5 py-0.5 text-sm font-semibold text-sky-800 sm:text-base dark:bg-sky-400/20 dark:text-sky-200'>
                    {activeTask.name}
                  </span>
                ) : (
                  <span className='text-sm font-medium text-sky-800 dark:text-sky-200'>{text('Manual request target', '手动请求目标')}</span>
                )}
                {activeTargetParts && <>
                  <span className='min-w-0 max-w-full text-base font-semibold'>{activeTargetParts.channelName}</span>
                  <span className='min-w-0 max-w-full rounded-md bg-background/85 px-2.5 py-0.5 font-mono text-sm text-foreground/85 ring-1 ring-sky-300/70 dark:bg-background/50 dark:ring-sky-700/60'>
                    {activeTargetParts.model}
                  </span>
                </>}
              </div>
            )}
            <span className='text-sm text-sky-900/80 sm:ms-auto dark:text-sky-200/80'>
              {text('Run again after this probe. Edits and schedule changes apply next time.', '结束后可再测；编辑和调度开关下次生效。')}
            </span>
          </div>
        )}
        {completedSample && !run.isPending && <p role='status' className='flex flex-wrap items-center gap-x-2 text-xs text-muted-foreground'>
          {text('Manual result', '手动结果')}: {sampleOutcome(completedSample, text)}
          <Button type='button' size='sm' variant='link' className='h-auto p-0 text-xs' onClick={() => setSample(completedSample)}>{text('View full result', '查看完整结果')}</Button>
        </p>}
        {tasks.isLoading && <div role='status' aria-label={text('Loading monitor tasks', '正在加载监控任务')} className='space-y-4'>
          <p className='text-sm text-muted-foreground'>{text('Loading monitor tasks…', '正在加载监控任务…')}</p>
          <Skeleton className='h-48 w-full' /><Skeleton className='h-48 w-full' />
        </div>}
        {tasks.data && tasks.data.length === 0 && <Card>
          <CardHeader><CardTitle>{text('No monitor tasks', '暂无监控任务')}</CardTitle><CardDescription>{text('Create a task, add channel and model targets, then enable it when ready.', '创建任务并添加渠道与模型目标，确认后再启用。')}</CardDescription></CardHeader>
          <CardContent><Button type='button' disabled={!catalog.data || writing} onClick={() => setEditing('new')}><Plus />{text('Create task (starts OFF)', '创建任务（初始关闭）')}</Button></CardContent>
        </Card>}
        {tasks.data?.map((task) => <TaskCard
          key={task.id} task={task} catalog={catalog.data} probeBusy={probeBusy} writeBusy={writing}
          manualRunning={run.isPending && run.variables?.id === task.id}
          onToggle={(enabled) => {
            // Saving a task is safe while another request is active; the running request uses its captured input.
            if (writing) return;
            toggle.reset();
            toggle.mutate({ id: task.id, enabled }, {
              onSuccess: () => toast.success(enabled ? text('Scheduled probes enabled', '定时探针已启用') : text('Scheduled probes disabled', '定时探针已关闭')),
            });
          }}
          onEdit={() => setEditing(task)}
          onDelete={() => { remove.reset(); setDeleting(task); }}
          onRun={(target, mode) => startProbe(task, target, mode)}
          onHistory={(target) => setHistory({ task, target })}
          onSample={setSample}
        />)}
      </Main>
      {editing !== null && catalog.data && <TaskDialog
        key={editing === 'new' ? 'new' : editing.id} task={editing === 'new' ? undefined : editingTask}
        tasks={tasks.data}
        catalog={catalog.data} running={Boolean(editingTask?.running || (run.isPending && run.variables?.id === editingTask?.id))}
        onClose={() => setEditing(null)}
      />}
      <ConfirmDialog
        open={deleting !== null} onOpenChange={(open) => { if (!open && !remove.isPending) setDeleting(null); }}
        title={text('Delete monitor task?', '删除监控任务？')}
        desc={`${deleting?.name ?? ''} · ${text('This permanently removes the task and its retained probe history. Channel settings are not changed.', '将永久移除此任务及其保留的探针历史，不会改变渠道配置。')}`}
        cancelBtnText={text('Cancel', '取消')} confirmText={remove.isPending ? text('Deleting…', '删除中…') : text('Delete task', '删除任务')}
        destructive isLoading={remove.isPending} disabled={deletingRunning || writing}
        handleConfirm={() => {
          if (!deleting || deletingRunning || launchedTask.current === deleting.id || writing) return;
          remove.mutate(deleting.id, { onSuccess: () => { setDeleting(null); toast.success(text('Task deleted', '任务已删除')); } });
        }}
      >
        {remove.error && <ErrorNotice error={remove.error} />}
        {deletingRunning && <p role='alert' className='text-sm text-destructive'>{text('This task has an active probe. Its result must finish saving before this task can be deleted; other tasks are not blocked.', '此任务有探针运行中，结果保存后才能删除此任务；不影响其他任务。')}</p>}
      </ConfirmDialog>
      {history && historyTask && <HistoryDialog key={history.task.id} task={historyTask} catalog={catalog.data} initialTarget={history.target} onClose={() => setHistory(null)} />}
      {sample && <SampleDialog sample={sample} onClose={() => setSample(null)} />}
    </>
  );
}
