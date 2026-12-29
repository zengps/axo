import { ArrowRight, History as HistoryIcon, Loader2, Pencil, Play, Trash2 } from 'lucide-react';
import { cn } from '@/lib/utils';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card';
import { Switch } from '@/components/ui/switch';
import { targetKey, type Catalog, type ProbeMode, type Row, type Sample, type Target, type TaskView } from '../data/monitor';
import { formatLatency, modeLabel, percent, useMonitorText } from '../lib/labels';
import { taskQuestions } from '../lib/question-bank';
import { RecentSamples } from './shared';

export function TaskCard({ task, catalog, probeBusy, writeBusy, manualRunning = false, onToggle, onEdit, onDelete, onRun, onHistory, onSample }: {
  task: TaskView;
  catalog?: Catalog;
  probeBusy: boolean;
  writeBusy: boolean;
  manualRunning?: boolean;
  onToggle: (enabled: boolean) => void;
  onEdit: () => void;
  onDelete: () => void;
  onRun: (target?: Target, mode?: ProbeMode) => void;
  onHistory: (target?: Target) => void;
  onSample: (sample: Sample) => void;
}) {
  const { text } = useMonitorText();
  const running = task.running || manualRunning;
  const runBusy = probeBusy || writeBusy || running;
  const questions = taskQuestions(task);
  const canAnswer = questions.some((item) => item.enabled && item.question.trim() && item.answer.trim());
  // Use editor numbering (including disabled items) and only the server's per-target selection.
  const questionNumbers = questions.length > 1
    ? new Map(questions.flatMap((item, index) => item.enabled ? [[item.id, index + 1] as const] : []))
    : undefined;
  // Only the server can report the captured target or successor of an active request.
  const nextTarget = manualRunning && !task.running ? undefined : task.next_target;
  const deleteReason = running ? text('This task has an active probe. Delete after its result is saved.', '此任务有探针运行中，请等待结果保存后删除。') : undefined;

  return (
    <Card
      data-monitor-task-running={running ? 'true' : undefined}
      className={cn(
        'min-w-0 gap-0 overflow-hidden py-0 transition-[border-color,box-shadow]',
        running && 'border-sky-400/90 ring-1 ring-sky-400/25 shadow-sm dark:border-sky-500/75 dark:ring-sky-500/25'
      )}
    >
      <CardHeader className={cn('gap-3 px-4 py-4 sm:px-5', running && 'bg-sky-50/75 dark:bg-sky-950/30')}>
        <div className='flex flex-wrap items-center justify-between gap-x-4 gap-y-3'>
          <div className='flex min-w-0 flex-wrap items-center gap-x-4 gap-y-2'>
            <CardTitle className='min-w-0 max-w-full break-words text-lg font-bold tracking-tight leading-snug sm:text-xl'>
              {task.name}
            </CardTitle>
            <div className='flex flex-wrap items-center gap-2'>
              {running && (
                <Badge
                  data-monitor-group-running='true'
                  className='border-sky-600/20 bg-sky-600 px-2.5 py-0.5 text-xs font-semibold text-white shadow-xs ring-2 ring-sky-500/20 dark:bg-sky-500 dark:text-slate-950 dark:ring-sky-400/25'
                >
                  <Loader2 aria-hidden='true' className='size-3 animate-spin' />
                  {text('Probing now', '正在测试')}
                </Badge>
              )}
              <Badge
                variant='outline'
                className={cn(
                  'px-2.5 py-0.5 text-xs font-medium',
                  task.enabled
                    ? 'border-emerald-500/35 bg-emerald-500/12 text-emerald-700 dark:border-emerald-500/40 dark:bg-emerald-500/20 dark:text-emerald-300'
                    : 'border-border bg-muted/60 text-muted-foreground'
                )}
              >
                <span
                  aria-hidden='true'
                  className={cn('size-1.5 rounded-full', task.enabled ? 'bg-emerald-500' : 'bg-muted-foreground/50')}
                />
                {task.enabled ? text('Scheduling ON', '调度开启') : text('Scheduling OFF', '调度关闭')}
              </Badge>
              <Badge
                variant='outline'
                className='border-border/80 bg-background/80 px-2.5 py-0.5 text-xs font-normal text-muted-foreground'
              >
                {modeLabel(task.mode, text)}
              </Badge>
            </div>
          </div>
          <div className='flex flex-wrap items-center gap-2'>
            <label className='flex items-center gap-1.5 text-xs'>
              <span>{text('Schedule', '调度')}</span>
              <Switch checked={task.enabled} disabled={writeBusy} aria-label={text(`Enable scheduled probes for ${task.name}`, `启用 ${task.name} 的定时探针`)} onCheckedChange={onToggle} />
            </label>
            <Button type='button' size='sm' variant='outline' disabled={!catalog || writeBusy} onClick={onEdit}><Pencil />{text('Edit', '编辑')}</Button>
            <Button type='button' size='sm' variant='ghost' onClick={() => onHistory()}><HistoryIcon />{text('History', '历史')}</Button>
            <Button type='button' size='sm' variant='ghost' disabled={writeBusy || running} title={deleteReason} aria-label={deleteReason ? `${text('Delete', '删除')} · ${deleteReason}` : undefined} onClick={onDelete}><Trash2 />{text('Delete', '删除')}</Button>
            <Button type='button' size='sm' disabled={runBusy || !task.next_target || (task.mode === 'iq' && !canAnswer)} aria-label={`${text('Run next target', '运行下个目标')} · ${modeLabel(task.mode, text)}`} onClick={() => onRun()}><Play />{text('Run next', '运行下个')}</Button>
          </div>
        </div>
      </CardHeader>
      <CardContent className='divide-y border-t px-0'>
        {task.rows.map((row, index) => <TargetRow
          key={targetKey(row.target)} task={task} row={row} index={index} probeBusy={runBusy} canAnswer={canAnswer} nextTarget={nextTarget}
          nextQuestion={row.next_question_id ? questionNumbers?.get(row.next_question_id) : undefined}
          onRun={(mode) => onRun(row.target, mode)} onHistory={() => onHistory(row.target)} onSample={onSample}
        />)}
      </CardContent>
    </Card>
  );
}

function TargetRow({ task, row, index, probeBusy, canAnswer, nextTarget, nextQuestion, onRun, onHistory, onSample }: {
  task: TaskView;
  row: Row;
  index: number;
  probeBusy: boolean;
  canAnswer: boolean;
  nextTarget?: Target;
  nextQuestion?: number;
  onRun: (mode: ProbeMode) => void;
  onHistory: () => void;
  onSample: (sample: Sample) => void;
}) {
  const { text, locale } = useMonitorText();
  const active = task.running && task.running_target && targetKey(task.running_target) === targetKey(row.target);
  const next = nextTarget && targetKey(nextTarget) === targetKey(row.target);
  return (
    <section
      data-monitor-row-state={active ? 'active' : next ? 'next' : 'idle'}
      className={cn(
        'relative grid min-w-0 items-start gap-x-4 gap-y-3 px-4 py-3.5 transition-colors sm:px-5 lg:grid-cols-[repeat(4,minmax(0,1fr))_minmax(0,2fr)]',
        active &&
          'bg-sky-50/75 before:pointer-events-none before:absolute before:inset-y-0 before:left-0 before:w-1 before:bg-sky-500 dark:bg-sky-950/30',
        !active &&
          next &&
          'bg-indigo-50/50 before:pointer-events-none before:absolute before:inset-y-0 before:left-0 before:w-1 before:bg-indigo-500/80 dark:bg-indigo-950/20'
      )}
    >
      <h3 className='flex min-w-0 flex-wrap items-center gap-x-2.5 gap-y-1.5 text-sm font-semibold [overflow-wrap:anywhere] lg:col-span-3 lg:pt-0.5'>
        <span
          className={cn(
            'inline-flex h-5 min-w-6 shrink-0 items-center justify-center rounded-full px-1.5 text-[11px] font-semibold tabular-nums',
            active
              ? 'bg-sky-600 text-white dark:bg-sky-500 dark:text-slate-950'
              : next
                ? 'bg-indigo-600 text-white dark:bg-indigo-500 dark:text-white'
                : 'bg-muted/80 text-muted-foreground'
          )}
        >
          {index + 1}
        </span>
        <span className='min-w-0 text-[15px] font-semibold text-foreground'>{row.channel_name}</span>
        <span className='inline-flex max-w-full items-center rounded-md bg-muted/65 px-2 py-0.5 font-mono text-xs font-normal text-muted-foreground break-all'>
          {row.target.model}
        </span>
        {active && (
          <Badge
            data-monitor-row-active='true'
            className='border-sky-600/20 bg-sky-600 px-2.5 py-0.5 text-xs font-semibold text-white shadow-2xs dark:bg-sky-500 dark:text-slate-950'
          >
            <Loader2 aria-hidden='true' className='size-3 animate-spin' />
            {text('Probing now', '正在测试')}
          </Badge>
        )}
        {next && (
          <Badge
            data-monitor-row-next='true'
            className='border-indigo-300/90 bg-indigo-100 px-2.5 py-0.5 text-xs font-semibold text-indigo-800 shadow-2xs dark:border-indigo-400/50 dark:bg-indigo-500/25 dark:text-indigo-200'
          >
            <ArrowRight aria-hidden='true' className='size-3' />
            {text('Next', '下个')}
          </Badge>
        )}
      </h3>
      <div className='flex min-w-0 flex-wrap items-center justify-between gap-x-3 gap-y-2 lg:col-span-2'>
        <div className='flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs font-normal text-muted-foreground'>
          <span className={cn(!row.channel_enabled && 'text-amber-700 dark:text-amber-300')}>
            {row.channel_enabled ? text('Route ON', '路由启用') : text('Route OFF', '路由停用')}
          </span>
          {nextQuestion !== undefined && (
            <span className='rounded bg-muted/55 px-1.5 py-0.5 text-[11px] font-medium text-foreground/75'>
              {text(`Next question: ${nextQuestion}`, `下一题：第 ${nextQuestion} 题`)}
            </span>
          )}
          {!row.available && <span className='font-medium text-destructive'>{row.credential_disabled ? text('Credential disabled; no request sent', '凭据已停用，不会发送请求') : text('Configuration unavailable', '配置不可用')}</span>}
        </div>
        <div className='flex min-w-0 flex-wrap gap-1 lg:ml-auto'>
          <Button type='button' size='sm' variant='outline' disabled={probeBusy || !row.available} onClick={() => onRun('basic')}><Play />{modeLabel('basic', text)}</Button>
          <Button type='button' size='sm' variant='outline' disabled={probeBusy || !row.available || !canAnswer} title={!canAnswer ? text('Save at least one enabled question and answer first.', '请先保存至少一道已启用的问题及答案。') : undefined} onClick={() => onRun('iq')}><Play />{modeLabel('iq', text)}</Button>
          <Button type='button' size='sm' variant='ghost' onClick={onHistory}><HistoryIcon />{text('History', '历史')}</Button>
        </div>
      </div>
      <dl className='grid min-w-0 grid-cols-2 gap-x-4 gap-y-2 text-xs sm:grid-cols-4 lg:col-span-4 lg:grid-cols-subgrid'>
          <div><dt className='text-muted-foreground'>{text('24h samples', '24 小时样本')}</dt><dd className='font-semibold'>{row.history.total.toLocaleString(locale)}</dd></div>
          <div><dt className='text-muted-foreground'>{text('24h success', '24 小时成功率')}</dt><dd className='font-semibold'>{row.history.total ? percent(row.history.success_rate) : '—'}</dd></div>
          <div><dt className='text-muted-foreground'>{text('24h avg. latency', '24 小时平均延迟')}</dt><dd className='font-semibold'>{row.history.total && row.history.success_rate > 0 ? formatLatency(row.history.average_latency_ms, locale) : '—'}</dd></div>
          <div><dt className='text-muted-foreground'>{text('24h answer accuracy', '24 小时答题准确率')}</dt><dd className='font-semibold'>{row.history.iq_total ? percent(row.history.iq_success_rate) : '—'} <span className='font-normal text-muted-foreground'>({row.history.iq_total.toLocaleString(locale)})</span></dd></div>
      </dl>
      <div className='min-w-0 w-full max-w-sm lg:col-start-5 lg:max-w-none'><RecentSamples row={row} onSample={onSample} /></div>
      {row.configuration_error && <details className='text-xs text-destructive lg:col-span-full'>
        <summary className='cursor-pointer'>{text('Configuration error details', '配置错误详情')}</summary>
        <p className='mt-1 whitespace-pre-wrap break-words'>{row.configuration_error}</p>
      </details>}
    </section>
  );
}
