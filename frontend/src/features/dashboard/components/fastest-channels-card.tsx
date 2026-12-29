'use client';

import { useTranslation } from 'react-i18next';
import type { TimePeriod } from '@/components/time-period-selector';
import { FastestPerformersCard } from './fastest-performers-card';
import { useFastestChannels } from '../data/fastest-performers';
import type { FastestChannel } from '../data/fastest-performers';

export function FastestChannelsCard({ scope }: { scope: TimePeriod }) {
  const { t } = useTranslation();

  return (
    <FastestPerformersCard<FastestChannel>
      timeWindow={scope}
      title={t('dashboard.cards.fastestPerformers.channels')}
      description={(count) => t('dashboard.cards.fastestPerformers.description', { type: t('dashboard.cards.fastestPerformers.channelType'), count })}
      noDataLabel={t('dashboard.cards.fastestPerformers.noSamples')}
      useData={useFastestChannels}
      getName={(item) => item.channelName}
    />
  );
}
