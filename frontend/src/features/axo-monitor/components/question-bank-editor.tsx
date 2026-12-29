import { ArrowDown, ArrowUp, ChevronDown, Plus, Trash2 } from 'lucide-react';
import { cn } from '@/lib/utils';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Switch } from '@/components/ui/switch';
import { Textarea } from '@/components/ui/textarea';
import type { Catalog, MonitorQuestion } from '../data/monitor';
import { useMonitorText } from '../lib/labels';
import { defaultCandyTitle, maxQuestions, newQuestion, questionDisplayTitle, type QuestionIssue } from '../lib/question-bank';

type Props = {
  id: string;
  questions: MonitorQuestion[];
  openQuestion: string | null;
  onOpenQuestion: (id: string | null) => void;
  onChange: (questions: MonitorQuestion[]) => void;
  catalog: Catalog;
  disabled: boolean;
  issue: QuestionIssue | null;
  stale?: boolean;
  onReloadLatest?: () => void;
};

// All changes stay in the task dialog's draft, including removal and reordering.
export function QuestionBankEditor({
  id, questions, openQuestion, onOpenQuestion, onChange, catalog, disabled, issue, stale = false, onReloadLatest,
}: Props) {
  const { text } = useMonitorText();
  const focus = (control: string) => requestAnimationFrame(() => document.getElementById(`${id}-${control}`)?.focus());
  const update = (index: number, patch: Partial<Omit<MonitorQuestion, 'id'>>) => {
    onChange(questions.map((item, i) => i === index ? { ...item, ...patch } : item));
  };
  const add = () => {
    const item = newQuestion();
    onChange([...questions, item]);
    onOpenQuestion(item.id);
    focus(`title-${questions.length}`);
  };
  const remove = (index: number) => {
    const next = questions.filter((_, i) => i !== index);
    const neighbor = Math.min(index, next.length - 1);
    if (questions[index].id === openQuestion) onOpenQuestion(next[neighbor]?.id ?? null);
    onChange(next);
    focus(neighbor < 0 ? 'add-question' : `edit-${neighbor}`);
  };
  const move = (index: number, step: -1 | 1) => {
    const to = index + step;
    const next = [...questions];
    [next[index], next[to]] = [next[to], next[index]];
    onChange(next);
    // Keep keyboard focus on the moved item, even if its arrow is now disabled.
    const arrow = step === -1 ? 'up' : 'down';
    focus(`${to + step < 0 || to + step >= next.length ? 'edit' : arrow}-${to}`);
  };
  return (
    <section aria-labelledby={`${id}-bank-title`} className='min-w-0 space-y-2 border-t pt-3'>
      <div className='flex flex-wrap items-center justify-between gap-2'>
        <h4 id={`${id}-bank-title`} className='text-sm font-semibold'>{text('Shared question bank', '共用题库')}</h4>
        <div className='flex items-center gap-2'>
          <span className='text-muted-foreground text-xs tabular-nums'>{questions.length}/{maxQuestions}</span>
          <Button id={`${id}-add-question`} type='button' variant='outline' size='sm' disabled={disabled || questions.length >= maxQuestions} onClick={add}>
            <Plus aria-hidden='true' />{text('Add question', '添加题目')}
          </Button>
        </div>
      </div>
      <p className='text-muted-foreground text-xs'>
        {text(
          'Shared by all monitor tasks on this instance. Adding, editing, toggling, reordering, or deleting applies to every task on save; each target keeps its own rotation.',
          '同实例全部监控任务共用此题库；增删改、排序和开关保存后同步生效，各目标轮转进度独立。'
        )}
      </p>
      {stale && (
        <div role='alert' className='flex flex-wrap items-center justify-between gap-2 rounded-md border border-amber-400/70 bg-amber-50/70 px-3 py-2 text-xs text-amber-950 dark:border-amber-700/70 dark:bg-amber-950/35 dark:text-amber-100'>
          <span>
            {text(
              'The shared question bank was updated elsewhere. Load the latest bank before saving question edits.',
              '共用题库已在别处更新，请载入最新题库后再保存题目修改。'
            )}
          </span>
          {onReloadLatest && (
            <Button type='button' variant='outline' size='sm' disabled={disabled} onClick={onReloadLatest}>
              {text('Load latest bank', '载入最新题库')}
            </Button>
          )}
        </div>
      )}
      {issue && <p id={`${id}-bank-error`} role='alert' tabIndex={-1} className='text-destructive text-sm'>{issue.message}</p>}
      {questions.length === 0 ? <p className='text-muted-foreground rounded-md border border-dashed p-3 text-sm'>{text('No questions yet.', '尚无题目。')}</p> : (
        <ol className='space-y-1.5'>
          {questions.map((item, index) => {
            const n = index + 1;
            const open = item.id === openQuestion;
            const panel = `${id}-pair-${index}`;
            const up = text(`Move question ${n} up`, `上移第 ${n} 题`);
            const down = text(`Move question ${n} down`, `下移第 ${n} 题`);
            const removeLabel = text(`Remove question ${n}`, `移除第 ${n} 题`);
            const invalid = issue?.index === index ? issue.field : undefined;
            return (
              <li key={item.id} className='bg-background min-w-0 rounded-md border'>
                <div className='flex min-w-0 flex-wrap items-center justify-between gap-x-2 gap-y-1 p-1.5'>
                  <Button
                    id={`${id}-edit-${index}`} type='button' variant='ghost' size='sm'
                    className='min-w-0 flex-1 basis-36 justify-start gap-1.5 px-1.5 text-left'
                    disabled={disabled} aria-label={text(`Edit question ${n}`, `编辑第 ${n} 题`)}
                    aria-controls={panel} aria-expanded={open} onClick={() => onOpenQuestion(open ? null : item.id)}
                  >
                    <ChevronDown aria-hidden='true' className={cn('transition-transform', !open && '-rotate-90')} />
                    <span className='shrink-0 tabular-nums'>{n}.</span>
                    <span className='truncate font-normal'>{questionDisplayTitle(item, catalog, text)}</span>
                  </Button>
                  <div className='ml-auto flex items-center gap-0.5'>
                    <label className='mr-1 flex items-center gap-1.5 text-xs'>
                      {item.enabled ? text('On', '开启') : text('Off', '关闭')}
                      <Switch checked={item.enabled} disabled={disabled} aria-label={text(`Enable question ${n}`, `启用第 ${n} 题`)} onCheckedChange={(enabled) => update(index, { enabled })} />
                    </label>
                    <Button id={`${id}-up-${index}`} type='button' size='icon-sm' variant='ghost' aria-label={up} title={up} disabled={disabled || index === 0} onClick={() => move(index, -1)}><ArrowUp aria-hidden='true' /></Button>
                    <Button id={`${id}-down-${index}`} type='button' size='icon-sm' variant='ghost' aria-label={down} title={down} disabled={disabled || n === questions.length} onClick={() => move(index, 1)}><ArrowDown aria-hidden='true' /></Button>
                    <Button type='button' size='icon-sm' variant='ghost' aria-label={removeLabel} title={removeLabel} disabled={disabled} onClick={() => remove(index)}><Trash2 aria-hidden='true' /></Button>
                  </div>
                </div>
                <div id={panel} hidden={!open}>
                  {open && <div className='space-y-2 border-t p-2.5'>
                    <div className='min-w-0 space-y-1.5'>
                      <Label htmlFor={`${id}-title-${index}`}>{text('Title', '标题')}</Label>
                      <Input
                        id={`${id}-title-${index}`} value={item.title ?? ''} disabled={disabled}
                        placeholder={text('Optional title (defaults to question summary)', '选填，例如：糖果题（留空则显示问题摘要）')}
                        aria-invalid={invalid === 'title' || undefined} aria-describedby={invalid === 'title' ? `${id}-bank-error` : undefined}
                        onChange={(event) => update(index, { title: event.target.value })}
                      />
                    </div>
                    <div className='grid gap-2.5 sm:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]'>
                      <div className='min-w-0 space-y-1.5'>
                        <Label htmlFor={`${id}-question-${index}`}>{text('Question', '问题')}</Label>
                        <Textarea
                          id={`${id}-question-${index}`} rows={3} className='max-h-48' value={item.question} disabled={disabled}
                          aria-invalid={invalid === 'question' || undefined} aria-describedby={invalid === 'question' ? `${id}-bank-error` : undefined}
                          onChange={(event) => update(index, { question: event.target.value })}
                        />
                      </div>
                      <div className='min-w-0 space-y-1.5'>
                        <Label htmlFor={`${id}-answer-${index}`}>{text('Expected answer', '预期答案')}</Label>
                        <Textarea
                          id={`${id}-answer-${index}`} rows={3} className='max-h-48' value={item.answer} disabled={disabled}
                          aria-invalid={invalid === 'answer' || undefined} aria-describedby={invalid === 'answer' ? `${id}-bank-error` : undefined}
                          onChange={(event) => update(index, { answer: event.target.value })}
                        />
                      </div>
                    </div>
                    {catalog.default_question && catalog.default_answer && (
                      item.question !== catalog.default_question || item.answer !== catalog.default_answer || (item.title ?? '').trim() !== (catalog.default_question_title?.trim() || defaultCandyTitle)
                    ) && (
                      <Button
                        type='button' variant='ghost' size='sm' disabled={disabled}
                        onClick={() => update(index, {
                          title: catalog.default_question_title?.trim() || defaultCandyTitle,
                          question: catalog.default_question,
                          answer: catalog.default_answer,
                        })}
                      >
                        {text('Use default pair', '填入默认问答')}
                      </Button>
                    )}
                  </div>}
                </div>
              </li>
            );
          })}
        </ol>
      )}
    </section>
  );
}
