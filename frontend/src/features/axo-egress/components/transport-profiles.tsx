import { Fingerprint } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';
import { Badge } from '@/components/ui/badge';
import type { EgressState, TransportProfile } from '../data/egress';
import { PersonaBadge } from './persona-badge';
import { MetadataValue } from './metadata-value';
import { egressControlsClassName, EgressHint } from './shared';

export function ProfileCard({ profile, compact = false }: { profile: TransportProfile; compact?: boolean }) {
  const { t } = useTranslation();
  const tlsConfig = profile.family === 'claude-code' || profile.family === 'codex-cli'
    ? t(`axoEgress.profile.tlsConfig.${profile.family}`)
    : profile.tls_config;
  const sourceLabel = (source?: string) => source
    ? t(`axoEgress.profile.source.${source}`, { defaultValue: source })
    : t('axoEgress.profile.unmeasured');
  return (
    <article data-profile-id={profile.id} className={cn('flex min-w-0 flex-col gap-3 rounded-xl border p-4 text-left', egressControlsClassName, compact ? 'bg-background/60' : 'bg-card rounded-2xl')}>
      <header className='flex min-w-0 flex-wrap items-center gap-2'>
        <h3 className='min-w-0 font-mono text-lg font-semibold break-all'>{profile.id}</h3>
        {!compact && profile.is_default && (
          <Badge variant='outline' className='border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-400'>
            {t('axoEgress.profile.default')}
          </Badge>
        )}
        {!compact && !!profile.channel_count && (
          <Badge variant='secondary'>{t('axoEgress.profile.bound', { count: profile.channel_count })}</Badge>
        )}
        <span className='flex min-w-0 flex-wrap items-center gap-1.5 sm:ml-auto'>
          <PersonaBadge persona={profile.family} />
          {profile.tls_alpn?.map((protocol) => (
            <EgressHint key={protocol} content={t('axoEgress.profile.configuredProtocolHint')} className='cursor-default'>
              <Badge data-profile-protocol={protocol} variant='outline' className='gap-1.5 text-sm font-normal'>
                {t('axoEgress.profile.configuredProtocol')}
                <span className='font-mono'>{protocol}</span>
              </Badge>
            </EgressHint>
          ))}
        </span>
      </header>
      <p className='text-muted-foreground text-sm'>{profile.tls_stack || t('axoEgress.profile.unmeasured')}</p>
      {tlsConfig && <p className='text-muted-foreground text-sm break-words'>{tlsConfig}</p>}
      <MetadataValue label='User-Agent' value={profile.user_agent} />
      <details data-profile-section='template' className='min-w-0 rounded-lg border p-3'>
        <summary className='cursor-default text-base font-medium'>{t('axoEgress.metadata.template')}</summary>
        <div className='mt-3 min-w-0 space-y-3'>
          <p className='text-muted-foreground text-sm'>{sourceLabel(profile.template_fingerprint_source)} · {t('axoEgress.metadata.templateHint')}</p>
          <MetadataValue label='JA3' value={profile.template_ja3} />
          <MetadataValue label='JA4' value={profile.template_ja4} />
          <MetadataValue label={t('axoEgress.metadata.ja3String')} value={profile.template_ja3_string} />
          <MetadataValue label={t('axoEgress.metadata.headers')} value={profile.header_order?.join(' → ')} />
          <p className='text-muted-foreground text-sm'>{profile.header_order_source && <>{sourceLabel(profile.header_order_source)} · </>}{t('axoEgress.metadata.headersHint')}</p>
        </div>
      </details>
      {profile.error && <p className='text-destructive text-sm break-words'>{profile.error}</p>}
      {!compact && profile.source && (
        <p className='border-border/60 text-muted-foreground mt-auto border-t pt-2 text-sm leading-relaxed break-all'>{profile.source}</p>
      )}
    </article>
  );
}

export function TransportProfiles({ profiles, localCLI }: { profiles: TransportProfile[]; localCLI?: EgressState['local_cli'] }) {
  const { t } = useTranslation();
  return (
    <section className='space-y-4' aria-labelledby='transport-profiles-title'>
      <div className='space-y-1'>
        <h2 id='transport-profiles-title' className='flex items-center gap-2 text-2xl font-semibold'>
          <Fingerprint className='size-5' aria-hidden='true' />
          {t('axoEgress.profile.title')}
        </h2>
        {localCLI && (localCLI.claude || localCLI.codex) && (
          <div className='text-muted-foreground flex flex-wrap items-center gap-x-3 gap-y-1 text-sm'>
            <span>{t('axoEgress.profile.localCLI')}</span>
            {localCLI.claude && <span className='font-mono'>Claude Code {localCLI.claude}</span>}
            {localCLI.codex && <span className='font-mono'>Codex CLI {localCLI.codex}</span>}
            <span>{t('axoEgress.profile.basicTest')}</span>
          </div>
        )}
      </div>
      {profiles.length === 0 ? (
        <p className='text-muted-foreground rounded-xl border border-dashed p-6 text-base'>{t('axoEgress.profile.empty')}</p>
      ) : (
        <div className='grid items-start gap-3 xl:grid-cols-2'>
          {profiles.map((profile) => (
            <ProfileCard key={profile.id} profile={profile} />
          ))}
        </div>
      )}
    </section>
  );
}
