import { useEffect, useId, useMemo, useRef, useState } from 'react';
import {
  BookOpen,
  ChevronDown,
  ChevronRight,
  ChevronUp,
  FileText,
  Info,
  ListChecks,
  Loader2,
  MessageSquarePlus,
  Plus,
  RefreshCw,
  RotateCcw,
  Save,
  Trash2,
  X,
} from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { apiRequest } from '@/lib/api-client';
import { cn } from '@/lib/utils';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Textarea } from '@/components/ui/textarea';
import { ConfirmDialog } from '@/components/confirm-dialog';
import type { BenchIndex, Scope } from './data';
import {
  PAPER_CATEGORY,
  KEEPALIVE_MAX_FOLLOW_UPS,
  KEEPALIVE_MAX_TASKS,
  KEEPALIVE_MIN_TASKS,
  collectCategoryChoices,
  taskDifficulty,
  deriveTaskTitle,
  formatElapsedMs,
  formatMetricNumber,
  groupTasksByCategory,
  hasTaskDraftIssue,
  isPaperCategory,
  normalizeLibraryTasks,
  runeLength,
  validateCategoryName,
  validateTaskDraft,
  type KeepaliveDifficultyLevel,
  type KeepaliveSampleStats,
  type KeepaliveTaskDraft,
  type NormalizedKeepaliveTask,
  type TaskDraftIssue,
  type TaskStatsSummary,
} from './keepalive-stats';

const endpoint = '/admin/axo/bench/keepalive';
const MAX_PAPERS = 500;
const difficultyFilters = ['all', 'easy', 'medium', 'complex'] as const;
const NEW_CATEGORY_VALUE = '\0'; // Not a valid category name or draft key.

type Library = NonNullable<BenchIndex['library']>;
type Paper = Library['papers'][number];
type DraftTask = KeepaliveTaskDraft & { key: string };
type SaveTaskPayload = Pick<Library, 'tasks' | 'requires_paper' | 'task_ids' | 'task_categories' | 'follow_up_messages'>;

let draftKeyCounter = 0;
function nextDraftKey(): string {
  draftKeyCounter += 1;
  return `draft-${draftKeyCounter}`;
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

async function deletePaper(scope: Scope, id: string): Promise<void> {
  await apiRequest<void>(`${endpoint}/papers/${encodeURIComponent(id)}`, {
    requireAuth: true,
    headers: { 'X-Project-ID': scope.projectId },
    method: 'DELETE',
    expectedStatus: 204,
    responseType: 'none',
  });
}

async function saveTasks(scope: Scope, tasks: DraftTask[]): Promise<SaveTaskPayload> {
  const body = {
    tasks: tasks.map((task) => task.text.trim()),
    task_ids: tasks.map((task) => task.id),
    task_categories: tasks.map((task) => task.category.trim()),
    follow_up_messages: tasks.map((task) => task.followUps.map((message) => message.trim())),
    requires_paper: tasks.map((task) => isPaperCategory(task.category)),
  };
  return apiRequest<SaveTaskPayload>(`${endpoint}/tasks`, {
    requireAuth: true,
    headers: { 'X-Project-ID': scope.projectId },
    method: 'PUT',
    expectedStatus: 200,
    body,
  });
}

function statsFromLibrary(library: Library): DraftTask[] {
  return normalizeLibraryTasks(library).map((task) => ({
    key: task.id || nextDraftKey(),
    id: task.id,
    text: task.text,
    category: task.category,
    followUps: task.followUps,
  }));
}

function draftTitle(task: Pick<KeepaliveTaskDraft, 'text'>, fallback: string): string {
  return deriveTaskTitle(task.text) || fallback;
}

export function TaskLevelBadge({ level, title, className }: { level: KeepaliveDifficultyLevel; title?: string; className?: string }) {
  const { t } = useTranslation();
  return (
    <Badge
      variant='outline'
      data-keepalive-level={level}
      title={title}
      className={cn(
        'px-1.5 py-0 text-[10px] font-medium',
        level === 'easy' && 'border-emerald-500/45 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300',
        level === 'medium' && 'border-sky-500/45 bg-sky-500/10 text-sky-700 dark:text-sky-300',
        level === 'complex' && 'border-amber-500/50 bg-amber-500/10 text-amber-800 dark:text-amber-300',
        className
      )}
    >
      {t(`reading.stats.level.${level}`)}
    </Badge>
  );
}

function LevelBadge({ stats, className }: { stats: KeepaliveSampleStats; className?: string }) {
  const { t } = useTranslation();
  if (stats.levelStatus === 'no_samples') return null;
  if (stats.level) return <TaskLevelBadge level={stats.level} className={className} />;
  if (stats.levelStatus === 'unknown') {
    return (
      <Badge
        variant='outline'
        data-keepalive-level='unknown'
        title={t('reading.stats.level.unknownHint', { total: stats.sampleCount })}
        className={cn('border-muted-foreground/35 text-muted-foreground px-1.5 py-0 text-[10px] font-normal', className)}
      >
        {t('reading.stats.level.unknown')}
      </Badge>
    );
  }
  return (
    <Badge
      variant='outline'
      data-keepalive-level='insufficient'
      title={t('reading.stats.level.insufficientHint', { known: stats.knownToolCallsCount })}
      className={cn('border-muted-foreground/35 text-muted-foreground px-1.5 py-0 text-[10px] font-normal', className)}
    >
      {t('reading.stats.level.insufficient')}
    </Badge>
  );
}

function CompactStats({ stats, language, label }: { stats: KeepaliveSampleStats | undefined; language: string; label?: string }) {
  const { t } = useTranslation();
  if (!stats || stats.sampleCount === 0) {
    return (
      <span data-keepalive-compact-stats='empty' className='text-muted-foreground text-[11px]'>
        {t('reading.stats.noSamples')}
      </span>
    );
  }
  return (
    <span
      data-keepalive-compact-stats='true'
      data-keepalive-samples={stats.sampleCount}
      className='inline-flex flex-wrap items-center gap-1 text-[11px] tabular-nums'
    >
      {label && (
        <span
          data-keepalive-compact-target='true'
          className='text-muted-foreground max-w-[16rem] truncate font-mono text-[10px]'
          title={label}
        >
          {label}
        </span>
      )}
      <LevelBadge stats={stats} />
      {stats.avgToolCalls !== null ? (
        <Badge variant='secondary' className='px-1.5 py-0 text-[10px] font-normal'>
          {t('reading.stats.avgTools', { value: formatMetricNumber(stats.avgToolCalls) })}
        </Badge>
      ) : (
        <Badge
          variant='outline'
          title={t('reading.stats.level.unknownHint', { total: stats.sampleCount })}
          className='border-muted-foreground/35 text-muted-foreground px-1.5 py-0 text-[10px] font-normal'
        >
          {t('reading.stats.toolsUnknown')}
        </Badge>
      )}
      {stats.avgToolRounds !== null && stats.avgResponses !== null ? (
        <Badge variant='outline' className='text-muted-foreground px-1.5 py-0 text-[10px] font-normal'>
          {t('reading.stats.avgRoundsResponses', {
            rounds: formatMetricNumber(stats.avgToolRounds),
            responses: formatMetricNumber(stats.avgResponses),
          })}
        </Badge>
      ) : stats.avgToolRounds !== null ? (
        <Badge variant='outline' className='text-muted-foreground px-1.5 py-0 text-[10px] font-normal'>
          {t('reading.stats.avgRoundsOnly', { rounds: formatMetricNumber(stats.avgToolRounds) })}
        </Badge>
      ) : stats.avgResponses !== null ? (
        <Badge variant='outline' className='text-muted-foreground px-1.5 py-0 text-[10px] font-normal'>
          {t('reading.stats.avgResponsesOnly', { responses: formatMetricNumber(stats.avgResponses) })}
        </Badge>
      ) : null}
      {stats.avgDurationMs !== null && (
        <Badge variant='outline' className='text-muted-foreground px-1.5 py-0 text-[10px] font-normal'>
          {formatElapsedMs(stats.avgDurationMs, language)}
        </Badge>
      )}
      <Badge
        variant='outline'
        title={
          stats.knownToolCallsCount < stats.sampleCount
            ? t('reading.stats.knownRatio', { known: stats.knownToolCallsCount, total: stats.sampleCount })
            : undefined
        }
        className='text-muted-foreground px-1.5 py-0 text-[10px] font-normal'
      >
        {t('reading.stats.samples', { count: stats.sampleCount })}
      </Badge>
    </span>
  );
}

function BreakdownTable({
  task,
  stats,
  language,
}: {
  task: NormalizedKeepaliveTask;
  stats: TaskStatsSummary | undefined;
  language: string;
}) {
  const { t } = useTranslation();
  if (!stats || stats.overall.sampleCount === 0) {
    return <p className='text-muted-foreground text-[11px]'>{t('reading.stats.breakdownEmpty')}</p>;
  }
  const { overall, targets } = stats;
  return (
    <div className='space-y-2' data-keepalive-stats-task={task.index}>
      <div className='flex flex-wrap items-center justify-between gap-2'>
        <h4 className='text-[11px] font-semibold'>{t('reading.stats.breakdownTitle')}</h4>
        <div className='flex flex-wrap items-center gap-1'>
          <LevelBadge stats={overall} />
          <span className='text-muted-foreground text-[11px] tabular-nums'>
            {overall.knownToolCallsCount < overall.sampleCount
              ? t('reading.stats.knownRatio', { known: overall.knownToolCallsCount, total: overall.sampleCount })
              : t('reading.stats.samples', { count: overall.sampleCount })}
          </span>
        </div>
      </div>
      <p className='text-muted-foreground text-[11px]'>{t('reading.stats.breakdownNote')}</p>
      <div className='bg-background/70 overflow-x-auto rounded-lg border'>
        <table className='w-full min-w-[36rem] border-collapse text-left text-[11px]'>
          <thead className='bg-muted/50 text-muted-foreground'>
            <tr>
              <th scope='col' className='px-2 py-1 font-medium'>
                {t('reading.stats.colTarget')}
              </th>
              <th scope='col' className='px-2 py-1 font-medium'>
                {t('reading.stats.colLevel')}
              </th>
              <th scope='col' className='px-2 py-1 font-medium'>
                {t('reading.stats.colToolCalls')}
              </th>
              <th scope='col' className='px-2 py-1 font-medium'>
                {t('reading.stats.colRoundsResponses')}
              </th>
              <th scope='col' className='px-2 py-1 font-medium'>
                {t('reading.stats.colDuration')}
              </th>
              <th scope='col' className='px-2 py-1 font-medium'>
                {t('reading.stats.colSamples')}
              </th>
            </tr>
          </thead>
          <tbody className='divide-y'>
            {targets.map((target) => {
              const s = target.stats;
              return (
                <tr key={target.key} data-keepalive-stats-target={target.key}>
                  <th scope='row' className='px-2 py-1.5 font-medium [overflow-wrap:anywhere]'>
                    <span>{target.channel}</span> <code className='text-muted-foreground font-mono text-[10px]'>{target.model}</code>
                  </th>
                  <td className='px-2 py-1.5'>
                    {s.levelStatus === 'ready' && s.level ? (
                      <LevelBadge stats={s} />
                    ) : s.levelStatus === 'unknown' ? (
                      <span className='text-muted-foreground'>{t('reading.stats.level.unknown')}</span>
                    ) : (
                      <span className='text-muted-foreground'>{t('reading.stats.level.insufficient')}</span>
                    )}
                  </td>
                  <td className='px-2 py-1.5 tabular-nums'>
                    {s.avgToolCalls !== null ? (
                      <span>
                        {formatMetricNumber(s.avgToolCalls)}{' '}
                        <span className='text-muted-foreground'>
                          ({t('reading.stats.knownRatio', { known: s.knownToolCallsCount, total: s.sampleCount })})
                        </span>
                      </span>
                    ) : (
                      <span className='text-muted-foreground'>{t('reading.stats.unknownValue')}</span>
                    )}
                  </td>
                  <td className='px-2 py-1.5 tabular-nums'>
                    {formatMetricNumber(s.avgToolRounds)} / {formatMetricNumber(s.avgResponses)}
                  </td>
                  <td className='px-2 py-1.5 tabular-nums'>
                    {s.avgDurationMs !== null ? formatElapsedMs(s.avgDurationMs, language) : '—'}
                  </td>
                  <td className='px-2 py-1.5 tabular-nums'>{s.sampleCount}</td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </div>
  );
}

export function ReadingLibrary({
  scope,
  library,
  statsByTaskId,
  onChange,
}: {
  scope: Scope;
  library: Library;
  statsByTaskId: ReadonlyMap<string, TaskStatsSummary>;
  onChange: () => Promise<void>;
}) {
  const { t, i18n } = useTranslation();
  const { papers } = library;
  const serverTasks = useMemo(() => {
    const rows = statsFromLibrary(library);
    const signature = JSON.stringify([
      library.tasks,
      library.requires_paper,
      library.task_ids,
      library.task_categories,
      library.follow_up_messages,
    ]);
    return { signature, rows };
  }, [library]);

  const [open, setOpen] = useState(false);
  const [difficulty, setDifficulty] = useState<KeepaliveDifficultyLevel | 'all'>('all');
  const [refreshError, setRefreshError] = useState<string>();
  const [refreshing, setRefreshing] = useState(false);
  const [deleting, setDeleting] = useState<Paper>();
  const [deleteError, setDeleteError] = useState<string>();
  const [deletePending, setDeletePending] = useState(false);
  const [savedTasks, setSavedTasks] = useState<DraftTask[]>(serverTasks.rows);
  const [taskEdits, setTaskEdits] = useState<DraftTask[]>();
  const [tasksAttempted, setTasksAttempted] = useState(false);
  const [tasksSaving, setTasksSaving] = useState(false);
  const [saveError, setSaveError] = useState<string>();
  const [expandedTasks, setExpandedTasks] = useState<Record<string, boolean>>({});
  const [collapsedCategories, setCollapsedCategories] = useState<Record<string, boolean>>({});
  const [taskSearch, setTaskSearch] = useState('');
  const [newCategoryFor, setNewCategoryFor] = useState<string>();
  const [newCategoryName, setNewCategoryName] = useState('');
  const [newCategoryAttempted, setNewCategoryAttempted] = useState(false);

  const taskRefs = useRef<Record<string, HTMLTextAreaElement | null>>({});
  const focusTaskKeyRef = useRef<string | null>(null);
  const lastServerSignatureRef = useRef(serverTasks.signature);
  const panelId = useId();
  const papersHeadingId = useId();
  const tasksHeadingId = useId();

  // Polls update the saved baseline, never the edits layered on top of it.
  // An unchanged response cannot replace a local save after a failed refresh.
  useEffect(() => {
    if (lastServerSignatureRef.current === serverTasks.signature) return;
    lastServerSignatureRef.current = serverTasks.signature;
    setSavedTasks(serverTasks.rows);
  }, [serverTasks]);

  const tasksDraft = taskEdits ?? savedTasks;
  const tasksDirty = taskEdits !== undefined;

  useEffect(() => {
    const key = focusTaskKeyRef.current;
    if (key === null) return;
    focusTaskKeyRef.current = null;
    const input = taskRefs.current[key];
    if (input) {
      input.focus();
      input.scrollIntoView({ block: 'nearest' });
    }
  }, [tasksDraft.length, expandedTasks, collapsedCategories]);

  const paperCount = papers.length;
  const savedNormalized = useMemo(() => normalizeLibraryTasks(library), [library]);
  const paperSavedTaskCount = savedNormalized.filter((task) => task.requiresPaper).length;
  const nonPaperSavedCount = savedNormalized.length - paperSavedTaskCount;
  const draftIssues: TaskDraftIssue[] = useMemo(() => tasksDraft.map((task) => validateTaskDraft(task)), [tasksDraft]);
  const taskCountInvalid = tasksDraft.length < KEEPALIVE_MIN_TASKS || tasksDraft.length > KEEPALIVE_MAX_TASKS;
  const tasksValid = !taskCountInvalid && draftIssues.every((issue) => !hasTaskDraftIssue(issue));
  const categoryChoices = useMemo(() => collectCategoryChoices(tasksDraft.map((task) => task.category)), [tasksDraft]);

  const categoryGroups = useMemo(() => {
    const byCategory = new Map<string, Array<{ task: DraftTask; index: number }>>();
    const categories: string[] = [PAPER_CATEGORY];
    byCategory.set(PAPER_CATEGORY, []);
    for (let index = 0; index < tasksDraft.length; index += 1) {
      const task = tasksDraft[index];
      const category = task.category.trim() || PAPER_CATEGORY;
      let bucket = byCategory.get(category);
      if (!bucket) {
        bucket = [];
        byCategory.set(category, bucket);
        categories.push(category);
      }
      bucket.push({ task, index });
    }
    return categories.map((category) => ({
      category,
      isPaper: isPaperCategory(category),
      entries: byCategory.get(category) ?? [],
    }));
  }, [tasksDraft]);

  const query = taskSearch.trim().toLowerCase();
  const { visibleGroups, counts } = useMemo(() => {
    const counts = { all: 0, easy: 0, medium: 0, complex: 0 };
    const visibleGroups = categoryGroups.flatMap((group) => {
      const matchCategory = group.category.toLowerCase().includes(query);
      const entries = group.entries.filter(({ task, index }) => {
        if (
          !matchCategory &&
          String(index + 1) !== query &&
          !expandedTasks[task.key] &&
          !deriveTaskTitle(task.text).toLowerCase().includes(query)
        ) {
          return false;
        }
        const level = taskDifficulty(task.followUps.length, statsByTaskId.get(task.id)?.overall);
        counts.all++;
        counts[level]++;
        return difficulty === 'all' || difficulty === level;
      });
      const emptyPaperGroup = group.isPaper && !group.entries.length && matchCategory && difficulty === 'all';
      return entries.length || emptyPaperGroup ? [{ ...group, entries }] : [];
    });
    return { visibleGroups, counts };
  }, [categoryGroups, difficulty, query, expandedTasks, statsByTaskId]);

  const paperTaskBreakdown = useMemo(() => {
    const groups = groupTasksByCategory(savedNormalized);
    return groups.find((group) => group.isPaper)?.tasks ?? [];
  }, [savedNormalized]);

  async function refreshLibrary(): Promise<string | undefined> {
    try {
      await onChange();
      setRefreshError(undefined);
      return undefined;
    } catch (error) {
      const message = errorMessage(error);
      setRefreshError(message);
      return message;
    }
  }

  async function retryRefresh() {
    if (refreshing) return;
    setRefreshing(true);
    try {
      await refreshLibrary();
    } finally {
      setRefreshing(false);
    }
  }

  function askDeletePaper(paper: Paper) {
    setDeleteError(undefined);
    setDeleting(paper);
  }

  async function confirmDeletePaper(paper: Paper) {
    if (deletePending) return;
    setDeletePending(true);
    setDeleteError(undefined);
    setRefreshError(undefined);
    try {
      await deletePaper(scope, paper.id);
    } catch (error) {
      setDeleteError(t('reading.papers.deleteError', { message: errorMessage(error) }));
      setDeletePending(false);
      return;
    }
    setDeleting(undefined);
    toast.success(t('reading.papers.deleted', { name: paper.name }));
    try {
      await refreshLibrary();
    } finally {
      setDeletePending(false);
    }
  }

  function setDraft(updater: (current: DraftTask[]) => DraftTask[]) {
    setSaveError(undefined);
    setTaskEdits((prev) => updater(prev ?? savedTasks));
  }

  function updateTask(key: string, change: Partial<KeepaliveTaskDraft>) {
    setDraft((current) => current.map((task) => (task.key === key ? { ...task, ...change } : task)));
  }

  function updateFollowUp(key: string, index: number, value: string) {
    setDraft((current) =>
      current.map((task) =>
        task.key === key ? { ...task, followUps: task.followUps.map((message, i) => (i === index ? value : message)) } : task
      )
    );
  }

  function addFollowUp(key: string) {
    setDifficulty('all');
    setDraft((current) =>
      current.map((task) =>
        task.key === key && task.followUps.length < KEEPALIVE_MAX_FOLLOW_UPS ? { ...task, followUps: [...task.followUps, ''] } : task
      )
    );
  }

  function removeFollowUp(key: string, index: number) {
    setDifficulty('all');
    setDraft((current) =>
      current.map((task) => (task.key === key ? { ...task, followUps: task.followUps.filter((_, i) => i !== index) } : task))
    );
  }

  function moveFollowUp(key: string, index: number, direction: -1 | 1) {
    const target = index + direction;
    setDraft((current) =>
      current.map((task) => {
        if (task.key !== key || target < 0 || target >= task.followUps.length) return task;
        const next = [...task.followUps];
        [next[index], next[target]] = [next[target], next[index]];
        return { ...task, followUps: next };
      })
    );
  }

  function addTask(category = PAPER_CATEGORY) {
    if (tasksDraft.length >= KEEPALIVE_MAX_TASKS) return;
    setTaskSearch('');
    setDifficulty('all');
    const key = nextDraftKey();
    focusTaskKeyRef.current = key;
    setExpandedTasks((prev) => ({ ...prev, [key]: true }));
    setCollapsedCategories((prev) => ({ ...prev, [category]: false }));
    setDraft((current) => [...current, { key, id: '', text: '', category, followUps: [] }]);
  }

  function removeTask(key: string) {
    if (tasksDraft.length <= KEEPALIVE_MIN_TASKS) return;
    setDraft((current) => current.filter((task) => task.key !== key));
  }

  function resetTasks() {
    setTaskEdits(undefined);
    setTasksAttempted(false);
    setSaveError(undefined);
    setNewCategoryFor(undefined);
    setNewCategoryName('');
    setNewCategoryAttempted(false);
  }

  function beginNewCategory(key: string) {
    setNewCategoryFor(key);
    setNewCategoryName('');
    setNewCategoryAttempted(false);
  }

  function applyNewCategory(key: string) {
    setNewCategoryAttempted(true);
    if (validateCategoryName(newCategoryName) !== undefined) return;
    const category = newCategoryName.trim();
    if (key === NEW_CATEGORY_VALUE) addTask(category);
    else updateTask(key, { category });
    setNewCategoryFor(undefined);
    setNewCategoryName('');
    setNewCategoryAttempted(false);
    setCollapsedCategories((prev) => ({ ...prev, [category]: false }));
  }

  function newCategoryError(): string | undefined {
    const issue = validateCategoryName(newCategoryName);
    if (!issue) return undefined;
    if (!newCategoryAttempted && issue === 'empty') return undefined;
    if (issue === 'empty') return t('reading.category.emptyError');
    if (issue === 'long') return t('reading.category.longError', { count: runeLength(newCategoryName.trim()) });
    return t('reading.category.invalidError');
  }

  async function submitTasks() {
    if (tasksSaving) return;
    setTasksAttempted(true);
    if (!tasksValid) {
      const firstInvalid = draftIssues.findIndex((issue) => hasTaskDraftIssue(issue));
      if (firstInvalid >= 0) {
        const key = tasksDraft[firstInvalid]?.key;
        if (key) {
          setTaskSearch('');
          setDifficulty('all');
          focusTaskKeyRef.current = key;
          setCollapsedCategories((prev) => ({ ...prev, [tasksDraft[firstInvalid].category]: false }));
          setExpandedTasks((prev) => ({ ...prev, [key]: true }));
        }
      }
      return;
    }
    const cleaned: DraftTask[] = tasksDraft.map((task) => ({
      ...task,
      text: task.text.trim(),
      category: task.category.trim(),
      followUps: task.followUps.map((message) => message.trim()),
    }));
    setSaveError(undefined);
    setRefreshError(undefined);
    setTasksSaving(true);
    try {
      let saved: SaveTaskPayload;
      try {
        saved = await saveTasks(scope, cleaned);
      } catch (error) {
        setSaveError(t('reading.tasks.saveError', { message: errorMessage(error) }));
        return;
      }
      const nextRows: DraftTask[] = cleaned.map((task, index) => ({
        ...task,
        id: saved.task_ids?.[index] || task.id,
        category: saved.task_categories?.[index] || task.category,
        followUps: saved.follow_up_messages?.[index] ?? task.followUps,
      }));
      setSavedTasks(nextRows);
      lastServerSignatureRef.current = JSON.stringify([
        saved.tasks,
        saved.requires_paper,
        saved.task_ids,
        saved.task_categories,
        saved.follow_up_messages,
      ]);
      setTaskEdits(undefined);
      setTasksAttempted(false);
      await refreshLibrary();
      toast.success(t('reading.tasks.saved'));
    } finally {
      setTasksSaving(false);
    }
  }

  function toggleTask(key: string) {
    setExpandedTasks((prev) => ({ ...prev, [key]: !prev[key] }));
  }

  const allSavedPaper = savedNormalized.length > 0 && nonPaperSavedCount === 0;

  return (
    <section
      aria-label={t('reading.title')}
      data-testid='reading-library'
      className='bg-card rounded-xl border px-2.5 py-2 text-sm shadow-2xs'
    >
      <div className='flex flex-wrap items-center gap-2'>
        <div className='flex w-full min-w-0 flex-wrap items-center gap-2 sm:w-auto sm:flex-1'>
          <span className='inline-flex items-center gap-1.5 font-medium'>
            <BookOpen className='text-primary size-4 shrink-0' aria-hidden />
            {t('reading.title')}
          </span>
          <span
            data-testid='reading-category-count'
            className='bg-muted text-muted-foreground inline-flex items-center rounded-full px-2 py-0.5 text-[11px] leading-4 font-normal tabular-nums'
          >
            {t('reading.categoriesCount', { count: categoryGroups.length })}
          </span>
          <span
            data-testid='reading-paper-count'
            className='bg-muted text-muted-foreground inline-flex items-center rounded-full px-2 py-0.5 text-[11px] leading-4 font-normal tabular-nums'
          >
            {t('reading.papersCount', { count: paperCount })}
          </span>
          <span
            data-testid='reading-task-count'
            className='bg-muted text-muted-foreground inline-flex items-center rounded-full px-2 py-0.5 text-[11px] leading-4 font-normal tabular-nums'
          >
            {t('reading.tasksCount', { count: savedTasks.length })}
          </span>
        </div>
        <div className='ml-auto flex flex-wrap items-center gap-1.5'>
          <Button
            type='button'
            size='sm'
            variant={open ? 'secondary' : 'outline'}
            className='h-8 gap-1.5 px-2.5 text-xs'
            aria-expanded={open}
            aria-controls={panelId}
            title={t('reading.manageAria', {
              categories: categoryGroups.length,
              tasks: savedTasks.length,
              papers: paperCount,
            })}
            data-testid='reading-manage-toggle'
            onClick={() => setOpen((value) => !value)}
          >
            {open ? <ChevronUp className='size-3.5' aria-hidden /> : <ChevronDown className='size-3.5' aria-hidden />}
            {open ? t('reading.collapse') : t('reading.manage')}
          </Button>
        </div>
      </div>

      {refreshError && (
        <div
          role='alert'
          data-testid='reading-refresh-error'
          className='border-destructive/30 bg-destructive/5 text-destructive mt-2 flex flex-wrap items-center justify-between gap-2 rounded-lg border px-3 py-2 text-xs'
        >
          <span className='min-w-0 [overflow-wrap:anywhere]'>{t('reading.refreshError', { message: refreshError })}</span>
          <Button
            type='button'
            size='sm'
            variant='outline'
            className='h-7 shrink-0 gap-1 px-2 text-xs'
            data-testid='reading-refresh-retry'
            disabled={refreshing}
            onClick={() => void retryRefresh()}
          >
            <RefreshCw className={cn('size-3', refreshing && 'motion-safe:animate-spin')} aria-hidden />
            {t('reading.refresh')}
          </Button>
        </div>
      )}

      {open && (
        <div
          id={panelId}
          role='region'
          aria-label={t('reading.panelAria')}
          data-testid='reading-panel'
          className='bg-muted/35 mt-2 space-y-3 rounded-lg border px-3 py-2.5 text-xs'
        >
          <div role='group' aria-label={t('reading.levels.label')} className='grid grid-cols-2 gap-2 sm:grid-cols-4'>
            {difficultyFilters.map((level) => (
              <button
                key={level}
                type='button'
                data-keepalive-filter={level}
                aria-pressed={difficulty === level}
                className={cn(
                  'focus-visible:ring-ring flex min-w-0 items-center gap-2 rounded-lg border px-3 py-2 text-sm font-medium transition-colors focus-visible:ring-2',
                  difficulty === level ? 'border-primary/45 bg-primary/5 text-primary' : 'bg-background hover:border-primary/30'
                )}
                onClick={() => {
                  setDifficulty(level);
                  setCollapsedCategories({});
                  setExpandedTasks({});
                }}
              >
                <span
                  aria-hidden
                  className={cn(
                    'size-2 shrink-0 rounded-full',
                    level === 'all' && 'bg-primary',
                    level === 'easy' && 'bg-emerald-500',
                    level === 'medium' && 'bg-sky-500',
                    level === 'complex' && 'bg-amber-500'
                  )}
                />
                {level === 'all' ? t('reading.levels.all') : t(`reading.stats.level.${level}`)}
                <span className='ml-auto text-base font-semibold tabular-nums'>{counts[level]}</span>
              </button>
            ))}
          </div>
          <p
            data-testid='reading-library-notice'
            className='text-muted-foreground flex items-center gap-1.5 text-xs'
            title={t('reading.levels.hint')}
          >
            <Info className='size-3.5 shrink-0' aria-hidden />
            {t('reading.notice')}
          </p>

          <section aria-labelledby={tasksHeadingId} className='min-w-0 space-y-2.5'>
            <div className='flex flex-wrap items-center justify-between gap-2'>
              <h2 id={tasksHeadingId} className='inline-flex items-center gap-1.5 text-sm font-semibold'>
                <ListChecks className='text-primary size-3.5' aria-hidden />
                {t('reading.title')}
                <span data-testid='reading-tasks-count' className='text-muted-foreground font-normal tabular-nums'>
                  {t('reading.tasks.count', { count: tasksDraft.length })}
                </span>
              </h2>
              <Input
                type='search'
                value={taskSearch}
                className='h-8 w-full text-sm sm:max-w-60'
                aria-label={t('reading.tasks.search')}
                placeholder={t('reading.tasks.search')}
                onChange={(event) => {
                  setTaskSearch(event.target.value);
                  setCollapsedCategories({});
                  setExpandedTasks({});
                }}
              />
              <div className='grid w-full grid-cols-2 items-center gap-1.5 sm:flex sm:w-auto sm:flex-wrap'>
                {tasksDirty && (
                  <span
                    role='status'
                    data-testid='reading-tasks-dirty'
                    className='col-span-2 inline-flex items-center gap-1 text-[11px] text-amber-700 dark:text-amber-300'
                  >
                    <span className='size-1.5 rounded-full bg-current' aria-hidden />
                    {t('reading.tasks.unsaved')}
                  </span>
                )}
                <Button
                  type='button'
                  size='sm'
                  variant='outline'
                  className='h-7 gap-1 px-2.5 text-xs'
                  data-testid='reading-tasks-new-category'
                  disabled={tasksDraft.length >= KEEPALIVE_MAX_TASKS || tasksSaving}
                  onClick={() => beginNewCategory(NEW_CATEGORY_VALUE)}
                >
                  {t('reading.category.new')}
                </Button>
                <Button
                  type='button'
                  size='sm'
                  variant='outline'
                  className='h-7 gap-1 px-2.5 text-xs'
                  aria-label={t('reading.tasks.addAria')}
                  title={
                    tasksDraft.length >= KEEPALIVE_MAX_TASKS
                      ? t('reading.tasks.addMaxHint', { max: KEEPALIVE_MAX_TASKS })
                      : t('reading.tasks.addAria')
                  }
                  data-testid='reading-task-add'
                  disabled={tasksDraft.length >= KEEPALIVE_MAX_TASKS || tasksSaving}
                  onClick={() => addTask(PAPER_CATEGORY)}
                >
                  <Plus className='size-3' aria-hidden />
                  {t('reading.tasks.add')}
                </Button>
                <Button
                  type='button'
                  size='sm'
                  variant='ghost'
                  className='h-7 gap-1 px-2.5 text-xs'
                  title={t('reading.tasks.resetAria')}
                  data-testid='reading-tasks-reset'
                  disabled={!tasksDirty || tasksSaving}
                  onClick={resetTasks}
                >
                  <RotateCcw className='size-3' aria-hidden />
                  {t('reading.tasks.reset')}
                </Button>
                <Button
                  type='button'
                  size='sm'
                  className='h-7 gap-1 px-2.5 text-xs'
                  data-testid='reading-tasks-save'
                  disabled={!tasksDirty || tasksSaving}
                  onClick={() => void submitTasks()}
                >
                  {tasksSaving ? (
                    <Loader2 className='size-3 motion-safe:animate-spin' aria-hidden />
                  ) : (
                    <Save className='size-3' aria-hidden />
                  )}
                  {tasksSaving ? t('reading.tasks.saving') : t('reading.tasks.save')}
                </Button>
              </div>
            </div>

            {newCategoryFor === NEW_CATEGORY_VALUE && (
              <form
                className='flex flex-wrap items-center gap-2'
                onSubmit={(event) => {
                  event.preventDefault();
                  applyNewCategory(NEW_CATEGORY_VALUE);
                }}
              >
                <Input
                  autoFocus
                  className='bg-background h-8 min-w-40 flex-1 text-xs'
                  aria-label={t('reading.category.inputAria')}
                  placeholder={t('reading.category.newPlaceholder')}
                  value={newCategoryName}
                  onChange={(event) => setNewCategoryName(event.target.value)}
                  onKeyDown={(event) => {
                    if (event.key === 'Escape') setNewCategoryFor(undefined);
                  }}
                />
                <Button size='sm' type='submit' disabled={tasksSaving || tasksDraft.length >= KEEPALIVE_MAX_TASKS}>
                  {t('reading.tasks.add')}
                </Button>
                <Button size='sm' type='button' variant='ghost' onClick={() => setNewCategoryFor(undefined)}>
                  {t('reading.cancel')}
                </Button>
                {newCategoryError() && (
                  <p className='text-destructive w-full' role='alert'>
                    {newCategoryError()}
                  </p>
                )}
              </form>
            )}
            {taskCountInvalid && (
              <p role='alert' data-testid='reading-tasks-count-error' className='text-destructive text-[11px]'>
                {t('reading.tasks.countError', { max: KEEPALIVE_MAX_TASKS })}
              </p>
            )}

            <div className='space-y-2.5'>
              {visibleGroups.length === 0 && <p className='text-muted-foreground py-4 text-center text-sm'>{t('reading.tasks.noMatch')}</p>}
              {visibleGroups.map(({ category, isPaper, entries }) => {
                const collapsed = collapsedCategories[category] ?? (!query && tasksDraft.length > 30);
                const headingLabel = isPaper ? t('reading.category.paperLabel') : category;
                const savedPaperTasks = isPaper ? paperTaskBreakdown : [];
                return (
                  <section
                    key={category}
                    data-keepalive-category={category}
                    data-keepalive-paper-category={isPaper ? 'true' : undefined}
                    className={cn('bg-background/65 overflow-hidden rounded-xl border shadow-2xs', isPaper && 'border-primary/25')}
                  >
                    <div className='bg-muted/45 flex flex-wrap items-center gap-2 px-3 py-2'>
                      <Button
                        type='button'
                        variant='ghost'
                        className='h-auto min-w-0 flex-1 basis-36 justify-start gap-1.5 px-1 py-0.5 text-sm font-semibold sm:gap-2'
                        aria-expanded={!collapsed}
                        aria-label={headingLabel}
                        data-testid={`keepalive-category-toggle-${category}`}
                        onClick={() => setCollapsedCategories((prev) => ({ ...prev, [category]: !collapsed }))}
                      >
                        {collapsed ? <ChevronRight className='size-4' /> : <ChevronDown className='size-4' />}
                        <span className='truncate'>{headingLabel}</span>
                        <Badge variant='secondary' className='px-1.5 py-0 text-xs font-normal tabular-nums'>
                          {t('reading.category.tasksCount', { count: entries.length })}
                        </Badge>
                      </Button>
                      {isPaper && (
                        <Badge variant='outline' className='border-primary/30 px-1.5 py-0 text-[10px] font-normal'>
                          {t('reading.papersCount', { count: paperCount })}
                        </Badge>
                      )}
                      <Button
                        type='button'
                        size='sm'
                        variant='ghost'
                        className='ml-auto size-7 gap-1 p-0 text-[11px] sm:h-6 sm:w-auto sm:px-2'
                        aria-label={`${headingLabel} · ${t('reading.tasks.addInCategory')}`}
                        data-testid={`keepalive-category-add-${category}`}
                        disabled={tasksDraft.length >= KEEPALIVE_MAX_TASKS || tasksSaving}
                        title={
                          tasksDraft.length >= KEEPALIVE_MAX_TASKS
                            ? t('reading.tasks.addMaxHint', { max: KEEPALIVE_MAX_TASKS })
                            : t('reading.tasks.addInCategory')
                        }
                        onClick={() => addTask(category)}
                      >
                        <Plus className='size-4 sm:size-3' aria-hidden />
                        <span className='hidden sm:inline'>{t('reading.tasks.addInCategory')}</span>
                      </Button>
                    </div>

                    {!collapsed && (
                      <div className='space-y-3 border-t px-3 py-2.5'>
                        {entries.length === 0 && <p className='text-muted-foreground text-[11px]'>{t('reading.category.emptyTasks')}</p>}

                        <ol aria-label={t('reading.tasks.listAria', { category: headingLabel })} className='space-y-2'>
                          {entries.map(({ task, index: draftIndex }) => {
                            const issue = draftIssues[draftIndex];
                            const hasIssue = issue ? hasTaskDraftIssue(issue) : false;
                            const expanded = Boolean(expandedTasks[task.key]);
                            const title = draftTitle(task, t('reading.tasks.untitled'));
                            const savedTask = task.id ? savedNormalized.find((item) => item.id === task.id) : undefined;
                            const stats = task.id ? statsByTaskId.get(task.id) : undefined;
                            const messageCount = 1 + task.followUps.length;
                            const categoryInputId = `${panelId}-task-category-${task.key}`;
                            const newInputId = `${panelId}-new-category-${task.key}`;
                            const charCount = runeLength(task.text.trim());
                            const showTextError =
                              issue?.text === 'long' || issue?.text === 'nul' || (tasksAttempted && issue?.text === 'empty');
                            const showCategoryError = issue?.category && (newCategoryFor !== task.key || !newCategoryFor);
                            return (
                              <li
                                key={task.key}
                                data-testid={`reading-task-${draftIndex}`}
                                data-keepalive-task-id={task.id || undefined}
                                data-keepalive-task-index={draftIndex + 1}
                                className='bg-card overflow-hidden rounded-lg border'
                              >
                                <div className='flex flex-wrap items-start gap-x-2 gap-y-1.5 px-2.5 py-2'>
                                  <Button
                                    type='button'
                                    size='icon-sm'
                                    variant='ghost'
                                    className='text-muted-foreground size-6 shrink-0'
                                    aria-expanded={expanded}
                                    aria-label={title}
                                    data-testid={`reading-task-toggle-${draftIndex}`}
                                    onClick={() => toggleTask(task.key)}
                                  >
                                    {expanded ? <ChevronDown className='size-3.5' /> : <ChevronRight className='size-3.5' />}
                                  </Button>
                                  <div className='min-w-0 flex-1 space-y-1'>
                                    <div className='flex min-w-0 flex-wrap items-center gap-1.5'>
                                      <span
                                        data-keepalive-rotation-index={draftIndex + 1}
                                        title={t('reading.tasks.rotationOrder', { index: draftIndex + 1 })}
                                        className='bg-muted text-muted-foreground inline-flex h-5 shrink-0 items-center rounded-full px-1.5 text-[10px] font-semibold tabular-nums'
                                      >
                                        {draftIndex + 1}
                                      </span>
                                      <button
                                        type='button'
                                        onClick={() => toggleTask(task.key)}
                                        className='min-w-0 text-left text-[13px] font-medium [overflow-wrap:anywhere] hover:underline'
                                        title={title}
                                      >
                                        {title}
                                      </button>
                                      <Badge
                                        variant='secondary'
                                        data-keepalive-message-count={messageCount}
                                        className='px-1.5 py-0 text-[10px] font-normal tabular-nums'
                                      >
                                        {t('reading.tasks.msgCount', { count: messageCount })}
                                      </Badge>
                                      {isPaperCategory(task.category) && paperCount === 0 && (
                                        <Badge
                                          variant='outline'
                                          className='border-amber-500/45 bg-amber-500/10 px-1.5 py-0 text-[10px] font-normal text-amber-800 dark:text-amber-300'
                                        >
                                          {t('reading.category.paperNeededBadge')}
                                        </Badge>
                                      )}
                                      {hasIssue && (
                                        <Badge
                                          variant='outline'
                                          className='border-destructive/40 text-destructive px-1.5 py-0 text-[10px] font-normal'
                                        >
                                          {t('reading.tasks.hasErrorBadge')}
                                        </Badge>
                                      )}
                                    </div>
                                    <div data-keepalive-compact-targets='true' className='flex flex-wrap items-center gap-x-3 gap-y-1'>
                                      <CompactStats
                                        stats={stats?.overall}
                                        language={i18n.language}
                                        label={
                                          stats?.targets.length === 1
                                            ? `${stats.targets[0].channel} · ${stats.targets[0].model}`
                                            : undefined
                                        }
                                      />
                                    </div>
                                  </div>
                                  <Button
                                    type='button'
                                    size='icon-sm'
                                    variant='ghost'
                                    className='text-muted-foreground hover:text-destructive hover:bg-destructive/10 size-6 shrink-0'
                                    aria-label={t('reading.tasks.removeAria', { index: draftIndex + 1 })}
                                    title={
                                      tasksDraft.length <= KEEPALIVE_MIN_TASKS
                                        ? t('reading.tasks.removeMinHint')
                                        : t('reading.tasks.removeAria', { index: draftIndex + 1 })
                                    }
                                    data-testid={`reading-task-remove-${draftIndex}`}
                                    disabled={tasksDraft.length <= KEEPALIVE_MIN_TASKS || tasksSaving}
                                    onClick={() => removeTask(task.key)}
                                  >
                                    <X className='size-3.5' aria-hidden />
                                  </Button>
                                </div>

                                {expanded && (
                                  <div className='bg-muted/25 space-y-2.5 border-t px-2.5 py-2.5'>
                                    <div className='flex flex-wrap items-center gap-x-2 gap-y-1'>
                                      <span className='text-muted-foreground shrink-0 text-[11px] font-medium'>
                                        {t('reading.tasks.rotationOrder', { index: draftIndex + 1 })}
                                      </span>
                                      {newCategoryFor !== task.key ? (
                                        <Select
                                          value={task.category.trim()}
                                          disabled={tasksSaving}
                                          onValueChange={(value) => {
                                            if (value === NEW_CATEGORY_VALUE) {
                                              beginNewCategory(task.key);
                                              return;
                                            }
                                            updateTask(task.key, { category: value });
                                            setCollapsedCategories((prev) => ({ ...prev, [value]: false }));
                                          }}
                                        >
                                          <SelectTrigger
                                            id={categoryInputId}
                                            size='sm'
                                            aria-label={t('reading.category.selectAria', { index: draftIndex + 1 })}
                                            data-testid={`reading-task-category-${draftIndex}`}
                                            className='bg-background max-w-full gap-1 px-2 py-0.5 text-[11px] data-[size=sm]:h-7'
                                          >
                                            <SelectValue placeholder={t('reading.category.label')} />
                                          </SelectTrigger>
                                          <SelectContent>
                                            {categoryChoices.map((choice) => (
                                              <SelectItem key={choice} value={choice}>
                                                {isPaperCategory(choice) ? t('reading.category.paperLabel') : choice}
                                              </SelectItem>
                                            ))}
                                            <SelectItem value={NEW_CATEGORY_VALUE}>{t('reading.category.newOption')}</SelectItem>
                                          </SelectContent>
                                        </Select>
                                      ) : (
                                        <div className='flex min-w-0 flex-1 flex-wrap items-center gap-1.5'>
                                          <Input
                                            id={newInputId}
                                            autoFocus
                                            disabled={tasksSaving}
                                            value={newCategoryName}
                                            placeholder={t('reading.category.newPlaceholder')}
                                            aria-label={t('reading.category.inputAria')}
                                            aria-invalid={Boolean(newCategoryError())}
                                            data-testid={`reading-task-category-new-${draftIndex}`}
                                            className='bg-background h-7 min-w-[10rem] flex-1 text-xs'
                                            onChange={(event) => {
                                              setNewCategoryName(event.target.value);
                                              setNewCategoryAttempted(false);
                                            }}
                                            onKeyDown={(event) => {
                                              if (event.key === 'Enter') {
                                                event.preventDefault();
                                                applyNewCategory(task.key);
                                              } else if (event.key === 'Escape') {
                                                setNewCategoryFor(undefined);
                                                setNewCategoryName('');
                                                setNewCategoryAttempted(false);
                                              }
                                            }}
                                          />
                                          <Button
                                            type='button'
                                            size='sm'
                                            className='h-7 px-2 text-[11px]'
                                            data-testid={`reading-task-category-confirm-${draftIndex}`}
                                            disabled={tasksSaving}
                                            onClick={() => applyNewCategory(task.key)}
                                          >
                                            {t('reading.apply')}
                                          </Button>
                                          <Button
                                            type='button'
                                            size='sm'
                                            variant='ghost'
                                            className='h-7 px-2 text-[11px]'
                                            disabled={tasksSaving}
                                            onClick={() => {
                                              setNewCategoryFor(undefined);
                                              setNewCategoryName('');
                                              setNewCategoryAttempted(false);
                                            }}
                                          >
                                            {t('reading.cancel')}
                                          </Button>
                                        </div>
                                      )}
                                      <div className='ml-auto flex shrink-0 items-center gap-1'>
                                        <span
                                          data-testid={`reading-task-count-${draftIndex}`}
                                          className={cn(
                                            'text-[11px] tabular-nums',
                                            issue?.text === 'long' ? 'text-destructive font-medium' : 'text-muted-foreground'
                                          )}
                                        >
                                          {t('reading.tasks.charCount', { count: charCount })}
                                        </span>
                                      </div>
                                    </div>

                                    {newCategoryFor === task.key && newCategoryError() && (
                                      <p
                                        role='alert'
                                        data-testid={`reading-task-category-error-${draftIndex}`}
                                        className='text-destructive text-[11px]'
                                      >
                                        {newCategoryError()}
                                      </p>
                                    )}
                                    {showCategoryError && (
                                      <p
                                        role='alert'
                                        data-testid={`reading-task-category-error-${draftIndex}`}
                                        className='text-destructive text-[11px]'
                                      >
                                        {issue?.category === 'long'
                                          ? t('reading.category.longError', {
                                              count: runeLength(task.category.trim()),
                                            })
                                          : issue?.category === 'invalid'
                                            ? t('reading.category.invalidError')
                                            : t('reading.category.emptyError')}
                                      </p>
                                    )}

                                    <div className='space-y-1'>
                                      <div className='flex items-center justify-between gap-2'>
                                        <label
                                          htmlFor={`${panelId}-task-${task.key}`}
                                          className='text-muted-foreground block text-[11px] font-medium'
                                        >
                                          {t('reading.tasks.mainLabel')}
                                        </label>
                                      </div>
                                      <Textarea
                                        id={`${panelId}-task-${task.key}`}
                                        ref={(element) => {
                                          taskRefs.current[task.key] = element;
                                        }}
                                        value={task.text}
                                        placeholder={t('reading.tasks.placeholder')}
                                        aria-label={t('reading.tasks.aria', { index: draftIndex + 1 })}
                                        aria-invalid={Boolean(showTextError)}
                                        disabled={tasksSaving}
                                        rows={4}
                                        data-testid={`reading-task-input-${draftIndex}`}
                                        className='bg-background max-h-56 min-h-[5.5rem] resize-y overflow-y-auto text-xs leading-5'
                                        onChange={(event) => updateTask(task.key, { text: event.target.value })}
                                      />
                                      {showTextError && (
                                        <p
                                          role='alert'
                                          data-testid={`reading-task-error-${draftIndex}`}
                                          className='text-destructive text-[11px]'
                                        >
                                          {issue?.text === 'long'
                                            ? t('reading.tasks.longError', { count: charCount })
                                            : issue?.text === 'nul'
                                              ? t('reading.tasks.nulError')
                                              : t('reading.tasks.emptyError')}
                                        </p>
                                      )}
                                    </div>

                                    <div className='space-y-1.5'>
                                      <div className='flex flex-wrap items-center justify-between gap-1.5'>
                                        <h4 className='inline-flex items-center gap-1 text-[11px] font-semibold'>
                                          <MessageSquarePlus className='text-primary size-3.5' aria-hidden />
                                          {t('reading.followups.title', {
                                            count: task.followUps.length,
                                            max: KEEPALIVE_MAX_FOLLOW_UPS,
                                          })}
                                        </h4>
                                        <Button
                                          type='button'
                                          size='sm'
                                          variant='outline'
                                          className='h-6 gap-1 px-2 text-[11px]'
                                          data-testid={`reading-followup-add-${draftIndex}`}
                                          disabled={task.followUps.length >= KEEPALIVE_MAX_FOLLOW_UPS || tasksSaving}
                                          title={
                                            task.followUps.length >= KEEPALIVE_MAX_FOLLOW_UPS
                                              ? t('reading.followups.addMaxHint', { max: KEEPALIVE_MAX_FOLLOW_UPS })
                                              : undefined
                                          }
                                          onClick={() => addFollowUp(task.key)}
                                        >
                                          <Plus className='size-3' aria-hidden />
                                          {t('reading.followups.add')}
                                        </Button>
                                      </div>
                                      <p className='text-muted-foreground text-[11px]'>{t('reading.followups.hint')}</p>
                                      <p
                                        data-keepalive-msg-summary={messageCount}
                                        className='text-muted-foreground text-[11px] tabular-nums'
                                      >
                                        {t('reading.tasks.msgSummary', {
                                          total: messageCount,
                                          followUps: task.followUps.length,
                                          max: KEEPALIVE_MAX_FOLLOW_UPS,
                                        })}
                                      </p>
                                      {issue?.followUpCount === 'too_many' && (
                                        <p role='alert' className='text-destructive text-[11px]'>
                                          {t('reading.followups.tooManyError', { max: KEEPALIVE_MAX_FOLLOW_UPS })}
                                        </p>
                                      )}
                                      {task.followUps.length === 0 ? (
                                        <p className='text-muted-foreground bg-background/60 rounded-md border border-dashed px-2.5 py-1.5 text-[11px]'>
                                          {t('reading.followups.empty')}
                                        </p>
                                      ) : (
                                        <ol className='space-y-1.5'>
                                          {task.followUps.map((message, followIndex) => {
                                            const followIssue = issue?.followUps[followIndex];
                                            const showFollowError =
                                              followIssue === 'long' ||
                                              followIssue === 'nul' ||
                                              (tasksAttempted && followIssue === 'empty');
                                            const followChars = runeLength(message.trim());
                                            return (
                                              <li key={followIndex} className='space-y-1'>
                                                <div className='flex flex-wrap items-center gap-1'>
                                                  <label
                                                    htmlFor={`${panelId}-follow-${task.key}-${followIndex}`}
                                                    className='text-muted-foreground shrink-0 text-[11px] font-medium'
                                                  >
                                                    {t('reading.followups.itemLabel', { index: followIndex + 1 })}
                                                  </label>
                                                  <span
                                                    className={cn(
                                                      'text-[11px] tabular-nums',
                                                      followIssue === 'long' ? 'text-destructive font-medium' : 'text-muted-foreground'
                                                    )}
                                                  >
                                                    {t('reading.tasks.charCount', { count: followChars })}
                                                  </span>
                                                  <div className='ml-auto flex shrink-0 items-center gap-0.5'>
                                                    <Button
                                                      type='button'
                                                      size='icon-sm'
                                                      variant='ghost'
                                                      className='size-6'
                                                      aria-label={t('reading.followups.moveUpAria', { index: followIndex + 1 })}
                                                      title={t('reading.followups.moveUpAria', { index: followIndex + 1 })}
                                                      data-testid={`reading-followup-up-${draftIndex}-${followIndex}`}
                                                      disabled={followIndex === 0 || tasksSaving}
                                                      onClick={() => moveFollowUp(task.key, followIndex, -1)}
                                                    >
                                                      <ChevronUp className='size-3.5' aria-hidden />
                                                    </Button>
                                                    <Button
                                                      type='button'
                                                      size='icon-sm'
                                                      variant='ghost'
                                                      className='size-6'
                                                      aria-label={t('reading.followups.moveDownAria', { index: followIndex + 1 })}
                                                      title={t('reading.followups.moveDownAria', { index: followIndex + 1 })}
                                                      data-testid={`reading-followup-down-${draftIndex}-${followIndex}`}
                                                      disabled={followIndex === task.followUps.length - 1 || tasksSaving}
                                                      onClick={() => moveFollowUp(task.key, followIndex, 1)}
                                                    >
                                                      <ChevronDown className='size-3.5' aria-hidden />
                                                    </Button>
                                                    <Button
                                                      type='button'
                                                      size='icon-sm'
                                                      variant='ghost'
                                                      className='text-muted-foreground hover:text-destructive hover:bg-destructive/10 size-6'
                                                      aria-label={t('reading.followups.removeAria', { index: followIndex + 1 })}
                                                      title={t('reading.followups.removeAria', { index: followIndex + 1 })}
                                                      data-testid={`reading-followup-remove-${draftIndex}-${followIndex}`}
                                                      disabled={tasksSaving}
                                                      onClick={() => removeFollowUp(task.key, followIndex)}
                                                    >
                                                      <X className='size-3.5' aria-hidden />
                                                    </Button>
                                                  </div>
                                                </div>
                                                <Textarea
                                                  id={`${panelId}-follow-${task.key}-${followIndex}`}
                                                  value={message}
                                                  placeholder={t('reading.followups.placeholder')}
                                                  aria-label={t('reading.followups.aria', {
                                                    task: draftIndex + 1,
                                                    index: followIndex + 1,
                                                  })}
                                                  aria-invalid={showFollowError}
                                                  disabled={tasksSaving}
                                                  rows={2}
                                                  data-testid={`reading-followup-input-${draftIndex}-${followIndex}`}
                                                  className='bg-background max-h-40 min-h-[3.25rem] resize-y overflow-y-auto text-xs leading-5'
                                                  onChange={(event) => updateFollowUp(task.key, followIndex, event.target.value)}
                                                />
                                                {showFollowError && (
                                                  <p
                                                    role='alert'
                                                    data-testid={`reading-followup-error-${draftIndex}-${followIndex}`}
                                                    className='text-destructive text-[11px]'
                                                  >
                                                    {followIssue === 'long'
                                                      ? t('reading.tasks.longError', { count: followChars })
                                                      : followIssue === 'nul'
                                                        ? t('reading.tasks.nulError')
                                                        : t('reading.tasks.emptyError')}
                                                  </p>
                                                )}
                                              </li>
                                            );
                                          })}
                                        </ol>
                                      )}
                                    </div>

                                    <div className='bg-background/65 space-y-1.5 rounded-lg border px-2.5 py-2'>
                                      <div className='flex flex-wrap items-center gap-1.5 text-[11px]'>
                                        <span className='text-muted-foreground'>{t('reading.category.label')}:</span>
                                        <span className='font-medium'>{task.category.trim() || t('reading.category.label')}</span>
                                        {isPaperCategory(task.category) && (
                                          <Badge variant='outline' className='border-primary/30 px-1.5 py-0 text-[10px] font-normal'>
                                            {t('reading.category.paperAttached')}
                                          </Badge>
                                        )}
                                      </div>
                                      <BreakdownTable
                                        task={
                                          savedTask ?? {
                                            index: draftIndex,
                                            id: task.id,
                                            text: task.text,
                                            category: task.category,
                                            requiresPaper: isPaperCategory(task.category),
                                            followUps: task.followUps,
                                            messageCount,
                                            title,
                                          }
                                        }
                                        stats={stats}
                                        language={i18n.language}
                                      />
                                    </div>
                                  </div>
                                )}
                              </li>
                            );
                          })}
                        </ol>

                        {isPaper && (
                          <section
                            aria-labelledby={papersHeadingId}
                            data-testid='reading-papers-section'
                            className='bg-background/60 space-y-2 rounded-lg border border-dashed px-2.5 py-2'
                          >
                            <h3 id={papersHeadingId} className='inline-flex items-center gap-1.5 text-xs font-semibold'>
                              <FileText className='text-primary size-3.5' aria-hidden />
                              {t('reading.papers.title')}
                              <span data-testid='reading-papers-count' className='text-muted-foreground font-normal tabular-nums'>
                                {paperCount} / {MAX_PAPERS}
                              </span>
                              {savedPaperTasks.length > 0 && (
                                <Badge variant='secondary' className='px-1.5 py-0 text-[10px] font-normal tabular-nums'>
                                  {t('reading.category.tasksCount', { count: savedPaperTasks.length })}
                                </Badge>
                              )}
                            </h3>
                            <p className='text-muted-foreground text-[11px]'>{t('reading.papers.hint')}</p>
                            {papers.length === 0 ? (
                              <p
                                data-testid='reading-papers-empty'
                                className='text-muted-foreground rounded-lg border border-dashed px-3 py-3 text-center text-xs'
                              >
                                {t(allSavedPaper ? 'reading.papers.empty' : 'reading.papers.emptyWithOtherCategories')}
                              </p>
                            ) : (
                              <ol
                                aria-label={t('reading.papers.listAria')}
                                className='bg-background max-h-56 divide-y overflow-y-auto rounded-lg border'
                              >
                                {papers.map((paper, index) => (
                                  <li
                                    key={paper.id}
                                    data-testid={`reading-paper-${paper.id}`}
                                    className='flex items-center gap-2 px-2.5 py-1.5'
                                  >
                                    <span className='text-muted-foreground w-5 shrink-0 text-right font-mono text-[11px] tabular-nums'>
                                      {index + 1}
                                    </span>
                                    <span className='min-w-0 flex-1 text-xs [overflow-wrap:anywhere]' title={paper.name}>
                                      {paper.name}
                                    </span>
                                    <Button
                                      type='button'
                                      size='icon-sm'
                                      variant='ghost'
                                      className='text-muted-foreground hover:text-destructive hover:bg-destructive/10 size-7 shrink-0'
                                      aria-label={t('reading.papers.removeAria', { name: paper.name })}
                                      title={t('reading.papers.removeAria', { name: paper.name })}
                                      data-testid={`reading-paper-delete-${paper.id}`}
                                      disabled={deletePending}
                                      onClick={() => askDeletePaper(paper)}
                                    >
                                      <Trash2 className='size-3.5' aria-hidden />
                                    </Button>
                                  </li>
                                ))}
                              </ol>
                            )}
                          </section>
                        )}
                      </div>
                    )}
                  </section>
                );
              })}
            </div>

            <div className='bg-background/60 flex flex-wrap items-center gap-1.5 rounded-lg border px-2.5 py-2'>
              <Button
                type='button'
                size='sm'
                variant='ghost'
                className='h-7 gap-1 px-2.5 text-xs'
                title={t('reading.tasks.resetAria')}
                data-testid='reading-tasks-reset-bottom'
                disabled={!tasksDirty || tasksSaving}
                onClick={resetTasks}
              >
                <RotateCcw className='size-3' aria-hidden />
                {t('reading.tasks.reset')}
              </Button>
              <div className='ml-auto flex flex-wrap items-center gap-1.5'>
                <span className='text-muted-foreground text-[11px] tabular-nums'>
                  {t('reading.tasks.count', { count: tasksDraft.length })}
                </span>
                <Button
                  type='button'
                  size='sm'
                  className='h-7 gap-1 px-2.5 text-xs'
                  data-testid='reading-tasks-save-bottom'
                  disabled={!tasksDirty || tasksSaving}
                  onClick={() => void submitTasks()}
                >
                  {tasksSaving ? (
                    <Loader2 className='size-3 motion-safe:animate-spin' aria-hidden />
                  ) : (
                    <Save className='size-3' aria-hidden />
                  )}
                  {tasksSaving ? t('reading.tasks.saving') : t('reading.tasks.save')}
                </Button>
              </div>
            </div>
            {saveError && (
              <p role='alert' data-testid='reading-tasks-save-error' className='text-destructive text-[11px] [overflow-wrap:anywhere]'>
                {saveError}
              </p>
            )}
          </section>
        </div>
      )}

      {deleting && (
        <ConfirmDialog
          open
          destructive
          isLoading={deletePending}
          title={t('reading.papers.deleteTitle')}
          cancelBtnText={t('reading.cancel')}
          confirmText={t('reading.delete')}
          onOpenChange={(next) => {
            if (!next && !deletePending) {
              setDeleting(undefined);
              setDeleteError(undefined);
            }
          }}
          desc={
            <div className='space-y-2 [overflow-wrap:anywhere]'>
              <p className='text-foreground font-medium'>{deleting.name}</p>
              <p>{t('reading.papers.deleteNote')}</p>
              {deleteError && (
                <p role='alert' className='text-destructive'>
                  {deleteError}
                </p>
              )}
            </div>
          }
          handleConfirm={() => void confirmDeletePaper(deleting)}
        />
      )}
    </section>
  );
}
