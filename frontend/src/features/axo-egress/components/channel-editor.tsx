import { useMemo, useState, type FormEvent } from 'react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { Button } from '@/components/ui/button';
import { Label } from '@/components/ui/label';
import { Sheet, SheetContent, SheetHeader, SheetTitle, SheetDescription } from '@/components/ui/sheet';
import { buildGUID } from '@/lib/utils';
import { ChannelEgressFields } from '@/features/channels/components/channel-egress-fields';
import { ChannelFixedExitField } from '@/features/channels/components/channel-fixed-exit-field';
import { fixedExitFeedback, useChannelExitOptions } from '@/features/channels/data/channel-exit-options';
import { useChannelDetails } from '@/features/channels/data/channels';
import type { OverrideOperation } from '@/features/channels/data/schema';
import { channelConfigToGraphQL, needsEgressAccount, sameEgressSnapshot } from '@/features/channels/utils/egress';
import { mergeOverrideHeaders } from '@/features/channels/utils/merge';
import { type ChannelConfig, type EgressChannel, type SiteAccount, type TransportProfile, useSaveChannel } from '../data/egress';
import { egressControlsClassName, ErrorNotice, selectClassName } from './shared';

export function ChannelEditor({ channel, accounts, profiles, onClose }: {
  channel: EgressChannel;
  accounts: SiteAccount[];
  profiles: TransportProfile[];
  onClose: () => void;
}) {
  const { t } = useTranslation();
  const [config, setConfig] = useState<ChannelConfig>({ ...channel.config });
  const [originalBindings] = useState(() => channel.credentials.map((key) => ({ credential_id: key.id, account_id: key.account_id || 0 })));
  const [bindings, setBindings] = useState(originalBindings);
  const [beforeStrict, setBeforeStrict] = useState(originalBindings);
  const bindingsChanged = bindings.some((b, i) => b.account_id !== originalBindings[i].account_id);
  const strict = config.isolation === 'strict';
  const nativeTurnRecoverySupported = channel.type === 'openai_responses' || (!!channel.native_turn_recovery_available && !needsEgressAccount(config));
  const newRecoveryChoice = !!config.native_turn_recovery && !channel.config.native_turn_recovery;
  const exits = useChannelExitOptions(strict);
  const counts = useMemo(() => {
    const result = new Map<number, number>();
    for (const { account_id } of bindings) if (account_id > 0) result.set(account_id, (result.get(account_id) ?? 0) + 1);
    return result;
  }, [bindings]);
  const feedback = fixedExitFeedback(exits.status, exits.data, counts, '');
  const exitBlocked = strict && (bindingsChanged || channel.config.isolation !== 'strict') && feedback !== 'inherited';
  const [templateHeaderOperations, setTemplateHeaderOperations] = useState<OverrideOperation[] | undefined>();
  const [preparing, setPreparing] = useState(false);
  const details = useChannelDetails(buildGUID('Channel', String(channel.id)), { enabled: false });
  const save = useSaveChannel();
  const busy = preparing || save.isPending;
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (needsEgressAccount(config) && (!bindings.length || bindings.some((binding) => binding.account_id <= 0))) {
      toast.error(t('channels.dialogs.egress.accountRequired'));
      return;
    }
    if (exitBlocked) {
      toast.error(t(`channels.fixedExit.${feedback}`));
      return;
    }
    if (config.persona === 'headers' && !config.header_template_id) {
      toast.error(t('channels.dialogs.egress.templateRequired'));
      return;
    }
    if (newRecoveryChoice && !nativeTurnRecoverySupported) {
      toast.error(t('axoEgress.channel.nativeTurnRecoveryInactive'));
      return;
    }
    setPreparing(true);
    try {
      const latest = await details.refetch();
      if (latest.error || !latest.data) throw new Error(t('channels.dialogs.egress.snapshotFailed'));
      if (newRecoveryChoice && (latest.data.type !== channel.type || (latest.data.type !== 'openai_responses' && !latest.data.nativeTurnRecoveryAvailable))) throw new Error(t('channels.dialogs.egress.conflict'));
      const original = {
        config: channelConfigToGraphQL(channel.config),
        bindings: originalBindings.filter((b) => b.account_id > 0).map((b) => ({ credentialID: b.credential_id, accountID: b.account_id })),
      };
      if (!sameEgressSnapshot(original, latest.data.settings?.axoEgress)) throw new Error(t('channels.dialogs.egress.conflict'));
      const headerOverrides = templateHeaderOperations === undefined ? undefined
        : mergeOverrideHeaders(latest.data.settings?.headerOverrideOperations ?? [], templateHeaderOperations);
      await save.mutateAsync({ id: channel.id, config, bindings: bindingsChanged ? bindings : undefined, header_override_operations: headerOverrides });
      toast.success(t('axoEgress.channel.saved'));
      onClose();
    } catch (error) {
      toast.error(t('axoEgress.channel.saveFailed', { error: error instanceof Error ? error.message : String(error) }));
    } finally {
      setPreparing(false);
    }
  };

  return (
    <Sheet open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <SheetContent className={`w-full overflow-y-auto sm:max-w-2xl ${egressControlsClassName}`}>
        <SheetHeader>
          <SheetTitle className='text-left [overflow-wrap:anywhere]'>{channel.name} · {t('axoEgress.channel.title')}</SheetTitle>
          <SheetDescription className='text-foreground'>{t('axoEgress.channel.onlyScope')}</SheetDescription>
        </SheetHeader>
        <form className='space-y-6 px-5 pb-6' onSubmit={submit}>
          <ChannelEgressFields
            config={config}
            onChange={(next) => {
              if (!strict && next.isolation === 'strict') setBeforeStrict(bindings);
              if (strict && next.isolation !== 'strict') setBindings(beforeStrict);
              if (next.persona !== 'headers' || next.header_template_id !== config.header_template_id) {
                setTemplateHeaderOperations(undefined);
              }
              setConfig(next);
            }}
            profiles={profiles}
            nativeGeminiPrimary={channel.api_formats?.[0] === 'gemini/contents' && channel.type !== 'antigravity'}
            nativeTurnRecoverySupported={nativeTurnRecoverySupported}
            disabled={busy}
            onTemplateSelect={(template) => {
              setConfig((current) => ({ ...current, header_template_id: template.id }));
              setTemplateHeaderOperations(template.headerOverrideOperations);
            }}
            fixedExitControls={strict && <ChannelFixedExitField directory={exits.data} status={exits.status} counts={counts} draft=''
              reload={exits.reload} refreshing={exits.refreshing} disabled={busy} />}
            accountControls={<section className='space-y-3'>
              <h3 className='text-base font-bold'>{t('axoEgress.channel.bindings')}</h3>
              <p className='text-sm'>{t('axoEgress.bindingsHint')}</p>
              {channel.credentials.length === 0 && <p>{t('axoEgress.matrix.noKeys')}</p>}
              {channel.credentials.length > 0 && <div className='divide-y rounded-lg border'>
                <div className='text-muted-foreground grid grid-cols-[minmax(0,2fr)_minmax(0,3fr)] gap-3 px-3 py-2 text-sm'>
                  <span>{t('axoEgress.matrix.key')}</span>
                  <span>{t('axoEgress.matrix.account')}</span>
                </div>
                {channel.credentials.map((key, index) => (
                  <div className='grid min-w-0 grid-cols-[minmax(0,2fr)_minmax(0,3fr)] items-center gap-3 px-3 py-2' key={key.id}>
                    <Label htmlFor={`binding-${index}`} className='block min-w-0 text-sm [overflow-wrap:anywhere]'>
                      {key.label}{key.masked && <span className='text-muted-foreground block font-mono font-normal'>{key.masked}</span>}
                      {!key.enabled && <span className='text-muted-foreground block'>{t('axoEgress.channel.keyDisabled')}</span>}
                    </Label>
                    <select id={`binding-${index}`} data-testid='channel-egress-account' className={selectClassName} value={bindings[index].account_id} disabled={busy || (strict && exits.status !== 'ready')} onChange={(event) => setBindings((current) => current.map((binding) => binding.credential_id === key.id ? { ...binding, account_id: Number(event.target.value) } : binding))}>
                      <option value={0}>{t('axoEgress.matrix.unbound')}</option>
                      {key.account_id > 0 && !accounts.some((account) => account.id === key.account_id) && <option value={key.account_id}>{t('axoEgress.missingAccount')}</option>}
                      {accounts.map((account) => <option key={account.id} value={account.id}>{account.name}{account.site ? ` · ${account.site}` : ''}</option>)}
                    </select>
                  </div>
                ))}
              </div>}
            </section>}
          />
          {save.error && <ErrorNotice error={save.error} />}
          <Button type='submit' data-testid='channel-submit-button' disabled={busy || exitBlocked || (newRecoveryChoice && !nativeTurnRecoverySupported)}>{t(busy ? 'axoEgress.channel.saving' : 'axoEgress.channel.save')}</Button>
        </form>
      </SheetContent>
    </Sheet>
  );
}
