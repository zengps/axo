import { useTranslation } from 'react-i18next';
import { CHANNEL_CONFIGS, getProvider } from '@/features/channels/data/config_channels';
import { apiFormatLabel } from '@/features/channels/data/protocol-labels';
import type { ChannelType } from '@/features/channels/data/schema';
import { channelUserAgentLabel } from '../data/channel-user-agent';
import type { EgressChannel } from '../data/egress';
import { BehaviorBadges } from './channel-behavior-badges';
import { MetadataValue } from './metadata-value';
import { EgressExit } from './shared';

export function ChannelSummary({ channel }: { channel: EgressChannel }) {
  const { t } = useTranslation();
  const channelType = channel.type as ChannelType;
  const adapter = CHANNEL_CONFIGS[channelType];
  const provider = getProvider(channelType);
  const AdapterIcon = adapter?.icon;
  const primaryFormat = channel.api_formats?.find(Boolean);
  const exits = new Map<string, { value: string; source?: string; labels: string[] }>();
  for (const credential of channel.credentials) {
    const value = credential.effective_proxy || 'unconfigured';
    const key = JSON.stringify([value, credential.proxy_source]);
    const exit = exits.get(key);
    if (exit) exit.labels.push(credential.label);
    else exits.set(key, { value, source: credential.proxy_source, labels: [credential.label] });
  }

  return (
    <div data-channel-summary={channel.id} className='grid min-w-0 gap-x-6 gap-y-3 text-left @min-[56rem]:grid-cols-[minmax(0,1fr)_24rem]'>
      <div data-channel-user-agent={channel.id} className='min-w-0'>
        <MetadataValue label={t('axoEgress.channel.userAgent')} value={channelUserAgentLabel(channel, t)} copyable={false} />
      </div>
      <BehaviorBadges
        config={channel.config}
        nativeTurnRecoveryAvailable={channel.native_turn_recovery_available}
        ompTurnRecoveryAvailable={channel.type === 'openai_responses'}
        headerOverrideCount={channel.header_override_count}
        bodyOverrideCount={channel.body_override_count}
        className='content-start items-start @min-[56rem]:col-start-2 @min-[56rem]:row-span-2 @min-[56rem]:row-start-1 @min-[56rem]:justify-end'
      />
      <dl className='grid min-w-0 gap-3 sm:grid-cols-3 @min-[56rem]:col-start-1 @min-[56rem]:row-start-2'>
        <div className='min-w-0' data-channel-protocols=''>
          <dt className='text-muted-foreground mb-1 text-sm'>{t('axoEgress.matrix.protocol')}</dt>
          <dd className='text-sm [overflow-wrap:anywhere]' data-api-format={primaryFormat || ''}>
            {primaryFormat ? apiFormatLabel(primaryFormat, t) : t('axoEgress.protocols.none')}
          </dd>
        </div>
        <div className='min-w-0' data-channel-adapter=''>
          <dt className='text-muted-foreground mb-1 text-sm'>{t('axoEgress.matrix.adapter')}</dt>
          <dd className='flex min-w-0 items-center gap-1.5 text-sm [overflow-wrap:anywhere]'>
            {AdapterIcon && <AdapterIcon size={16} className='shrink-0' />}
            <span className='min-w-0'>{provider ? t(`channels.providers.${provider}`, { defaultValue: channel.type }) : channel.type}</span>
          </dd>
        </div>
        <div className='min-w-0' data-channel-exits=''>
          <dt className='text-muted-foreground mb-1 text-sm'>{t('axoEgress.matrix.exit')}</dt>
          <dd className='min-w-0 space-y-2'>
            {exits.size ? [...exits.entries()].map(([key, exit]) => (
              <EgressExit key={key} value={exit.value} source={exit.source} label={exits.size > 1 ? exit.labels.join(' · ') : undefined} />
            )) : <p className='text-muted-foreground text-sm'>{t('axoEgress.matrix.noKeys')}</p>}
          </dd>
        </div>
      </dl>
    </div>
  );
}
