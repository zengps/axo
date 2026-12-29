'use client';

import { useTranslation } from 'react-i18next';
import type { TimePeriod } from '@/components/time-period-selector';
import { FastestPerformersCard } from './fastest-performers-card';
import { useFastestModels } from '../data/fastest-performers';
import type { FastestModel } from '../data/fastest-performers';

export function FastestModelsCard({ scope }: { scope: TimePeriod }) {
  const { t } = useTranslation();

  return (
    <FastestPerformersCard<FastestModel>
      timeWindow={scope}
      title={t('dashboard.cards.fastestPerformers.models')}
      description={(count) => t('dashboard.cards.fastestPerformers.description', { type: t('dashboard.cards.fastestPerformers.modelType'), count })}
      noDataLabel={t('dashboard.cards.fastestPerformers.noSamples')}
      useData={useFastestModels}
      getName={(item) => item.modelName}
    />
  );
}
