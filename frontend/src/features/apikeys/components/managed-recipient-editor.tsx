import { useId, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Switch } from '@/components/ui/switch';
import type { ManagedRecipient, RecipientChange, RecipientChannel } from '../data/managed-recipients';
import { createApiKeyInputSchema } from '../data/schema';

export type RecipientAction = { kind: 'create' } | { kind: 'update' | 'issue'; target: ManagedRecipient };

export function MetadataStatus({ status }: { status: string }) {
  const { t } = useTranslation();
  return <Badge variant='outline'>{['enabled', 'disabled', 'archived'].includes(status) ? t(`apikeys.status.${status}`) : status}</Badge>;
}

function ChannelPicker({ channels, ids, setIds, disabled }: {
  channels: RecipientChannel[]; ids: number[]; setIds: (ids: number[]) => void; disabled: boolean;
}) {
  const { t } = useTranslation();
  const [search, setSearch] = useState('');
  const prefix = useId();
  const term = search.trim().toLowerCase();
  const choices = channels.filter(({ name, id }) => name.toLowerCase().includes(term) || String(id).includes(term));
  const missing = ids.filter((id) => !channels.some((channel) => channel.id === id));
  const choice = (id: number, name: string, status?: string) => (
    <Label key={id} htmlFor={`${prefix}-${id}`} className='hover:bg-muted flex cursor-pointer items-center gap-2 rounded p-2'>
      <Checkbox id={`${prefix}-${id}`} data-channel-id={id} disabled={disabled} checked={ids.includes(id)}
        onCheckedChange={(checked) => setIds(checked === true ? [...ids.filter((item) => item !== id), id] : ids.filter((item) => item !== id))} />
      <span className='min-w-0 flex-1 break-words'>{name} <code className='text-muted-foreground text-xs'>#{id}</code></span>
      {status && <MetadataStatus status={status} />}
    </Label>
  );
  return (
    <fieldset className='min-w-0 space-y-2'>
      <legend className='text-sm font-medium'>{t('apikeys.managed.channels')}</legend>
      {channels.length > 0 && (
        <Input aria-label={t('apikeys.managed.findChannel')} placeholder={t('apikeys.managed.findChannel')}
          value={search} onChange={(e) => setSearch(e.target.value)} autoComplete='off' />
      )}
      <div className='max-h-56 overflow-y-auto rounded-md border p-1'>
        {missing.map((id) => choice(id, t('apikeys.managed.missingChannel')))}
        {choices.map((channel) => choice(channel.id, channel.name, channel.status))}
        {!choices.length && <p className='text-muted-foreground p-2 text-sm'>{t('apikeys.managed.noChoices')}</p>}
      </div>
      <p className='text-muted-foreground text-xs' role='status'>
        {ids.length ? t('apikeys.managed.selected', { count: ids.length }) : t('apikeys.managed.zero')}
      </p>
      {missing.length > 0 && <p className='text-destructive text-sm'>{t('apikeys.managed.removeMissing')}</p>}
    </fieldset>
  );
}

export function RecipientEditor({ action, channels, busy, onCancel, onSubmit }: {
  action: RecipientAction; channels: RecipientChannel[]; busy: boolean;
  onCancel: () => void; onSubmit: (change: RecipientChange) => void;
}) {
  const { t } = useTranslation();
  const prefix = useId();
  const target = action.kind !== 'create' ? action.target : null;
  const [name, setName] = useState('');
  const [ids, setIds] = useState<number[]>(target?.channel_ids ?? []);
  const [enabled, setEnabled] = useState(target?.enabled ?? true);
  // Both display names and Key names have the service's 1–64 printable-character limit.
  // Names are never used to look up a recipient or to construct a channel filter.
  const parsed = createApiKeyInputSchema.shape.recipientLabel.safeParse(name);
  const normalized = parsed.success ? parsed.data : undefined;
  const validName = action.kind === 'update' || !!normalized;
  const validChannels = ids.every((id) => channels.some((c) => c.id === id));
  const unchanged = action.kind === 'update' && enabled === action.target.enabled &&
    ids.length === action.target.channel_ids.length && ids.every((id) => action.target.channel_ids.includes(id));
  const canSubmit = !busy && validName && validChannels && !unchanged;
  const title = t(action.kind === 'issue' ? 'apikeys.managed.issue' : action.kind === 'create' ? 'apikeys.managed.add' : 'apikeys.managed.edit');
  return (
    <form aria-label={title} data-testid='managed-recipient-form' className='space-y-4 rounded-lg border p-4'
      onSubmit={(e) => {
        e.preventDefault();
        if (!canSubmit) return;
        if (action.kind === 'update') onSubmit({ kind: 'update', id: action.target.id, revision: action.target.revision, enabled, channel_ids: ids });
        else if (action.kind === 'issue' && normalized) onSubmit({ kind: 'issue', id: action.target.id, revision: action.target.revision, name: normalized });
        else if (action.kind === 'create' && normalized) onSubmit({ kind: 'create', name: normalized, channel_ids: ids });
      }}>
      <h3 className='font-semibold'>{title}</h3>
      {target && <p className='break-all text-sm'>{target.name} <code className='text-muted-foreground text-xs'>{target.id}</code></p>}
      {action.kind !== 'update' && (
        <div className='space-y-2'>
          <Label htmlFor={`${prefix}-name`}>{t(action.kind === 'issue' ? 'apikeys.managed.keyName' : 'apikeys.managed.name')}</Label>
          <Input id={`${prefix}-name`} name='name' autoComplete='off' required disabled={busy} aria-invalid={!!name && !validName}
            value={name} onChange={(e) => setName(e.target.value)} />
          {!!name && !validName && <p className='text-destructive text-sm'>{t('apikeys.managed.nameRule')}</p>}
        </div>
      )}
      {action.kind === 'update' && (
        <Label htmlFor={`${prefix}-enabled`}>
          <Switch id={`${prefix}-enabled`} checked={enabled} onCheckedChange={setEnabled} disabled={busy} />
          {t('apikeys.managed.enablePerson')}
        </Label>
      )}
      {action.kind === 'issue' ? (
        <div className='space-y-2 text-sm'>
          <p className='font-medium'>{t('apikeys.managed.channels')}</p>
          <div className='flex flex-wrap gap-1'>
            {action.target.channel_ids.map((id) => <Badge variant='outline' key={id}>
              {channels.find((channel) => channel.id === id)?.name ?? t('apikeys.managed.missingChannel')} #{id}
            </Badge>)}
          </div>
          <p className='text-muted-foreground'>{t('apikeys.managed.issueHint')}</p>
        </div>
      ) : <ChannelPicker channels={channels} ids={ids} setIds={setIds} disabled={busy} />}
      <div className='flex flex-wrap justify-end gap-2'>
        <Button type='button' variant='outline' onClick={onCancel} disabled={busy}>{t('common.buttons.cancel')}</Button>
        <Button data-testid='managed-recipient-submit' type='submit' disabled={!canSubmit}>
          {busy ? t('common.buttons.processing') : action.kind === 'issue' ? title : t('common.buttons.save')}
        </Button>
      </div>
    </form>
  );
}
