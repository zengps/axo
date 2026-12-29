import { lazy, Suspense, useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useSelectedProjectId } from '@/stores/projectStore';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { useApiKeysContext } from '../context/apikeys-context';
import { useApiKey, useUpdateApiKeyProfiles } from '../data/apikeys';
import { type UpdateApiKeyProfilesInput } from '../data/schema';
import { ApiKeysArchiveDialog } from './apikeys-archive-dialog';
import { ApiKeysBulkArchiveDialog } from './apikeys-bulk-archive-dialog';
import { ApiKeysBulkDisableDialog } from './apikeys-bulk-disable-dialog';
import { ApiKeysBulkEnableDialog } from './apikeys-bulk-enable-dialog';
import { ApiKeysCreateDialog } from './apikeys-create-dialog';
import { ApiKeysEditDialog } from './apikeys-edit-dialog';
import { ApiKeysProfileTemplatesDialog } from './apikeys-profile-templates-dialog';
import { ApiKeyProfilesDialog } from './apikeys-profiles-dialog';
// import { ApiKeysDeleteDialog } from './apikeys-delete-dialog'
import { ApiKeysRotateDialog } from './apikeys-rotate-dialog';
import { ApiKeysStatusDialog } from './apikeys-status-dialog';

const LazyApiKeysViewDialog = lazy(() => import('./apikeys-view-dialog').then((module) => ({ default: module.ApiKeysViewDialog })));

function ApiKeysViewDialogWrapper() {
  const { isDialogOpen } = useApiKeysContext();
  const [hasOpened, setHasOpened] = useState(false);

  useEffect(() => {
    if (isDialogOpen.view) {
      setHasOpened(true);
    }
  }, [isDialogOpen.view]);

  if (!hasOpened) {
    return null;
  }

  return (
    <Suspense fallback={null}>
      <LazyApiKeysViewDialog />
    </Suspense>
  );
}

export function ApiKeysDialogs() {
  const { isDialogOpen, selectedApiKey } = useApiKeysContext();
  const project = useSelectedProjectId();
  return (
    <>
      <ApiKeysCreateDialog />
      {(isDialogOpen.edit || isDialogOpen.profiles) && selectedApiKey && (
        <ApiKeySettings key={`${project}:${selectedApiKey.id}`} id={selectedApiKey.id} />
      )}
      {/* <ApiKeysDeleteDialog /> */}
      <ApiKeysStatusDialog />
      <ApiKeysViewDialogWrapper />
      <ApiKeysArchiveDialog />
      <ApiKeysProfileTemplatesDialogWrapper />
      <ApiKeysBulkDisableDialog />
      <ApiKeysBulkArchiveDialog />
      <ApiKeysBulkEnableDialog />
      <ApiKeysRotateDialog />
    </>
  );
}

function ApiKeySettings({ id }: { id: string }) {
  const { t } = useTranslation();
  const { isDialogOpen, closeDialog } = useApiKeysContext();
  const updateProfilesMutation = useUpdateApiKeyProfiles();
  const detail = useApiKey(id);
  const apiKeyDetail = detail.data;
  const dialog = isDialogOpen.edit ? 'edit' : 'profiles';

  // List rows contain profile names only. Never offer an empty editable form while fetching the real record.
  if (!detail.isFetchedAfterMount || detail.isError || !apiKeyDetail) {
    return (
      <Dialog open onOpenChange={() => closeDialog(dialog)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t(isDialogOpen.edit ? 'apikeys.dialogs.edit.title' : 'apikeys.profiles.title')}</DialogTitle>
            <DialogDescription>{t(detail.isError ? 'apikeys.dialogs.edit.loadFailed' : 'common.loading')}</DialogDescription>
          </DialogHeader>
          {detail.isError && <Button onClick={() => detail.refetch()}>{t('common.buttons.retry')}</Button>}
        </DialogContent>
      </Dialog>
    );
  }
  if (isDialogOpen.edit) return <ApiKeysEditDialog initial={apiKeyDetail} onClose={() => closeDialog('edit')} />;

  const handleSubmit = (data: UpdateApiKeyProfilesInput) => {
    updateProfilesMutation.mutate(
      { id, input: data },
      {
        onSuccess: () => {
          closeDialog('profiles');
        },
      }
    );
  };

  return (
    <ApiKeyProfilesDialog
      open={isDialogOpen.profiles}
      onOpenChange={(open) => !open && closeDialog('profiles')}
      onSubmit={handleSubmit}
      loading={updateProfilesMutation.isPending}
      initialData={
        apiKeyDetail?.profiles
          ? {
              activeProfile: apiKeyDetail.profiles.activeProfile || apiKeyDetail.profiles.profiles?.[0]?.name || 'Default',
              profiles: apiKeyDetail.profiles.profiles || [],
            }
          : undefined
      }
    />
  );
}

function ApiKeysProfileTemplatesDialogWrapper() {
  const { isDialogOpen, closeDialog } = useApiKeysContext();

  return (
    <ApiKeysProfileTemplatesDialog open={isDialogOpen.profileTemplates} onOpenChange={(open) => !open && closeDialog('profileTemplates')} />
  );
}
