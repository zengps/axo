import { useId, useLayoutEffect, useRef, useState, useSyncExternalStore } from 'react';
import { onlineManager } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';
import { Label } from '@/components/ui/label';
import { duplicateExitNames, exclusiveExitAccount, type BoundExitDirectory, type BoundExitResult, type BoundExitTarget } from '../data/channel-exit-options';

const subscribeOnline = (notify: () => void) => onlineManager.subscribe(notify);
const isOnline = () => onlineManager.isOnline() && globalThis.navigator?.onLine !== false;
type Draft = { revision: string; url: string };

// Separate from RHF: neither Enter in the channel form nor its Save button can submit this draft.
export function ChannelBoundExitEditor({ exits, target, disabled }: {
  exits: BoundExitDirectory; target: BoundExitTarget; disabled: boolean;
}) {
  const { t } = useTranslation();
  const id = useId();
  const online = useSyncExternalStore(subscribeOnline, isOnline, isOnline);
  const account = exclusiveExitAccount(exits.data, target);
  const presets = exits.data?.presets ?? [];
  const [draft, setDraft] = useState<Draft | null>(null);
  const [notice, setNotice] = useState<BoundExitResult>();
  const [saving, setSaving] = useState(false);
  const busy = useRef(false);
  const mounted = useRef(false);
  const activeDraft = useRef<Draft | null>(null);
  useLayoutEffect(() => { mounted.current = true; return () => { mounted.current = false; }; }, []);

  const allowed = exits.status === 'ready' && !exits.refreshing && online && account &&
    exits.rejectedRevision(target.accountID) !== account.revision && presets.some((p) => p.url !== account.exitURL);
  // Never silently bind an old selection to a refreshed revision or a removed preset.
  if (draft && (!allowed || disabled || draft.revision !== account?.revision || (draft.url && !presets.some((p) => p.url === draft.url)))) {
    setDraft(null);
  }
  useLayoutEffect(() => {
    activeDraft.current = draft;
    return () => { activeDraft.current = null; };
  }, [draft]);
  const submit = async () => {
    if (!allowed || disabled || !mounted.current || activeDraft.current !== draft || !draft?.url || draft.revision !== account.revision || draft.url === account.exitURL || busy.current) return;
    activeDraft.current = null;
    busy.current = true;
    setSaving(true);
    setDraft(null);
    try {
      const result = await exits.changeBoundExit(target, draft.revision, draft.url);
      if (mounted.current) setNotice(result);
    } finally {
      busy.current = false;
      if (mounted.current) setSaving(false);
    }
  };

  const repeated = draft && duplicateExitNames(presets);
  return <>
    {allowed && <Button type='button' variant='outline' size='sm' data-testid='channel-bound-exit-change'
      aria-expanded={!!draft} aria-controls={draft ? id : undefined} disabled={disabled || saving}
      onClick={() => { setNotice(undefined); setDraft(draft ? null : { revision: account.revision, url: '' }); }}>
      {t('channels.fixedExit.change')}
    </Button>}
    {allowed && draft && <fieldset id={id} className='min-w-0 space-y-2 rounded-md border p-3'>
      <legend className='break-words px-1 text-sm'>{t('channels.fixedExit.impact', { account: account.name || `#${account.id}`, count: account.bindingCount })}</legend>
      <Label htmlFor={`${id}-preset`}>{t('channels.fixedExit.newPreset')}</Label>
      <select id={`${id}-preset`} data-testid='channel-bound-exit-preset' value={draft.url} disabled={disabled || saving}
        className='border-input bg-background h-9 w-full rounded-md border px-3 text-base'
        onChange={(event) => setDraft({ ...draft, url: event.target.value })}>
        <option value=''>{t('channels.fixedExit.placeholder')}</option>
        {presets.filter((p) => p.url !== account.exitURL).map((p) => repeated?.has(p.name)
          ? <optgroup key={p.url} label={p.url}><option value={p.url}>{p.name}</option></optgroup>
          : <option key={p.url} value={p.url}>{p.name}</option>)}
      </select>
      <div className='flex flex-wrap gap-2'>
        <Button type='button' size='sm' data-testid='channel-bound-exit-confirm' disabled={disabled || saving || !draft.url} onClick={submit}>
          {t('channels.fixedExit.confirmChange')}
        </Button>
        <Button type='button' variant='ghost' size='sm' data-testid='channel-bound-exit-cancel' onClick={() => setDraft(null)}>{t('common.buttons.cancel')}</Button>
      </div>
    </fieldset>}
    {saving && <p role='status' className='text-sm'>{t('common.buttons.saving')}</p>}
    {notice && <p role={notice === 'updated' ? 'status' : 'alert'} className='text-sm'>{t(`channels.fixedExit.${notice === 'failed' ? 'changeFailed' : notice}`)}</p>}
  </>;
}
