import { useState } from 'react';
import { useForm } from 'react-hook-form';
import { zodResolver } from '@hookform/resolvers/zod';
import { IconEye, IconEyeOff, IconPlus, IconSettings } from '@tabler/icons-react';
import { useTranslation } from 'react-i18next';
import { usePermissions } from '@/hooks/usePermissions';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Form, FormControl, FormDescription, FormField, FormItem, FormLabel, FormMessage } from '@/components/ui/form';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Switch } from '@/components/ui/switch';
import { ScopesSelect } from '@/components/scopes-select';
import { useUpdateApiKey } from '../data/apikeys';
import { isManagedKeyReference } from '../data/managed-key-reference';
import { type ApiKey, type UpdateApiKeyInput, type UpdateApiKeyProfilesInput, updateApiKeyInputSchemaFactory } from '../data/schema';
import { ApiKeyProfilesDialog } from './apikeys-profiles-dialog';

interface ApiKeysEditDialogProps {
  initial: ApiKey & { editVersion: string };
  onClose: () => void;
}

export function ApiKeysEditDialog({ initial, onClose }: ApiKeysEditDialogProps) {
  const { t } = useTranslation();
  const { isOwner, apiKeyPermissions } = usePermissions();
  const update = useUpdateApiKey();
  // The parent mounts once per key. Refetches must not replace an in-progress draft or its revision.
  const [apiKey] = useState(initial);
  const [showApiKey, setShowApiKey] = useState(false);
  const [dialogContent, setDialogContent] = useState<HTMLDivElement | null>(null);
  const [ipEnabled, setIpEnabled] = useState(!!apiKey.allowedIps?.length);
  const [ipInput, setIpInput] = useState(() => apiKey.allowedIps?.join(', ') ?? '');
  const [editingProfiles, setEditingProfiles] = useState(false);
  const [profileDraft, setProfileDraft] = useState<UpdateApiKeyProfilesInput | null>(null);
  const [activeProfile, setActiveProfile] = useState(apiKey.profiles?.activeProfile ?? '');
  const profiles = profileDraft?.profiles ?? apiKey.profiles?.profiles ?? [];
  const service = apiKey.type === 'service_account';
  const managed = isManagedKeyReference(apiKey.key);
  const editNote = isOwner && !managed && (apiKey.type === 'user' || service);
  const form = useForm<UpdateApiKeyInput>({
    resolver: zodResolver(updateApiKeyInputSchemaFactory(t)),
    defaultValues: {
      name: apiKey.name,
      recipientLabel: editNote ? (apiKey.recipientLabel ?? '') : undefined,
      scopes: apiKey.scopes ?? [],
    },
  });

  const onSubmit = (data: UpdateApiKeyInput) => {
    if (!apiKeyPermissions.canWrite || update.isPending) return;
    const input: UpdateApiKeyInput & { clearAllowedIps?: boolean; clearScopes?: boolean } = {};
    if (form.getFieldState('name').isDirty && data.name !== apiKey.name) input.name = data.name;
    if (editNote && data.recipientLabel !== (apiKey.recipientLabel ?? '')) input.recipientLabel = data.recipientLabel;
    if (service && form.getFieldState('scopes').isDirty) {
      if (data.scopes?.length) input.scopes = data.scopes;
      else input.clearScopes = true;
    }
    if (ipEnabled) {
      const ips = ipInput
        .split(',')
        .map((ip) => ip.trim())
        .filter(Boolean);
      if (!ips.length) {
        form.setError('allowedIps', { message: t('apikeys.dialogs.edit.ipRequired') });
        return;
      }
      if (ips.join(',') !== apiKey.allowedIps?.join(',')) input.allowedIps = ips;
    } else if (apiKey.allowedIps?.length) {
      input.clearAllowedIps = true;
    }
    const changedProfile = activeProfile !== (apiKey.profiles?.activeProfile ?? '');
    if (!profileDraft && !changedProfile && !Object.keys(input).length) {
      onClose();
      return;
    }
    update.mutate(
      {
        id: apiKey.id,
        expectedUpdatedAt: apiKey.editVersion,
        input,
        profiles: profileDraft || changedProfile ? { activeProfile, profiles: profileDraft?.profiles } : undefined,
      },
      { onSuccess: onClose }
    );
  };

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !update.isPending) onClose();
      }}
    >
      <DialogContent
        ref={setDialogContent}
        className='flex max-h-[90dvh] flex-col overflow-hidden sm:max-w-[600px]'
        showCloseButton={!update.isPending}
      >
        <DialogHeader className='text-left'>
          <DialogTitle>{t('apikeys.dialogs.edit.title')}</DialogTitle>
          <DialogDescription>{t('apikeys.dialogs.edit.description')}</DialogDescription>
        </DialogHeader>
        <Form {...form}>
          <form onSubmit={form.handleSubmit(onSubmit)} className='flex min-h-0 flex-col gap-4'>
            <fieldset disabled={update.isPending} className='min-h-0 min-w-0 space-y-4 overflow-y-auto px-1 py-1'>
              <div className='grid items-start gap-4 sm:grid-cols-2'>
                <FormField
                  control={form.control}
                  name='name'
                  render={({ field }) => (
                    <FormItem className={editNote || managed ? 'min-w-0' : 'sm:col-span-2'}>
                      <FormLabel>{t('apikeys.dialogs.fields.name.label')}</FormLabel>
                      <FormControl>
                        <Input {...field} placeholder={t('apikeys.dialogs.fields.name.placeholder')} />
                      </FormControl>
                      <FormMessage />
                    </FormItem>
                  )}
                />
                {editNote && (
                  <FormField
                    control={form.control}
                    name='recipientLabel'
                    render={({ field }) => (
                      <FormItem className='min-w-0'>
                        <FormLabel>{t('apikeys.dialogs.fields.recipientLabel.label')}</FormLabel>
                        <FormControl>
                          <Input {...field} placeholder={t('apikeys.dialogs.fields.recipientLabel.placeholder')} />
                        </FormControl>
                        <FormDescription className='text-xs'>{t('apikeys.dialogs.edit.noteHint')}</FormDescription>
                        <FormMessage />
                      </FormItem>
                    )}
                  />
                )}
                {managed && (
                  <div className='grid min-w-0 gap-2'>
                    <Label htmlFor='managed-recipient'>{t('apikeys.columns.recipientLabel')}</Label>
                    <Input id='managed-recipient' readOnly value={apiKey.recipientLabel ?? ''} />
                  </div>
                )}
              </div>
              <div className='grid min-w-0 gap-2'>
                <Label htmlFor='key-active-profile'>{t('apikeys.profiles.activeProfile')}</Label>
                <div className='flex min-w-0 items-center gap-2'>
                  <Select
                    value={activeProfile}
                    disabled={!profiles.length}
                    onValueChange={(value) => {
                      // The native form control briefly reports an empty value while new or renamed options mount.
                      if (value) setActiveProfile(value);
                    }}
                  >
                    <SelectTrigger id='key-active-profile' className='min-w-0 flex-1'>
                      <SelectValue placeholder={t('apikeys.columns.noActiveProfile')} />
                    </SelectTrigger>
                    <SelectContent>
                      {profiles.map((profile) => (
                        <SelectItem key={profile.name} value={profile.name}>
                          {profile.name}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <Button type='button' variant='outline' onClick={() => setEditingProfiles(true)}>
                    {profiles.length ? <IconSettings /> : <IconPlus />}
                    {t(profiles.length ? 'apikeys.dialogs.edit.editProfiles' : 'apikeys.profiles.addProfile')}
                  </Button>
                </div>
              </div>
              {service && (
                <FormField
                  control={form.control}
                  name='scopes'
                  render={({ field }) => (
                    <FormItem>
                      <FormLabel>{t('apikeys.dialogs.fields.scopes.label')}</FormLabel>
                      <FormControl>
                        <ScopesSelect value={field.value ?? []} onChange={field.onChange} portalContainer={dialogContent} />
                      </FormControl>
                    </FormItem>
                  )}
                />
              )}
              <div className='space-y-3 rounded-lg border p-3'>
                <div className='flex items-center justify-between gap-3'>
                  <div className='space-y-1'>
                    <Label htmlFor='key-ip-limit'>{t('apikeys.dialogs.fields.ipRestriction.label')}</Label>
                    <p className='text-muted-foreground text-xs'>{t('apikeys.dialogs.fields.ipRestriction.description')}</p>
                  </div>
                  <Switch id='key-ip-limit' checked={ipEnabled} onCheckedChange={setIpEnabled} />
                </div>
                {ipEnabled && (
                  <FormField
                    control={form.control}
                    name='allowedIps'
                    render={() => (
                      <FormItem>
                        <FormLabel>{t('apikeys.dialogs.fields.ipRestriction.cidrsLabel')}</FormLabel>
                        <FormControl>
                          <Input
                            placeholder={t('apikeys.dialogs.fields.ipRestriction.cidrsPlaceholder')}
                            value={ipInput}
                            onChange={(e) => setIpInput(e.target.value)}
                          />
                        </FormControl>
                        <FormDescription>{t('apikeys.dialogs.fields.ipRestriction.cidrsDescription')}</FormDescription>
                        <FormMessage />
                      </FormItem>
                    )}
                  />
                )}
              </div>
              <div>
                <div className='flex items-center justify-between'>
                  <span className='text-muted-foreground text-sm font-medium'>{t('apikeys.dialogs.fields.key.label')}</span>
                  {!managed && (
                    <Button type='button' variant='ghost' size='sm' onClick={() => setShowApiKey(!showApiKey)} className='h-6 px-2'>
                      {showApiKey ? <IconEyeOff className='h-3 w-3' /> : <IconEye className='h-3 w-3' />}
                      <span className='text-xs'>{t(showApiKey ? 'apikeys.actions.hide' : 'apikeys.actions.show')}</span>
                    </Button>
                  )}
                </div>
                <p className='text-foreground mt-1 font-mono text-sm break-all'>
                  {managed ? t('apikeys.managed.reference') : showApiKey ? apiKey.key : '••••••••••••••••••••••••'}
                </p>
              </div>
            </fieldset>
            <DialogFooter className='flex-row justify-end gap-2 border-t pt-4'>
              <Button type='button' variant='outline' onClick={onClose} disabled={update.isPending}>
                {t('common.buttons.cancel')}
              </Button>
              <Button type='submit' disabled={update.isPending || !apiKeyPermissions.canWrite}>
                {t(update.isPending ? 'common.buttons.saving' : 'common.buttons.save')}
              </Button>
            </DialogFooter>
          </form>
        </Form>
        {editingProfiles && (
          <ApiKeyProfilesDialog
            open
            draft
            onOpenChange={setEditingProfiles}
            initialData={profiles.length ? { activeProfile, profiles } : undefined}
            onSubmit={(data, contentChanged) => {
              if (contentChanged) setProfileDraft(data);
              setActiveProfile(data.activeProfile);
              setEditingProfiles(false);
            }}
          />
        )}
      </DialogContent>
    </Dialog>
  );
}
