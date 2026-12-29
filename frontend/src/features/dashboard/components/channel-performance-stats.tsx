import { useTranslation } from 'react-i18next';
import type { TimePeriod } from '@/components/time-period-selector';
import { PerformanceChart } from './performance-chart';
import { useChannelPerformanceStats } from '../data/dashboard';

interface ChannelPerformanceStatsProps {
  scope: TimePeriod;
  onTotalRequestsChange?: (total: number) => void;
}

export function ChannelPerformanceStats({ scope, onTotalRequestsChange }: ChannelPerformanceStatsProps) {
  const { t } = useTranslation();
  const { data: performanceStats, isLoading, error } = useChannelPerformanceStats(scope);

  const mappedData = performanceStats?.map((stat) => ({
    date: stat.date,
    id: stat.channelId,
    name: stat.channelName,
    throughput: stat.throughput,
    ttftMs: stat.ttftMs,
    requestCount: stat.requestCount,
  }));

  return (
    <PerformanceChart
      data={mappedData}
      isLoading={isLoading}
      error={error}
      onTotalRequestsChange={onTotalRequestsChange}
      emptyMessage={t('dashboard.charts.noChannelData')}
      errorMessage={t('dashboard.charts.errorLoadingChannelData')}
      idField="channelId"
      nameField="channelName"
    />
  );
}
