import { useId, useState } from 'react';
import { ChevronDown, Fingerprint, FolderInput, Pencil, Radio, Settings2, Trash2 } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import type { EgressChannel, EgressTransport, SiteAccount, TransportProfile } from '../data/egress';
import { EgressExit, EgressHint } from './shared';
import { ProfileCard } from './transport-profiles';
import { MetadataValue } from './metadata-value';
import { TransportStats } from './transport-stats';
import type { DragAreaProps } from './sortable-display-list';
import { ChannelUserAgentEditor } from './channel-user-agent-editor';
import { ChannelSummary } from './channel-summary';

export type AccountBinding = { channel: EgressChannel; key: EgressChannel['credentials'][number] };


export function AccountRow({
  account,
  dragArea,
  bindings,
  profiles,
  transports,
  onEdit,
  onMove,
  onDelete,
  onConfigure,
}: {
  account: SiteAccount;
  dragArea: DragAreaProps;
  bindings: AccountBinding[];
  profiles: TransportProfile[];
  transports?: EgressTransport[];
  onEdit: () => void;
  onMove: () => void;
  onDelete: () => void;
  onConfigure: (channel: EgressChannel) => void;
}) {
  const { t } = useTranslation();
  const [expanded, setExpanded] = useState(false);
  const [editingUserAgent, setEditingUserAgent] = useState<EgressChannel | null>(null);
  const detailId = useId();
  const accountChannels = [...new Map(bindings.map(({ channel }) => [channel.id, channel])).values()];
  const usedProfiles = [
    ...new Map(
      bindings.flatMap(({ channel }) => {
        if (channel.config.persona === 'none' || channel.config.persona === 'headers') return [];
        const profile = profiles.find((p) =>
          channel.config.profile_id ? p.id === channel.config.profile_id : p.family === channel.config.persona && p.is_default
        );
        return profile ? [[profile.id, profile] as const] : [];
      })
    ).values(),
  ];
  const accountTransports = transports?.filter((item) => item.account_id === account.id && !item.retired && !item.closed);

  return (
    <article data-account-id={account.id} className='bg-card min-w-0 cursor-default overflow-hidden rounded-xl border [&_button]:cursor-default [&_[role=button]]:cursor-default [&_summary]:cursor-default'>
      <div {...dragArea} className='hover:bg-muted/40 focus-visible:ring-ring flex min-w-0 cursor-default flex-wrap items-center gap-2 pr-3 focus-visible:ring-2 focus-visible:outline-none'>
        <div className='grid min-w-0 flex-1 grid-cols-[auto_minmax(0,1fr)] items-center gap-x-3 gap-y-2 px-3 py-3 text-left sm:grid-cols-[auto_minmax(0,1fr)_auto]'>
          <button type='button' aria-expanded={expanded} aria-controls={detailId} aria-label={account.name}
            onClick={() => setExpanded(!expanded)}
            className='hover:bg-muted focus-visible:ring-ring -m-1 inline-flex size-6 items-center justify-center rounded focus-visible:ring-2 focus-visible:outline-none'>
            <ChevronDown className={cn('text-muted-foreground size-4 transition-transform', !expanded && '-rotate-90')} aria-hidden='true' />
          </button>
          <EgressHint className='text-lg font-semibold [overflow-wrap:anywhere]' content={account.name}>
            {account.name}
          </EgressHint>
          <p className='text-muted-foreground col-start-2 text-sm sm:col-auto'>
            {t('axoEgress.account.bindings', { count: bindings.length })}
          </p>
        </div>
        <Button
          type='button'
          size='sm'
          variant='outline'
          className='shrink-0'
          onClick={onEdit}
          aria-label={`${t('axoEgress.account.edit')} · ${account.name}`}
        >
          <Pencil className='size-3.5' aria-hidden='true' />
          {t('axoEgress.account.edit')}
        </Button>
      </div>
      <div id={detailId} hidden={!expanded} className='bg-muted/15 space-y-4 border-t p-4'>
        <p className='text-sm break-words'>
          <span className='text-muted-foreground'>{t('axoEgress.account.site')}: </span>{account.site || '—'}
        </p>
        <p className='text-muted-foreground text-sm'>{t('axoEgress.account.sharedScope', { count: accountChannels.length })}</p>
        <dl className='grid min-w-0 gap-x-5 gap-y-4 sm:grid-cols-2 xl:grid-cols-3'>
          <div className='min-w-0'>
            <dt className='text-muted-foreground mb-1.5 text-sm'>{t('axoEgress.identity.title')}</dt>
            <dd className='space-y-1'>
              <MetadataValue label='Claude device' value={account.identity?.claude_device_id} />
              <MetadataValue label='Codex installation' value={account.identity?.codex_installation_id} />
              <p className='text-muted-foreground text-sm'>{t('axoEgress.identity.hint')}</p>
              <p className='text-muted-foreground text-sm'>{t('axoEgress.metadata.identityScope')}</p>
              {account.identity?.error && <p className='text-destructive text-sm break-words'>{account.identity.error}</p>}
            </dd>
          </div>
          <div className='min-w-0'>
            <dt className='text-muted-foreground mb-1.5 text-sm'>{t('axoEgress.identity.namespaces')}</dt>
            <dd className='space-y-1'>
              <MetadataValue label='Claude namespace' value={account.identity?.claude_namespace} />
              <MetadataValue label='Codex namespace' value={account.identity?.codex_namespace} />
            </dd>
          </div>
          <div className='min-w-0'>
            <dt className='text-muted-foreground mb-1.5 text-sm'>{t('axoEgress.account.remark')}</dt>
            <dd className='text-base break-words whitespace-pre-wrap'>{account.remark || '—'}</dd>
          </div>
        </dl>
        {accountTransports?.length ? <TransportStats items={accountTransports} /> : null}
        <section className='border-border/60 min-w-0 space-y-2 border-t pt-3'>
          <h4 className='flex items-center gap-2 text-lg font-semibold'>
            <Radio className='text-muted-foreground size-4' />
            {t('axoEgress.account.channels')} <span className='text-muted-foreground text-sm font-normal'>{accountChannels.length}</span>
          </h4>
          <div className='min-w-0 space-y-2'>
            {accountChannels.map((channel) => (
              <div key={channel.id} className='bg-background/70 min-w-0 space-y-3 rounded-lg border p-3'>
                <header className='flex min-w-0 flex-wrap items-center gap-2'>
                  <h5 className='min-w-0 flex-1 text-base font-semibold [overflow-wrap:anywhere]'>{channel.name}</h5>
                  {!channel.enabled && <Badge variant='secondary' className='text-sm'>{t('axoEgress.matrix.disabled')}</Badge>}
                  <Button size='sm' variant='outline' aria-label={`${t('axoEgress.agent.edit')} · ${channel.name}`} onClick={() => setEditingUserAgent(channel)}>
                    <Pencil className='size-3.5' />{t('axoEgress.agent.edit')}
                  </Button>
                  <Button size='sm' variant='outline' aria-label={`${t('axoEgress.matrix.configure')} · ${channel.name}`} onClick={() => onConfigure(channel)}>
                    <Settings2 className='size-3.5' />{t('axoEgress.matrix.configure')}
                  </Button>
                </header>
                <ChannelSummary channel={channel} />
                <div className='min-w-0 space-y-2 border-t pt-2'>
                  {bindings.filter((binding) => binding.channel.id === channel.id).map(({ key }) => (
                    <div key={key.id} className='grid min-w-0 gap-2 sm:grid-cols-2'>
                      <p className='text-sm [overflow-wrap:anywhere]'>
                        {key.label}{!key.enabled && ` · ${t('axoEgress.channel.keyDisabled')}`}
                      </p>
                      <EgressExit value={key.effective_proxy} source={key.proxy_source} label={t('axoEgress.matrix.exit')} />
                    </div>
                  ))}
                </div>
              </div>
            ))}
          </div>
        </section>
        {usedProfiles.length > 0 && (
          <section className='border-border/60 space-y-2 border-t pt-3'>
            <h4 className='flex items-center gap-2 text-lg font-semibold'>
              <Fingerprint className='text-muted-foreground size-4' />
              {t('axoEgress.profile.tls')}
            </h4>
            <div className='grid gap-2 lg:grid-cols-2'>
              {usedProfiles.map((profile) => (
                <ProfileCard key={profile.id} profile={profile} compact />
              ))}
            </div>
          </section>
        )}
        <div className='border-border/60 flex flex-wrap gap-2 border-t pt-3'>
          <Button size='sm' variant='outline' onClick={onEdit}>
            <Pencil />
            {t('axoEgress.account.edit')}
          </Button>
          <Button size='sm' variant='outline' onClick={onMove}>
            <FolderInput />
            {t('axoEgress.group.move')}
          </Button>
          <Button size='sm' variant='ghost' onClick={onDelete}>
            <Trash2 />
            {t('axoEgress.account.delete')}
          </Button>
        </div>
      </div>
      {editingUserAgent && <ChannelUserAgentEditor channel={editingUserAgent} profiles={profiles} onConfigure={onConfigure} onClose={() => setEditingUserAgent(null)} />}
    </article>
  );
}
