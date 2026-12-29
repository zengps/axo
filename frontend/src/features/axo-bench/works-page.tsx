import { useState } from 'react';
import { useNavigate } from '@tanstack/react-router';
import { useTranslation } from 'react-i18next';
import { Main } from '@/components/layout/main';
import { Button } from '@/components/ui/button';
import { usePermissions } from '@/hooks/usePermissions';
import { useSelectedProjectId } from '@/stores/projectStore';
import { BenchHeader } from './bench-header';
import { useBenchIndex, type Run, type Scope } from './data';
import { DeleteRunDialog } from './delete-run';
import { initialGallery, type GalleryState } from './gallery';
import { Gallery } from './gallery-view';

type BenchWorksLocation = {
  initialRunId?: string;
  initialChannelId?: string;
  initialModel?: string;
};

export default function BenchWorksPage({ initialRunId, initialChannelId, initialModel }: BenchWorksLocation) {
  const { t } = useTranslation();
  const projectId = useSelectedProjectId();
  const { user } = usePermissions();
  if (!projectId || !user) return <Main role='status'>{t('bench.noProject')}</Main>;
  const scope = { userId: user.id, projectId };
  return (
    <BenchWorksWorkspace
      key={`${scope.userId}:${scope.projectId}:${initialChannelId ?? ''}\0${initialModel ?? ''}`}
      scope={scope}
      initialRunId={initialRunId}
      initialChannelId={initialChannelId}
      initialModel={initialModel}
    />
  );
}

function BenchWorksWorkspace({
  scope,
  initialRunId,
  initialChannelId,
  initialModel,
}: BenchWorksLocation & { scope: Scope }) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const index = useBenchIndex(scope, 'works');
  const runs = index.data?.runs ?? [];
  const [deleting, setDeleting] = useState<Run>();
  const [galleryState, setGalleryState] = useState<GalleryState>(() =>
    initialChannelId && initialModel
      ? {
          ...initialGallery,
          history: { channelId: initialChannelId, model: initialModel, name: initialChannelId, page: 1 },
        }
      : initialGallery
  );

  const resolvedState: GalleryState = galleryState.history
    ? {
        ...galleryState,
        history: {
          ...galleryState.history,
          name:
            runs.find(
              (item) =>
                item.channel_id === galleryState.history?.channelId && item.model === galleryState.history?.model
            )?.channel ?? galleryState.history.name,
        },
      }
    : galleryState;

  function clearInitialPreview() {
    if (initialRunId) {
      void navigate({
        to: '/bench-works',
        search: initialChannelId && initialModel ? { channel: initialChannelId, model: initialModel } : {},
        replace: true,
      });
    }
  }

  function updateGalleryState(next: GalleryState) {
    setGalleryState(next);
    if (!next.history && (initialChannelId || initialModel)) {
      void navigate({ to: '/bench-works', search: initialRunId ? { run: initialRunId } : {}, replace: true });
    }
  }

  function afterDelete(id: string) {
    setDeleting(undefined);
    const remaining = runs.filter((item) => item.id !== id);
    const history = galleryState.history;
    if (history && !remaining.some((item) => item.channel_id === history.channelId && item.model === history.model)) {
      updateGalleryState({ ...galleryState, history: undefined });
    }
    if (initialRunId === id) clearInitialPreview();
  }

  return (
    <>
      <BenchHeader page='works' works={runs.filter((run) => run.artifact).length} refreshing={index.isFetching} refresh={() => void index.refetch()} />

      <Main className='flex min-w-0 grow flex-col gap-2.5 px-4 pt-1.5 pb-4'>
        {index.isLoading && !index.data && (
          <p role='status' className='text-muted-foreground text-sm'>
            {t('common.loading')}
          </p>
        )}
        {index.error && !index.data && (
          <div role='alert' className='text-destructive flex flex-wrap items-center gap-2 rounded-xl border border-destructive/30 px-3 py-2 text-sm [overflow-wrap:anywhere]'>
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
        {index.data && (
          <Gallery
            scope={scope}
            runs={runs}
            state={resolvedState}
            initialPreviewId={initialRunId}
            onClearInitialPreview={clearInitialPreview}
            onChange={updateGalleryState}
            onDelete={setDeleting}
          />
        )}
      </Main>

      {deleting && <DeleteRunDialog scope={scope} run={deleting} onCancel={() => setDeleting(undefined)} onDeleted={afterDelete} />}
    </>
  );
}
