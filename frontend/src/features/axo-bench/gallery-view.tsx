import { useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertCircle,
  ArrowLeft,
  ChevronLeft,
  ChevronRight,
  FileX2,
  History,
  Trophy,
  Loader2,
  Maximize2,
  Monitor,
  Search,
} from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { cn } from '@/lib/utils';
import { Artifact } from './artifact';
import { cliNames, normalizeChannelLabel, useBenchCover, type Run, type Scope } from './data';
import { DeleteRunButton } from './delete-run';
import { galleryFilters, galleryPage, galleryResults, initialGallery, type GalleryRow, type GalleryState } from './gallery';
import { AccountIdBadge, formatShortTime, ObservedProgress, RunStatus, Score } from './shared';

function RunNote({ run, className }: { run: Run; className?: string }) {
  const { t } = useTranslation();
  const error = run.error?.trim() || (run.status === 'failed' && t('bench.gallery.unknownError'));
  if (!error && run.artifact) return null;
  const note = run.status === 'running' ? 'noWorks' : run.status === 'stopped' ? 'stopped' : 'noArtifact';
  return (
    <p
      className={cn(
        'max-h-24 overflow-auto text-xs leading-relaxed whitespace-pre-wrap [overflow-wrap:anywhere]',
        error ? 'text-destructive' : 'text-muted-foreground',
        className
      )}
    >
      {error || t(`bench.gallery.${note}`)}
    </p>
  );
}

function WorkCover({ scope, run }: { scope: Scope; run: Run }) {
  const { t } = useTranslation();
  const cover = useBenchCover(scope, run.id, true);
  const [url, setUrl] = useState<string>();

  useEffect(() => {
    if (!cover.data) {
      setUrl(undefined);
      return;
    }
    const next = URL.createObjectURL(cover.data);
    setUrl(next);
    return () => URL.revokeObjectURL(next);
  }, [cover.data]);

  if (url) {
    return (
      <img
        src={url}
        alt={`${run.channel} · ${run.model}`}
        decoding='async'
        className='block h-full w-full object-cover transition-transform duration-300 ease-out group-hover/cover:scale-[1.02]'
      />
    );
  }
  if (cover.isError) {
    return (
      <div className='bg-muted/35 text-muted-foreground flex h-full w-full flex-col items-center justify-center gap-1.5 p-4 text-center'>
        <Monitor className='size-5 opacity-70' aria-hidden />
        <span className='text-xs'>{t('bench.gallery.coverFallback')}</span>
      </div>
    );
  }
  return (
    <div className='bg-muted/45 text-muted-foreground flex h-full w-full flex-col items-center justify-center gap-1.5 p-4 text-center'>
      <Loader2 className='size-4 opacity-70 motion-safe:animate-spin' aria-hidden />
      <span className='text-xs'>{t('bench.gallery.coverPending')}</span>
    </div>
  );
}

function StateCover({ run }: { run: Run }) {
  const failed = run.status === 'failed';
  const running = run.status === 'running';
  return (
    <div
      className={cn(
        'flex aspect-video w-full shrink-0 flex-col items-center justify-center gap-2 border-b px-5 py-4 text-center',
        failed && 'bg-destructive/[0.04]',
        running && 'bg-sky-500/[0.05]',
        !failed && !running && 'bg-muted/35'
      )}
    >
      <span
        className={cn(
          'bg-background/80 flex size-8 shrink-0 items-center justify-center rounded-full border shadow-2xs',
          failed && 'border-destructive/25 text-destructive',
          running && 'border-sky-500/25 text-sky-600 dark:text-sky-400',
          !failed && !running && 'text-muted-foreground'
        )}
      >
        {failed ? (
          <AlertCircle className='size-4' aria-hidden />
        ) : running ? (
          <Loader2 className='size-4 motion-safe:animate-spin' aria-hidden />
        ) : (
          <FileX2 className='size-4' aria-hidden />
        )}
      </span>
      <RunNote run={run} className='max-h-24 text-center' />
    </div>
  );
}

function Preview({
  scope,
  run,
  duplicated,
  rows,
  onSelect,
  onDelete,
  restoreFocus,
}: {
  scope: Scope;
  run: Run;
  duplicated: boolean;
  rows: GalleryRow[];
  onSelect: (id?: string) => void;
  onDelete: (run: Run) => void;
  restoreFocus: () => boolean;
}) {
  const { t, i18n } = useTranslation();
  const works = useMemo(() => rows.filter((row) => row.run.artifact), [rows]);
  const position = works.findIndex((row) => row.run.id === run.id);
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) onSelect();
      }}
    >
      <DialogContent
        className='flex h-[94dvh] flex-col gap-2.5 p-3 sm:max-w-[96vw] sm:p-4'
        onCloseAutoFocus={(e) => {
          if (restoreFocus()) e.preventDefault();
        }}
      >
        <DialogHeader className='min-w-0 shrink-0 gap-0.5 pr-8 text-left'>
          <DialogTitle className='flex min-w-0 flex-wrap items-center gap-2 text-sm font-semibold'>
            <span className='truncate leading-normal' title={run.channel}>
              {run.channel}
            </span>
            {duplicated && <AccountIdBadge id={run.channel_id} />}
            <RunStatus status={run.status} artifact={run.artifact} />
          </DialogTitle>
          <DialogDescription className='truncate text-xs' title={[run.model, run.question].filter(Boolean).join(' · ')}>
            <span className='font-mono'>{run.model}</span> · {cliNames[run.cli]}
            {run.question ? ` · ${run.question}` : ''} · {new Date(run.created_at).toLocaleString(i18n.language)}
          </DialogDescription>
        </DialogHeader>
        <div className='flex min-h-48 flex-1 flex-col overflow-hidden rounded-lg border'>
          <Artifact key={run.id} scope={scope} id={run.id} />
        </div>
        <div className='flex shrink-0 flex-wrap items-center justify-between gap-x-3 gap-y-1.5'>
          {run.status !== 'running' && <Score scope={scope} id={run.id} />}
          <div className='ml-auto flex shrink-0 items-center gap-2'>
            {works.length > 1 && position >= 0 && (
              <div className='flex shrink-0 items-center gap-2'>
                <Button
                  size='icon-sm'
                  variant='outline'
                  aria-label={t('bench.gallery.previous')}
                  disabled={position === 0}
                  onClick={() => onSelect(works[position - 1].run.id)}
                >
                  <ChevronLeft />
                </Button>
                <span className='text-muted-foreground text-sm tabular-nums'>
                  {position + 1} / {works.length}
                </span>
                <Button
                  size='icon-sm'
                  variant='outline'
                  aria-label={t('bench.gallery.next')}
                  disabled={position === works.length - 1}
                  onClick={() => onSelect(works[position + 1].run.id)}
                >
                  <ChevronRight />
                </Button>
              </div>
            )}
            <DeleteRunButton run={run} onDelete={onDelete} className='shrink-0' />
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
}

export function Gallery({
  scope,
  runs,
  state,
  initialPreviewId,
  onClearInitialPreview,
  onChange,
  onDelete,
}: {
  scope: Scope;
  runs: Run[];
  state: GalleryState;
  initialPreviewId?: string;
  onClearInitialPreview?: () => void;
  onChange: (next: GalleryState) => void;
  onDelete: (run: Run) => void;
}) {
  const { t, i18n } = useTranslation();
  const top = useRef<HTMLElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  const [previewId, setPreviewId] = useState<string | undefined>(initialPreviewId);
  const { search, filter, history } = state;

  useEffect(() => {
    if (initialPreviewId) setPreviewId(initialPreviewId);
  }, [initialPreviewId]);

  const { rows, counts, duplicateLabels } = useMemo(
    () => galleryResults(runs, search, filter, history ? { channelId: history.channelId, model: history.model } : undefined),
    [runs, search, filter, history]
  );
  const { items, page, pages } = galleryPage(rows, history?.page ?? state.page);
  // A finished run can replace a group's representative while its old work is open.
  const preview = previewId && runs.find((run) => run.id === previewId && run.artifact);

  function selectPreview(id?: string) {
    setPreviewId(id);
    if (!id && initialPreviewId) onClearInitialPreview?.();
  }

  function move(next: GalleryState) {
    onChange(next);
    top.current?.scrollIntoView({ block: 'start' });
  }

  if (!runs.length) {
    return (
      <div
        role='status'
        className='text-muted-foreground flex min-h-64 flex-col items-center justify-center gap-3 rounded-xl border border-dashed p-4 text-center text-sm'
      >
        <Trophy className='size-7' />
        {t('bench.gallery.empty')}
      </div>
    );
  }

  return (
    <section ref={top} aria-label={t('bench.gallery.title')} className='min-w-0 scroll-mt-24 space-y-3'>
      {history ? (
        <div className='flex min-w-0 flex-wrap items-center gap-2.5'>
          <Button variant='outline' size='sm' className='h-8 px-2.5 text-xs' onClick={() => move({ ...state, history: undefined })}>
            <ArrowLeft className='size-3.5' />
            {t('common.back')}
          </Button>
          <h2 className='flex min-w-0 flex-wrap items-center gap-2 text-sm font-semibold [overflow-wrap:anywhere]'>
            <span>{t('bench.gallery.history', { channel: history.name, model: history.model })}</span>
            {duplicateLabels.has(normalizeChannelLabel(history.name)) && <AccountIdBadge id={history.channelId} />}
          </h2>
        </div>
      ) : (
        <div className='flex flex-wrap items-center gap-2'>
          <div className='relative min-w-0 grow basis-52 sm:max-w-xs'>
            <Search className='text-muted-foreground pointer-events-none absolute top-2 left-2.5 size-4' />
            <Input
              type='search'
              className='h-8 pl-8 text-sm'
              aria-label={t('bench.gallery.search')}
              placeholder={t('bench.gallery.search')}
              value={search}
              onChange={(e) => onChange({ ...state, search: e.target.value, page: 1 })}
            />
          </div>
          <div role='group' aria-label={t('bench.gallery.title')} className='bg-muted/70 inline-flex flex-wrap items-center gap-0.5 rounded-lg p-0.5'>
            {galleryFilters.map((key) => (
              <Button
                key={key}
                variant='ghost'
                size='sm'
                aria-pressed={key === filter}
                className={cn(
                  'h-7 gap-1 px-2.5 text-xs',
                  key === filter
                    ? 'bg-background dark:bg-card text-foreground hover:bg-background dark:hover:bg-card ring-border/60 shadow-2xs ring-1'
                    : 'text-muted-foreground hover:text-foreground'
                )}
                onClick={() => onChange({ ...state, filter: key, page: 1 })}
              >
                {t(`bench.gallery.${key}`)}
                <span className='text-[11px] opacity-75 tabular-nums'>{counts[key]}</span>
              </Button>
            ))}
          </div>
          {filter === 'groups' && (
            <p className='text-muted-foreground ml-auto hidden text-xs xl:block'>{t('bench.gallery.overview')}</p>
          )}
        </div>
      )}
      {!items.length && (
        <div className='text-muted-foreground flex flex-wrap items-center justify-center gap-2 rounded-xl border border-dashed p-8 text-sm'>
          <span role='status'>{t('bench.gallery.noMatches')}</span>
          <Button variant='link' size='sm' onClick={() => onChange(initialGallery)}>
            {t('common.clearFilters')}
          </Button>
        </div>
      )}
      <div className='grid grid-cols-[repeat(auto-fill,minmax(min(100%,21rem),1fr))] gap-4'>
        {items.map(({ run, attempts, newerAttempt }) => {
          const duplicated = duplicateLabels.has(normalizeChannelLabel(run.channel));
          return (
            <article
              key={run.id}
              data-bench-work-card={run.id}
              className='bg-card flex min-w-0 flex-col overflow-hidden rounded-xl border shadow-2xs transition-shadow hover:shadow-md'
            >
              {run.artifact ? (
                <button
                  type='button'
                  className='group/cover bg-muted/30 focus-visible:outline-ring relative block aspect-video w-full shrink-0 cursor-zoom-in overflow-hidden border-b text-left focus-visible:outline-2 focus-visible:-outline-offset-2'
                  aria-label={`${t('bench.gallery.preview')} · ${run.channel} · ${run.model}`}
                  onClick={(event) => {
                    trigger.current = event.currentTarget;
                    selectPreview(run.id);
                  }}
                >
                  <WorkCover scope={scope} run={run} />
                  <span className='bg-background/85 text-foreground pointer-events-none absolute right-2.5 bottom-2.5 inline-flex items-center gap-1 rounded-md border px-2 py-1 text-xs font-medium opacity-0 shadow-sm backdrop-blur-sm transition-opacity group-hover/cover:opacity-100 group-focus-visible/cover:opacity-100'>
                    <Maximize2 className='size-3' />
                    {t('bench.gallery.preview')}
                  </span>
                </button>
              ) : (
                <StateCover run={run} />
              )}
              <div className='@container flex min-w-0 flex-1 flex-col gap-2.5 px-3.5 pt-3 pb-2.5 text-sm'>
                <div className='min-w-0 space-y-1.5'>
                  <div className='flex min-w-0 items-center gap-2'>
                    <h3 className='max-w-[48%] min-w-0 truncate text-[15px] font-semibold' title={run.channel}>
                      {run.channel}
                    </h3>
                    {duplicated && <AccountIdBadge id={run.channel_id} />}
                    <span className='text-muted-foreground min-w-0 grow truncate font-mono text-xs' title={run.model}>
                      {run.model}
                    </span>
                    <RunStatus status={run.status} artifact={run.artifact} />
                  </div>
                  <div className='text-muted-foreground flex min-w-0 items-center gap-x-2 text-xs'>
                    <span className='shrink-0 font-medium'>{cliNames[run.cli]}</span>
                    {run.scheduled && (
                      <Badge variant='outline' className='rounded px-1 py-0 text-[11px] font-normal'>
                        {t('bench.source.scheduled')}
                      </Badge>
                    )}
                    {run.question && (
                      <span className='min-w-0 truncate border-l pl-2' title={run.question}>
                        {run.question}
                      </span>
                    )}
                    <time
                      className='ml-auto shrink-0 tabular-nums'
                      dateTime={run.created_at}
                      title={new Date(run.created_at).toLocaleString(i18n.language)}
                    >
                      {formatShortTime(run.created_at, i18n.language)}
                    </time>
                  </div>
                </div>
                <ObservedProgress run={run} card />
                {run.artifact && run.error?.trim() && <RunNote run={run} className='max-h-16' />}
                {newerAttempt && (
                  <div className='bg-muted/50 space-y-1 rounded-lg px-2.5 py-1.5 text-xs'>
                    <div className='flex flex-wrap items-center gap-1.5'>
                      <span className='text-muted-foreground shrink-0'>{t('bench.gallery.newerAttempt')}</span>
                      <RunStatus status={newerAttempt.status} artifact={newerAttempt.artifact} />
                      {newerAttempt.question ? (
                        <span className='min-w-0 flex-[1_1_6rem] truncate' title={newerAttempt.question}>
                          {newerAttempt.question}
                        </span>
                      ) : (
                        <span className='min-w-0 flex-[1_1_6rem] truncate font-mono' title={newerAttempt.model}>
                          {newerAttempt.model}
                        </span>
                      )}
                      <DeleteRunButton run={newerAttempt} onDelete={onDelete} iconOnly className='ml-auto size-6 shrink-0' />
                    </div>
                    <RunNote run={newerAttempt} />
                  </div>
                )}
                <div className='mt-auto flex min-w-0 flex-wrap items-center justify-between gap-x-1 gap-y-1'>
                  {run.status !== 'running' ? <Score scope={scope} id={run.id} compact /> : <span />}
                  <div className='ml-auto flex shrink-0 items-center gap-1'>
                    {attempts > 1 && (
                      <Button
                        size='sm'
                        variant='ghost'
                        aria-label={t('bench.gallery.attempts', { value: attempts })}
                        title={t('bench.gallery.attempts', { value: attempts })}
                        className='text-muted-foreground hover:text-foreground h-7 gap-1 text-xs tabular-nums has-[>svg]:px-1'
                        onClick={() =>
                          move({
                            ...state,
                            page,
                            history: { channelId: run.channel_id, model: run.model, name: run.channel, page: 1 },
                          })
                        }
                      >
                        <History className='size-3.5' />
                        {attempts}
                      </Button>
                    )}
                    <DeleteRunButton run={run} onDelete={onDelete} iconOnly className='size-7 shrink-0' />
                  </div>
                </div>
              </div>
            </article>
          );
        })}
      </div>
      {pages > 1 && (
        <div className='flex items-center justify-center gap-3'>
          <Button
            size='icon-sm'
            variant='outline'
            aria-label={t('pagination.previousPage')}
            disabled={page === 1}
            onClick={() => move(history ? { ...state, history: { ...history, page: page - 1 } } : { ...state, page: page - 1 })}
          >
            <ChevronLeft />
          </Button>
          <span className='text-muted-foreground text-sm tabular-nums'>
            {t('pagination.currentPage', { current: page, total: pages })}
          </span>
          <Button
            size='icon-sm'
            variant='outline'
            aria-label={t('pagination.nextPage')}
            disabled={page === pages}
            onClick={() => move(history ? { ...state, history: { ...history, page: page + 1 } } : { ...state, page: page + 1 })}
          >
            <ChevronRight />
          </Button>
        </div>
      )}
      {preview && (
        <Preview
          scope={scope}
          run={preview}
          duplicated={duplicateLabels.has(normalizeChannelLabel(preview.channel))}
          rows={rows}
          onSelect={selectPreview}
          onDelete={onDelete}
          restoreFocus={() => {
            if (!trigger.current?.isConnected) return false;
            trigger.current.focus();
            return true;
          }}
        />
      )}
    </section>
  );
}
