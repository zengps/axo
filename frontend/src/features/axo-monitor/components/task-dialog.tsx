import { useEffect, useId, useState, type FormEvent } from 'react';
import { useIsMutating } from '@tanstack/react-query';
import { toast } from 'sonner';
import { cn } from '@/lib/utils';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Switch } from '@/components/ui/switch';
import { monitorKeys, taskInput, targetKey, useSaveMonitorTask, type Catalog, type MonitorQuestion, type TaskInput, type TaskView } from '../data/monitor';
import { hourLabel, modeLabel, useMonitorText } from '../lib/labels';
import { prepareSharedTaskSubmission, questionsEqual, resolveSharedQuestions, type QuestionIssue } from '../lib/question-bank';
import { QuestionBankEditor } from './question-bank-editor';
import { ErrorNotice } from './shared';
import { TargetPicker } from './monitor-picker';

const hours = Array.from({ length: 24 }, (_, hour) => hour);
const weekdays = [
  ['Monday', '周一'],
  ['Tuesday', '周二'],
  ['Wednesday', '周三'],
  ['Thursday', '周四'],
  ['Friday', '周五'],
  ['Saturday', '周六'],
  ['Sunday', '周日'],
];

export function TaskDialog({
  task,
  tasks,
  catalog,
  running,
  onClose,
}: {
  task?: TaskView;
  tasks?: TaskView[];
  catalog: Catalog;
  running: boolean;
  onClose: () => void;
}) {
  const { text } = useMonitorText();
  const id = useId();
  const [initialBankState] = useState(() => resolveSharedQuestions(catalog, task));
  const [input, setInput] = useState<TaskInput>(() => {
    if (task) return taskInput(task);
    return {
      name: '',
      targets: [],
      interval_minutes: 60,
      enabled: false,
      mode: 'basic',
      weekdays: 0,
      start_hour: 0,
      end_hour: 0,
      question: '',
      answer: '',
    };
  });
  const [initial] = useState(input);
  const [baseBank, setBaseBank] = useState<MonitorQuestion[]>(initialBankState.questions);
  const [baseBankRevision, setBaseBankRevision] = useState<string | undefined>(initialBankState.revision);
  const [seededFromDefaults, setSeededFromDefaults] = useState<boolean>(initialBankState.seededFromDefaults);
  const [draftQuestions, setDraftQuestions] = useState<MonitorQuestion[]>(initialBankState.questions);
  const [interval, setInterval] = useState(String(input.interval_minutes));
  const [validationError, setValidationError] = useState<string | null>(null);
  const [openQuestion, setOpenQuestion] = useState<string | null>(null);
  const [questionIssue, setQuestionIssue] = useState<QuestionIssue | null>(null);
  const save = useSaveMonitorTask();
  const writing = useIsMutating({ mutationKey: monitorKeys.writes }) > 0;
  // A running request keeps its captured task; edits are saved for subsequent probes.
  const disabled = save.isPending || writing;
  const bankDirty = !questionsEqual(draftQuestions, baseBank);
  const latestServerBank = resolveSharedQuestions(catalog, task ?? tasks?.[0], baseBankRevision);
  const latestBankRevision = latestServerBank.revision;
  const bankStale = bankDirty && Boolean(latestBankRevision && baseBankRevision && latestBankRevision !== baseBankRevision);

  useEffect(() => {
    if (bankDirty || !latestBankRevision || latestBankRevision === baseBankRevision) return;
    setBaseBank(latestServerBank.questions);
    setDraftQuestions(latestServerBank.questions);
    setBaseBankRevision(latestBankRevision);
    setSeededFromDefaults(latestServerBank.seededFromDefaults);
  }, [bankDirty, baseBankRevision, latestBankRevision, latestServerBank.questions, latestServerBank.seededFromDefaults]);

  const reloadLatestBank = () => {
    setBaseBank(latestServerBank.questions);
    setDraftQuestions(latestServerBank.questions);
    setBaseBankRevision(latestBankRevision);
    setSeededFromDefaults(latestServerBank.seededFromDefaults);
    setOpenQuestion(null);
    setQuestionIssue(null);
    save.reset();
  };

  const update = <K extends keyof TaskInput>(key: K, value: TaskInput[K]) => {
    setInput((current) => ({ ...current, [key]: value }));
  };
  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (disabled) return;
    setValidationError(null);
    setQuestionIssue(null);
    save.reset();
    const name = input.name.trim();
    const intervalMinutes = Number(interval);
    const onSuccess = () => {
      toast.success(task ? text('Task updated', '任务已更新') : text('Task created — scheduling is off', '任务已创建，调度保持关闭'));
      onClose();
    };
    // Editor updates are immutable: a changed target list or question bank
    // must go through the full validation below, even when pausing.
    if (task && !bankDirty && input.enabled !== initial.enabled && intervalMinutes === initial.interval_minutes &&
        (Object.keys(input) as (keyof TaskInput)[]).every((key) => key === 'enabled' || input[key] === initial[key])) {
      save.mutate({ id: task.id, enabled: input.enabled }, { onSuccess });
      return;
    }
    const encoder = new TextEncoder();
    if (!name || encoder.encode(name).length > 200) {
      setValidationError(text('Task name must contain 1–200 UTF-8 bytes.', '任务名称须为 1–200 个 UTF-8 字节。'));
      return;
    }
    if (!Number.isInteger(intervalMinutes) || intervalMinutes < 1 || intervalMinutes > 1440) {
      setValidationError(text('Interval must be a whole number from 1 to 1440 minutes.', '间隔须为 1–1440 分钟的整数。'));
      return;
    }
    if (input.targets.length === 0 || input.targets.length > 200) {
      setValidationError(text('Add 1–200 explicit targets.', '请添加 1–200 个明确目标。'));
      return;
    }
    if (new Set(input.targets.map(targetKey)).size !== input.targets.length) {
      setValidationError(text('Remove duplicate targets.', '请移除重复目标。'));
      return;
    }
    const missing = input.targets.some((target) => {
      const channel = catalog.channels.find((item) => item.id === target.channel_id);
      return !channel || !channel.models.includes(target.model) || !channel.credentials.some((item) => item.id === target.credential_id);
    });
    if (missing) {
      setValidationError(
        text('A target is no longer configured. Replace or remove it before saving.', '部分目标的配置已缺失，请替换或移除后保存。')
      );
      return;
    }
    if (bankStale) {
      setQuestionIssue({
        message: text(
          'The shared question bank was updated elsewhere. Load the latest bank before saving question edits.',
          '共用题库已在别处更新，请载入最新题库后再保存题目修改。'
        ),
      });
      requestAnimationFrame(() => document.getElementById(`${id}-bank-error`)?.focus());
      return;
    }
    const otherIQTaskNames = (tasks ?? [])
      .filter((item) => item.id !== task?.id && item.mode === 'iq')
      .map((item) => item.name);
    const prepared = prepareSharedTaskSubmission(
      {
        input,
        name,
        intervalMinutes,
        isEdit: Boolean(task),
        draftQuestions,
        bankDirty,
        seededFromDefaults,
        baseBankRevision,
        otherIQTaskNames,
      },
      text
    );
    if ('issue' in prepared) {
      const { index, field } = prepared.issue;
      setQuestionIssue(prepared.issue);
      if (index !== undefined) setOpenQuestion(draftQuestions[index]?.id ?? null);
      requestAnimationFrame(() => document.getElementById(field ? `${id}-${field}-${index}` : `${id}-bank-error`)?.focus());
      return;
    }
    save.mutate({ id: task?.id, input: prepared.payload }, { onSuccess });
  };

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !save.isPending) onClose();
      }}
    >
      <DialogContent
        className='min-w-0 grid-cols-1 gap-3 p-4 sm:max-w-4xl sm:p-5'
        showCloseButton={!save.isPending}
        onEscapeKeyDown={(event) => {
          // Radix handles Escape during capture, before the picker's local handler.
          if (
            save.isPending ||
            (event.target instanceof Element &&
              (event.target.closest('[data-monitor-target-picker-open="true"]') ||
                event.target.closest('[data-dragging="true"]')))
          )
            event.preventDefault();
        }}
      >
        <DialogHeader className='gap-1.5 pr-6'>
          <DialogTitle>{task ? text('Edit monitor task', '编辑监控任务') : text('Create monitor task', '创建监控任务')}</DialogTitle>
          <DialogDescription className='sr-only'>{text('Edit targets, scheduling and questions, then save your changes.', '设置目标、调度和题库后保存。')}</DialogDescription>
        </DialogHeader>
        <form onSubmit={submit} className='min-w-0 space-y-3'>
          <fieldset disabled={disabled} className='min-w-0 space-y-3'>
            <section aria-labelledby={`${id}-settings`} className='bg-muted/20 space-y-3 rounded-lg border p-3'>
              <h3 id={`${id}-settings`} className='text-sm font-semibold'>
                {text('Task settings', '任务设置')}
              </h3>
              <div className='grid gap-3 sm:grid-cols-[minmax(0,1fr)_12rem]'>
                <div className='space-y-1.5'>
                  <Label htmlFor={`${id}-name`}>{text('Task name', '任务名称')}</Label>
                  <Input
                    id={`${id}-name`}
                    value={input.name}
                    required
                    maxLength={200}
                    onChange={(event) => update('name', event.target.value)}
                  />
                </div>
                <div className='space-y-1.5'>
                  <Label htmlFor={`${id}-interval`}>{text('Cycle interval (minutes)', '轮转周期（分钟）')}</Label>
                  <Input
                    id={`${id}-interval`}
                    type='number'
                    min={1}
                    max={1440}
                    step={1}
                    required
                    value={interval}
                    onChange={(event) => setInterval(event.target.value)}
                  />
                </div>
              </div>
              <div className='flex items-start justify-between gap-3 border-t pt-3'>
                <div className='space-y-1.5'>
                  <Label htmlFor={`${id}-enabled`}>{text('Enable scheduled probes', '启用定时探针')}</Label>
                  <p className='text-muted-foreground text-xs leading-relaxed'>
                    {task
                      ? text(
                          'Changing this switch intentionally starts or stops scheduling after saving. Manual probes do not arm the task.',
                          '更改此开关并保存后，才会启停定时调度；手动探针不会启用调度。'
                        )
                      : text(
                          'New tasks are always created OFF. Review the targets, then enable scheduling separately on the task card.',
                          '新任务始终以关闭状态创建。检查目标后，在任务卡片中单独启用调度。'
                        )}
                  </p>
                </div>
                <div className='flex shrink-0 items-center gap-2'>
                  <Badge variant={task && input.enabled ? 'default' : 'outline'}>
                    {task && input.enabled ? text('ON', '开启') : text('OFF', '关闭')}
                  </Badge>
                  <Switch
                    id={`${id}-enabled`}
                    checked={task ? input.enabled : false}
                    disabled={!task || disabled}
                    onCheckedChange={(checked) => update('enabled', checked)}
                  />
                </div>
              </div>
            </section>
            <TargetPicker
              catalog={catalog}
              targets={input.targets}
              disabled={disabled}
              onChange={(targets) => update('targets', targets)}
            />
            <section
              aria-labelledby={`${id}-schedule`}
              className='space-y-3 rounded-lg border border-emerald-200/70 bg-emerald-50/30 p-3 dark:border-emerald-900/60 dark:bg-emerald-950/15'
            >
              <div className='flex flex-wrap items-center justify-between gap-2'>
                <h3 id={`${id}-schedule`} className='text-sm font-semibold'>
                  {text('Schedule window', '调度时间窗')}
                </h3>
                <Badge variant='outline'>{catalog.timezone}</Badge>
              </div>
              <div
                role='group'
                aria-label={text('Active weekdays', '运行星期')}
                aria-describedby={`${id}-weekdays-help`}
                className='flex flex-wrap gap-2'
              >
                <Button
                  type='button'
                  variant='outline'
                  size='sm'
                  disabled={disabled}
                  aria-pressed={input.weekdays === 0}
                  className={cn(
                    input.weekdays === 0 &&
                      'border-emerald-600 bg-emerald-600 text-white hover:bg-emerald-700 hover:text-white dark:border-emerald-600 dark:bg-emerald-600 dark:hover:bg-emerald-700'
                  )}
                  onClick={() => update('weekdays', 0)}
                >
                  {text('Every day', '每天')}
                </Button>
                <span aria-hidden='true' className='mx-0.5 self-stretch border-l border-emerald-200 dark:border-emerald-900' />
                {weekdays.map(([english, chinese], day) => {
                  const selected = input.weekdays === 0 || (input.weekdays & (1 << day)) !== 0;
                  return (
                    <Button
                      key={day}
                      type='button'
                      variant='outline'
                      size='sm'
                      disabled={disabled}
                      aria-pressed={selected}
                      className={cn(
                        selected &&
                          'border-emerald-600 bg-emerald-600 text-white hover:bg-emerald-700 hover:text-white dark:border-emerald-600 dark:bg-emerald-600 dark:hover:bg-emerald-700'
                      )}
                      onClick={() => {
                        const mask = input.weekdays === 0 ? 127 : input.weekdays;
                        update('weekdays', selected ? mask & ~(1 << day) : mask | (1 << day));
                      }}
                    >
                      {text(english, chinese)}
                    </Button>
                  );
                })}
              </div>
              <p id={`${id}-weekdays-help`} className='text-muted-foreground text-xs'>
                {text(
                  'No weekday restrictions (mask 0) means every day. Clearing the final selected weekday also returns to every day.',
                  '无星期限制（掩码 0）表示每天；取消最后一个已选星期也会恢复为每天。'
                )}
              </p>
              <div className='grid gap-3 sm:grid-cols-2'>
                <div className='space-y-1.5'>
                  <Label htmlFor={`${id}-start`}>{text('Start hour (inclusive)', '开始小时（含）')}</Label>
                  <Select
                    value={String(input.start_hour)}
                    disabled={disabled}
                    onValueChange={(value) => update('start_hour', Number(value))}
                  >
                    <SelectTrigger id={`${id}-start`} className='w-full'>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {hours.map((hour) => (
                        <SelectItem key={hour} value={String(hour)}>
                          {hourLabel(hour)}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
                <div className='space-y-1.5'>
                  <Label htmlFor={`${id}-end`}>{text('End hour (exclusive)', '结束小时（不含）')}</Label>
                  <Select value={String(input.end_hour)} disabled={disabled} onValueChange={(value) => update('end_hour', Number(value))}>
                    <SelectTrigger id={`${id}-end`} className='w-full'>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {hours.map((hour) => (
                        <SelectItem key={hour} value={String(hour)}>
                          {hourLabel(hour)}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
              </div>
              <p className='text-muted-foreground text-xs leading-relaxed'>
                {text(
                  'Equal start/end means a full day. Overnight windows belong to their starting weekday. The server timezone above governs the window.',
                  '开始等于结束表示全天；跨午夜的时间窗归属开始的星期。时间窗以以上服务器时区为准。'
                )}
              </p>
            </section>
            <section
              aria-labelledby={`${id}-mode`}
              className='space-y-3 rounded-lg border border-violet-200/70 bg-violet-50/30 p-3 dark:border-violet-900/60 dark:bg-violet-950/15'
            >
              <h3 id={`${id}-mode`} className='text-sm font-semibold'>
                {text('Scheduled/default probe mode', '定时／默认探针模式')}
              </h3>
              <div role='group' aria-labelledby={`${id}-mode`} className='grid gap-2 sm:grid-cols-2'>
                <Button
                  type='button'
                  variant='outline'
                  disabled={disabled}
                  aria-pressed={input.mode === 'basic'}
                  className={cn(
                    'h-auto justify-start px-3 py-2.5 text-left whitespace-normal',
                    input.mode === 'basic' &&
                      'border-sky-400 bg-sky-100 text-sky-900 hover:bg-sky-200 hover:text-sky-900 dark:border-sky-700 dark:bg-sky-950 dark:text-sky-100 dark:hover:bg-sky-900'
                  )}
                  onClick={() => { update('mode', 'basic'); setQuestionIssue(null); }}
                >
                  {modeLabel('basic', text)}
                </Button>
                <Button
                  type='button'
                  variant='outline'
                  disabled={disabled}
                  aria-pressed={input.mode === 'iq'}
                  className={cn(
                    'h-auto justify-start px-3 py-2.5 text-left whitespace-normal',
                    input.mode === 'iq' &&
                      'border-violet-400 bg-violet-100 text-violet-900 hover:bg-violet-200 hover:text-violet-900 dark:border-violet-700 dark:bg-violet-950 dark:text-violet-100 dark:hover:bg-violet-900'
                  )}
                  onClick={() => { update('mode', 'iq'); setQuestionIssue(null); }}
                >
                  {modeLabel('iq', text)}
                </Button>
              </div>
              <p className='text-muted-foreground text-xs leading-relaxed'>
                {input.mode === 'iq'
                  ? text('Compares each reply with the expected answer for that question.', '将回复与本题的预期答案比对。')
                  : text('Checks for a usable reply. Saved questions are kept; their order does not advance.', '检查能否收到有效回复；保留题库，不推进答题顺序。')}
              </p>
              <QuestionBankEditor
                id={id} questions={draftQuestions} openQuestion={openQuestion} onOpenQuestion={setOpenQuestion}
                disabled={disabled} issue={questionIssue} catalog={catalog}
                stale={bankStale} onReloadLatest={reloadLatestBank}
                onChange={(next) => { setQuestionIssue(null); setDraftQuestions(next); }}
              />
            </section>
          </fieldset>
          {(bankDirty || seededFromDefaults) && (
            <p role='status' data-monitor-shared-bank-notice='true' className='text-muted-foreground text-xs'>
              {text(
                'Saving updates the shared question bank for all monitor tasks on this instance.',
                '保存后，题库改动将同步应用到本实例全部监控任务。'
              )}
            </p>
          )}
          {running && (
            <p role='status' className='text-muted-foreground text-sm'>
              {text('A probe is active. Saving is allowed; this edit applies after the captured probe finishes.', '当前有探针运行中，可以保存；本次修改将在已捕获的探针完成后用于后续探测。')}
            </p>
          )}
          {validationError && (
            <p role='alert' className='text-destructive text-sm whitespace-pre-wrap'>
              {validationError}
            </p>
          )}
          {save.error && <ErrorNotice error={save.error} />}
          <DialogFooter className='border-t pt-3'>
            <Button type='button' variant='outline' disabled={save.isPending} onClick={onClose}>
              {text('Cancel', '取消')}
            </Button>
            <Button type='submit' disabled={disabled} className='bg-emerald-600 text-white hover:bg-emerald-700'>
              {save.isPending
                ? text('Saving…', '保存中…')
                : task
                  ? text('Save changes', '保存修改')
                  : text('Create task (OFF)', '创建任务（关闭）')}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
