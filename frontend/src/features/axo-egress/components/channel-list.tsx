import { useState } from 'react';
import { Fingerprint, Pencil, Settings2 } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import type { EgressChannel, EgressTransport, SiteAccount, TransportProfile } from '../data/egress';
import { ChannelSummary } from './channel-summary';
import { MetadataValue } from './metadata-value';
import { ProfileCard } from './transport-profiles';
import { ChannelUserAgentEditor } from './channel-user-agent-editor';
import { EgressExit, egressControlsClassName } from './shared';
import { TransportStats } from './transport-stats';

export function ChannelList({ channels, accounts, profiles, transports, onConfigure }: {
  channels: EgressChannel[];
  accounts: SiteAccount[];
  profiles: TransportProfile[];
  transports?: EgressTransport[];
  onConfigure: (channel: EgressChannel) => void;
}) {
  const uniqueChannels = [...new Map(channels.map((channel) => [channel.id, channel])).values()];
  const byId = new Map(accounts.map((account) => [account.id, account]));
  return (
    <div className={`space-y-2 ${egressControlsClassName}`} data-testid='egress-channel-list'>
      {uniqueChannels.map((channel) => (
        <ChannelCard key={channel.id} channel={channel} accounts={byId} profiles={profiles} transports={transports} onConfigure={onConfigure} />
      ))}
    </div>
  );
}

function ChannelCard({ channel, accounts, profiles, transports, onConfigure }: {
  channel: EgressChannel;
  accounts: Map<number, SiteAccount>;
  profiles: TransportProfile[];
  transports?: EgressTransport[];
  onConfigure: (channel: EgressChannel) => void;
}) {
  const { t } = useTranslation();
  const [editingUserAgent, setEditingUserAgent] = useState(false);
  const profile = channel.config.persona === 'claude-code' || channel.config.persona === 'codex-cli'
    ? profiles.find((item) => channel.config.profile_id ? item.id === channel.config.profile_id : item.family === channel.config.persona && item.is_default)
    : undefined;
  const activeTransports = transports?.filter((item) => item.channel_id === channel.id && !item.retired && !item.closed);

  return (
    <article data-egress-channel-id={channel.id} className='@container bg-card min-w-0 overflow-hidden rounded-xl border text-left'>
      <div className='min-w-0 space-y-3 p-4'>
        <header className='flex min-w-0 flex-wrap items-center justify-between gap-3'>
          <div className='flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1'>
            <h3 className='min-w-0 text-lg font-semibold [overflow-wrap:anywhere]'>{channel.name}</h3>
            <span className='text-muted-foreground text-xs tabular-nums'>#{channel.id}</span>
            {!channel.enabled && <Badge variant='secondary' className='text-sm'>{t('axoEgress.matrix.disabled')}</Badge>}
          </div>
          <div className='flex shrink-0 flex-wrap items-center gap-2'>
            <Button type='button' variant='outline' size='sm' onClick={() => setEditingUserAgent(true)} aria-label={`${t('axoEgress.agent.edit')} · ${channel.name}`}>
              <Pencil className='size-3.5' aria-hidden='true' />
              {t('axoEgress.agent.edit')}
            </Button>
            <Button type='button' variant='outline' size='sm' aria-label={`${t('axoEgress.matrix.configure')} · ${channel.name}`} onClick={() => onConfigure(channel)}>
              <Settings2 aria-hidden='true' />
              {t('axoEgress.matrix.configure')}
            </Button>
          </div>
        </header>
        <ChannelSummary channel={channel} />
      </div>
      <details className='min-w-0 border-t px-4 py-2'>
        <summary className='cursor-default text-sm font-medium [overflow-wrap:anywhere]'>
          {t('axoEgress.channel.bindingsDetails', { count: channel.credentials.length })}
        </summary>
        <div className='mt-3 min-w-0 space-y-4 pb-2'>
          <section aria-label={t('axoEgress.matrix.key')} className='min-w-0 space-y-2'>
            {channel.credentials.length === 0 && <p className='text-muted-foreground text-base'>{t('axoEgress.matrix.noKeys')}</p>}
            {channel.credentials.map((key) => {
              const account = accounts.get(key.account_id);
              return (
                <article key={key.id} data-egress-binding={key.id} className='bg-background/70 grid min-w-0 gap-x-4 gap-y-3 rounded-lg border p-3 sm:grid-cols-2 xl:grid-cols-4'>
                  <div className='min-w-0'>
                    <p className='text-muted-foreground mb-1 text-sm'>{t('axoEgress.matrix.key')}</p>
                    <p className='text-base font-medium [overflow-wrap:anywhere]'>{key.label}</p>
                    {key.masked && <p className='text-muted-foreground font-mono text-sm [overflow-wrap:anywhere]'>{key.masked}</p>}
                    {!key.enabled && <p className='text-muted-foreground text-sm'>{t('axoEgress.channel.keyDisabled')}</p>}
                  </div>
                  <div className='min-w-0 space-y-1'>
                    <p className='text-muted-foreground text-sm'>{t('axoEgress.matrix.account')}</p>
                    <p className='text-base font-medium [overflow-wrap:anywhere]'>
                      {account?.name || (key.account_id ? t('axoEgress.missingAccount') : t('axoEgress.matrix.unbound'))}
                    </p>
                    {account && <>
                      <p className='text-muted-foreground text-sm [overflow-wrap:anywhere]'>{account.site || '—'} · #{account.id}</p>
                      <p className='text-muted-foreground text-sm'>{t('axoEgress.metadata.identityScope')}</p>
                    </>}
                    {!account && channel.config.isolation === 'strict' && <p className='text-destructive text-sm'>{t('axoEgress.matrix.unboundStrict')}</p>}
                  </div>
                  <div className='min-w-0'>
                    <p className='text-muted-foreground mb-1 text-sm'>{t('axoEgress.identity.title')}</p>
                    {account?.identity ? <div className='min-w-0 space-y-2'>
                      <MetadataValue label='Claude device' value={account.identity.claude_device_id} />
                      <MetadataValue label='Codex installation' value={account.identity.codex_installation_id} />
                      <MetadataValue label='Claude namespace' value={account.identity.claude_namespace} />
                      <MetadataValue label='Codex namespace' value={account.identity.codex_namespace} />
                      {account.identity.error && <p className='text-destructive text-sm [overflow-wrap:anywhere]'>{account.identity.error}</p>}
                    </div> : <p className='text-muted-foreground text-sm'>—</p>}
                  </div>
                  <EgressExit value={key.effective_proxy} source={key.proxy_source} label={t('axoEgress.matrix.exit')} />
                </article>
              );
            })}
          </section>
          {channel.models.length > 0 && <section className='min-w-0 space-y-2'>
            <h4 className='text-base font-semibold'>{t('axoEgress.matrix.modelNames')}</h4>
            <div className='flex min-w-0 flex-wrap gap-1.5'>
              {channel.models.map((model) => <Badge key={model} variant='outline' className='max-w-full font-mono font-normal whitespace-normal [overflow-wrap:anywhere]'>{model}</Badge>)}
            </div>
          </section>}
          {profile && <section className='min-w-0 space-y-2'>
            <h4 className='flex items-center gap-2 text-base font-semibold'><Fingerprint className='text-muted-foreground size-4' aria-hidden='true' />{t('axoEgress.profile.tls')}</h4>
            <ProfileCard profile={profile} compact />
          </section>}
          {activeTransports?.length ? <TransportStats items={activeTransports} /> : null}
        </div>
      </details>
      {editingUserAgent && <ChannelUserAgentEditor channel={channel} profiles={profiles} onConfigure={onConfigure} onClose={() => setEditingUserAgent(false)} />}
    </article>
  );
}
