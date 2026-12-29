import { useId, useState, type FormEvent } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { buildGUID } from '@/lib/utils';
import { useChannelDetails, useUpdateChannel } from '@/features/channels/data/channels';
import { channelConfigFromGraphQL } from '@/features/channels/utils/egress';
import { mergeChannelSettingsForUpdate } from '@/features/channels/utils/merge';
import { channelUserAgentPatch, readChannelUserAgent, type EditableUserAgentMode } from '../data/channel-user-agent';
import type { EgressChannel, TransportProfile } from '../data/egress';
import { MetadataValue } from './metadata-value';
import { egressControlsClassName, ErrorNotice, selectClassName } from './shared';

export function ChannelUserAgentEditor({ channel, profiles, onConfigure, onClose }: {
  channel: EgressChannel;
  profiles: TransportProfile[];
  onConfigure: (channel: EgressChannel) => void;
  onClose: () => void;
}) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const id = useId();
  const [mode, setMode] = useState<EditableUserAgentMode>();
  const [value, setValue] = useState<string>();
  const [preparing, setPreparing] = useState(false);
  const [error, setError] = useState<unknown>();
  const guid = buildGUID('Channel', String(channel.id));
  const details = useChannelDetails(guid);
  const save = useUpdateChannel();
  const busy = preparing || save.isPending;
  const unavailable = busy || details.isFetching || !details.data || Boolean(details.error);
  const config = channelConfigFromGraphQL(details.data?.settings?.axoEgress?.config);
  const completePersona = config.persona === 'claude-code' || config.persona === 'codex-cli';
  const profile = completePersona ? profiles.find((item) => config.profile_id ? item.id === config.profile_id : item.family === config.persona && item.is_default) : undefined;
  const current = readChannelUserAgent(details.data?.settings);
  const selectedMode = mode ?? current.mode;
  const customValue = value ?? current.value;

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (unavailable || completePersona) return;
    if (selectedMode === 'rules' || selectedMode === 'gateway-default') {
      setError(t('axoEgress.agent.chooseMode'));
      return;
    }
    if (selectedMode === 'custom' && (!customValue.trim() || /[\r\n]/.test(customValue))) {
      setError(t('axoEgress.agent.customRequired'));
      return;
    }
    setPreparing(true);
    setError(undefined);
    try {
      // Merge only the requested UA change into a fresh full settings snapshot.
      const latest = await details.refetch();
      if (latest.error) throw latest.error;
      if (!latest.data) throw new Error(t('channels.dialogs.egress.snapshotFailed'));
      const persona = latest.data.settings?.axoEgress?.config.persona;
      if (persona === 'claude-code' || persona === 'codex-cli') {
        throw new Error(t('axoEgress.agent.profileChanged'));
      }
      await save.mutateAsync({
        id: guid,
        input: {
          settings: mergeChannelSettingsForUpdate(latest.data.settings, channelUserAgentPatch(latest.data.settings, selectedMode, customValue)),
        },
      });
      // useUpdateChannel already invalidates the channel list and detail queries.
      await queryClient.invalidateQueries({ queryKey: ['axo', 'egress', 'state'] });
      onClose();
    } catch (cause) {
      setError(cause);
    } finally {
      setPreparing(false);
    }
  };

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent data-user-agent-editor='' className={`max-h-[85vh] overflow-y-auto sm:max-w-2xl ${egressControlsClassName}`}>
        <DialogHeader>
          <DialogTitle className='text-left [overflow-wrap:anywhere]'>{channel.name} · {t('axoEgress.agent.edit')}</DialogTitle>
          <DialogDescription>{t('axoEgress.agent.channelOnly')}</DialogDescription>
        </DialogHeader>
          <form data-user-agent-channel={channel.id} className='space-y-4' onSubmit={submit}>
            {details.isFetching && <p role='status' className='text-muted-foreground text-sm'>{t('axoEgress.loading')}</p>}
            {details.error && <ErrorNotice error={details.error} onRetry={() => { void details.refetch(); }} />}
            {details.data && !details.error && (
              completePersona ? (
                <section className='space-y-3 rounded-lg border p-3'>
                  <Label htmlFor={`${id}-mode`}>{t('axoEgress.agent.mode')}</Label>
                  <select id={`${id}-mode`} data-user-agent-mode='' className={selectClassName} value='profile' disabled>
                    <option value='profile'>{t('axoEgress.agent.templateControlled')} · {config.profile_id || t('axoEgress.channel.profileDefault')}</option>
                  </select>
                  {profile?.user_agent && <MetadataValue label='User-Agent' value={profile.user_agent} />}
                  <p className='text-muted-foreground text-sm'>{t('axoEgress.agent.templateHint')}</p>
                  <Button type='button' variant='outline' data-user-agent-configure-profile='' disabled={unavailable} onClick={() => {
                    onClose();
                    onConfigure({ ...channel, config });
                  }}>{t('axoEgress.agent.configureProfile')}</Button>
                </section>
              ) : (
                <>
                  <p data-user-agent-current='' className='text-sm'>{t('axoEgress.agent.current')}: {t(`axoEgress.agent.mode.${current.mode}`)}</p>
                  {current.value && <MetadataValue label={t('axoEgress.agent.configuredValue')} value={current.value} />}
                  <div className='space-y-2'>
                    <Label htmlFor={`${id}-mode`}>{t('axoEgress.agent.mode')}</Label>
                    <select id={`${id}-mode`} data-user-agent-mode='' className={selectClassName} value={selectedMode} disabled={unavailable} onChange={(event) => {
                      setMode(event.target.value as EditableUserAgentMode);
                      setError(undefined);
                    }}>
                      {current.mode === 'gateway-default' && <option value='gateway-default' disabled>{t('axoEgress.agent.mode.gateway-default')}</option>}
                      {current.mode === 'rules' && <option value='rules' disabled>{t('axoEgress.agent.mode.rules')}</option>}
                      <option value='inherit'>{t('axoEgress.agent.mode.inherit')}</option>
                      <option value='client'>{t('axoEgress.agent.mode.client')}</option>
                      <option value='custom'>{t('axoEgress.agent.mode.custom')}</option>
                      <option value='removed'>{t('axoEgress.agent.mode.removed')}</option>
                    </select>
                    {selectedMode === 'inherit' && <p className='text-muted-foreground text-sm'>{t('axoEgress.agent.inheritHint')}</p>}
                  </div>
                  {selectedMode === 'custom' && <div className='space-y-2'>
                    <Label htmlFor={`${id}-value`}>{t('axoEgress.agent.customValue')}</Label>
                    <Input id={`${id}-value`} data-user-agent-custom='' className='font-mono' value={customValue} disabled={unavailable} required onChange={(event) => {
                      setValue(event.target.value);
                      setError(undefined);
                    }} />
                  </div>}
                  {current.rules.length > 0 && <details className='min-w-0 rounded-lg border p-3'>
                    <summary className='cursor-default text-sm font-medium'>{t('axoEgress.agent.replacedRules', { count: current.rules.length })}</summary>
                    <p className='text-muted-foreground mt-2 text-sm'>{t('axoEgress.agent.rulesHint')}</p>
                    <pre className='mt-2 select-text font-mono text-sm break-words whitespace-pre-wrap'>{JSON.stringify(current.rules, null, 2)}</pre>
                    {current.rules.some((rule) => rule.op === 'delete' || (rule.op === 'rename' && rule.from?.trim().toLowerCase() === 'user-agent') || (rule.op === 'set' && rule.value === '__AXONHUB_CLEAR__')) && <p className='text-muted-foreground mt-2 text-sm'>{t('axoEgress.agent.legacyRemovalHint')}</p>}
                  </details>}
                  <p className='text-muted-foreground text-sm'>{t('axoEgress.agent.replacementHint')}</p>
                </>
              )
            )}
            {error !== undefined && <ErrorNotice error={error} />}
            <DialogFooter>
              <Button type='button' variant='outline' disabled={busy} onClick={onClose}>{t('common.buttons.cancel')}</Button>
              {!completePersona && <Button type='submit' data-user-agent-save='' disabled={unavailable || selectedMode === 'rules' || selectedMode === 'gateway-default'}>{t(busy ? 'axoEgress.channel.saving' : 'axoEgress.agent.save')}</Button>}
            </DialogFooter>
          </form>
      </DialogContent>
    </Dialog>
  );
}
