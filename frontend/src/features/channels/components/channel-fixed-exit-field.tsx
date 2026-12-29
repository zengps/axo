import { useId, useMemo, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';
import { Label } from '@/components/ui/label';
import { duplicateExitNames, fixedExitFeedback, type ChannelExitOptions, type ExitDirectoryStatus } from '../data/channel-exit-options';

export function ChannelFixedExitField({ directory, status, counts, draft, onSelect, reload, refreshing, disabled, newKeysNeedAccount, saveRejected, noCredential, children }: {
  directory?: ChannelExitOptions;
  status: ExitDirectoryStatus;
  counts: Map<number, number>;
  draft: string;
  onSelect?: (url: string) => void;
  reload: () => void;
  refreshing: boolean;
  disabled?: boolean;
  newKeysNeedAccount?: boolean;
  saveRejected?: boolean;
  noCredential?: boolean;
  children?: ReactNode;
}) {
  const id = useId();
  const { t } = useTranslation();
  const presets = directory?.presets ?? [];
  const feedback = !onSelect && !counts.size && status === 'ready' ? 'selectAccount' : newKeysNeedAccount && status === 'ready' ? 'chooseAccountForKeys'
    : fixedExitFeedback(status, directory, counts, draft);
  const multiple = counts.size > 1;
  const inherited = counts.size > 0;
  const bound = [...counts].map(([accountID, count]) => ({ accountID, count, account: directory?.accounts.find((a) => a.id === accountID) }));
  const only = bound.length === 1 ? bound[0].account : undefined;
  const selected = only?.exitURL || (inherited ? '' : draft);
  const selectedPreset = presets.find((p) => p.url === selected);
  const repeated = useMemo(() => duplicateExitNames(directory?.presets ?? []), [directory?.presets]);
  const feedbackId = `${id}-feedback`;
  return <section className='min-w-0 space-y-2 rounded-md border p-3'>
    <div className='flex items-center justify-between gap-3'>
      <Label htmlFor={id} className='text-base font-semibold'>{t('channels.fixedExit.label')}</Label>
      <Button type='button' variant='ghost' size='sm' onClick={reload} disabled={disabled || refreshing} data-testid='channel-fixed-exit-reload'>
        {t('channels.fixedExit.reload')}
      </Button>
    </div>
    <select id={id} data-testid='channel-fixed-exit' aria-describedby={feedbackId}
      className='border-input bg-background h-9 w-full rounded-md border px-3 text-base'
      value={status === 'ready' ? selected : ''} onChange={(e) => onSelect?.(e.target.value)}
      disabled={disabled || inherited || !onSelect || status !== 'ready' || presets.length === 0}>
      {inherited ? <option value={status === 'ready' ? selected : ''}>{selectedPreset?.name || t(`channels.fixedExit.${
        multiple ? 'perAccount' : status !== 'ready' ? 'unknown' : selected ? 'unlisted' : 'notBound'
      }`)}</option> : <>
        <option value=''>{t(onSelect ? 'channels.fixedExit.placeholder' : 'channels.fixedExit.notBound')}</option>
        {status === 'ready' && draft && !selectedPreset && <option value={draft} disabled>{t('channels.fixedExit.removedOption')}</option>}
        {onSelect && presets.map((p) => repeated.has(p.name)
          ? <optgroup key={p.url} label={p.url}><option value={p.url}>{p.name}</option></optgroup>
          : <option key={p.url} value={p.url}>{p.name}</option>)}
      </>}
    </select>
    <div id={feedbackId} data-testid='channel-fixed-exit-feedback' aria-live='polite' className='text-muted-foreground space-y-1 text-sm'>
      <p>{t(`channels.fixedExit.${feedback}`)}</p>
      {noCredential && <p>{t('channels.fixedExit.noCredential')}</p>}
      {status === 'ready' && bound.some(({ account }) => (account?.channelIDs.length ?? 0) > 1) && <p>{t('channels.fixedExit.sharedReadOnly')}</p>}
      {saveRejected && <p role='alert' className='text-destructive'>{t('channels.fixedExit.saveRejected')}</p>}
      {inherited && status !== 'ready' && <p>{t('channels.fixedExit.retainUnknown', { count: counts.size })}</p>}
      {only?.exitURL && !selectedPreset && <p className='break-all'>{t('channels.fixedExit.oldAddress', { address: only.exitURL })}</p>}
      {selectedPreset && repeated.has(selectedPreset.name) && <p className='break-all'>{t('channels.fixedExit.sameNameAddress', { address: selected })}</p>}
      {multiple && status === 'ready' && <ul className='list-disc space-y-1 pl-5'>{bound.map(({ accountID, account, count }) => {
        const preset = account?.exitURL && presets.find((p) => p.url === account.exitURL);
        return <li key={accountID} className='break-words'>
          {t('channels.fixedExit.binding', { account: account?.name || `#${accountID}`, count })}{' '}
          {preset ? preset.name : account?.exitURL ? t('channels.fixedExit.oldAddress', { address: account.exitURL }) : t('channels.fixedExit.notBound')}
        </li>;
      })}</ul>}
    </div>
    {inherited && <p className='text-muted-foreground text-sm'>{t('channels.fixedExit.accountReadOnly')}</p>}
    {children}
  </section>;
}
