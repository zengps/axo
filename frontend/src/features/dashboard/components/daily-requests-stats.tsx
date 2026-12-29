'use client';

import { useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import { CartesianGrid, ResponsiveContainer, XAxis, YAxis, Tooltip, Area, AreaChart, Legend } from 'recharts';
import { formatNumber } from '@/utils/format-number';
import type { TimePeriod } from '@/components/time-period-selector';
import { Skeleton } from '@/components/ui/skeleton';
import { useGeneralSettings } from '../../system/data/system';
import { useDashboardRange } from '../data/dashboard';
import { toTrendChartData } from '../utils/scope';

interface DailyRequestStatsProps {
  scope: TimePeriod;
}

export function DailyRequestStats({ scope }: DailyRequestStatsProps) {
  const { t, i18n } = useTranslation();
  const { data: range, isLoading: isStatsLoading, error } = useDashboardRange(scope);
  const { data: generalSettings, isLoading: isSettingsLoading } = useGeneralSettings();

  const isLoading = isStatsLoading || isSettingsLoading;

  const currencyCode = generalSettings?.currencyCode || 'USD';
  const locale = i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US';

  const formatCurrency = useCallback(
    (val: number, fractionDigits: number) =>
      t('currencies.format', {
        val,
        currency: currencyCode,
        locale,
        minimumFractionDigits: fractionDigits,
        maximumFractionDigits: fractionDigits,
      }),
    [currencyCode, locale, t]
  );

  const formatCostTick = useCallback((value: number | string) => formatCurrency(Number(value), 0), [formatCurrency]);


  if (isLoading) {
    return (
      <div className='flex h-[350px] items-center justify-center'>
        <Skeleton className='h-full w-full' />
      </div>
    );
  }

  if (error) {
    return (
      <div className='flex h-[350px] items-center justify-center text-red-500'>
        {t('dashboard.charts.errorLoadingChart')} {error.message}
      </div>
    );
  }

  // Transform data for the chart (hourly buckets for day, daily buckets otherwise)
  const chartData = toTrendChartData(range?.trend, scope, locale);

  // Calculate max values for Y-axis domains
  const maxRequests = Math.max(...chartData.map((d) => d.requests), 0);
  const maxTokens = Math.max(...chartData.map((d) => d.tokens), 0);
  const maxCost = Math.max(...chartData.map((d) => d.cost), 0);

  const requestsMax = Math.max(10, Math.ceil(maxRequests * 1.1));
  const tokensMax = Math.max(1000, Math.ceil(maxTokens * 1.1));
  const costMax = Math.max(0.1, maxCost * 1.1);

  return (
    <ResponsiveContainer width='100%' height={350}>
      <AreaChart data={chartData} margin={{ top: 10, right: 10, left: 0, bottom: 0 }}>
        <defs>
          <linearGradient id='colorRequests' x1='0' y1='0' x2='0' y2='1'>
            <stop offset='5%' stopColor='var(--primary)' stopOpacity={0.3} />
            <stop offset='95%' stopColor='var(--primary)' stopOpacity={0} />
          </linearGradient>
          <linearGradient id='colorTokens' x1='0' y1='0' x2='0' y2='1'>
            <stop offset='5%' stopColor='var(--chart-2)' stopOpacity={0.2} />
            <stop offset='95%' stopColor='var(--chart-2)' stopOpacity={0} />
          </linearGradient>
          <linearGradient id='colorCost' x1='0' y1='0' x2='0' y2='1'>
            <stop offset='5%' stopColor='var(--chart-3)' stopOpacity={0.4} />
            <stop offset='95%' stopColor='var(--chart-3)' stopOpacity={0} />
          </linearGradient>
        </defs>
        <CartesianGrid strokeDasharray='3 3' stroke='var(--border)' vertical={false} />
        <XAxis
          dataKey='name'
          stroke='var(--muted-foreground)'
          fontSize={12}
          tickLine={true}
          axisLine={true}
          padding={{ right: 24 }}
        // padding={{ left: 16, right: 16 }}
        />
        <YAxis
          yAxisId='left'
          stroke='var(--chart-1)'
          fontSize={12}
          tickLine={true}
          axisLine={true}
          domain={[0, requestsMax]}
          tickFormatter={(value) => formatNumber(value)}
          width={40}
          tickMargin={8}
        />
        <YAxis
          yAxisId='tokens'
          orientation='right'
          stroke='var(--chart-2)'
          fontSize={12}
          tickLine={true}
          axisLine={true}
          domain={[0, tokensMax]}
          tickFormatter={(value) => formatNumber(value)}
          width={40}
          tickMargin={8}
        />
        <YAxis
          yAxisId='cost'
          orientation='right'
          stroke='var(--chart-3)'
          fontSize={12}
          tickLine={true}
          axisLine={true}
          domain={[0, costMax]}
          tickFormatter={formatCostTick}
          width={60}
          tickMargin={8}
        />
        <Tooltip
          formatter={(value, name) => name === t('dashboard.stats.totalCost')
            ? formatCurrency(Number(value), 2)
            : formatNumber(Number(value))}
          contentStyle={{
            backgroundColor: 'var(--background)',
            borderColor: 'var(--border)',
            borderRadius: 'var(--radius)',
            fontSize: '12px',
          }}
          itemStyle={{ padding: '2px 0' }}
        />
        <Legend verticalAlign='top' height={36} />
        <Area
          yAxisId='left'
          type='monotone'
          dataKey='requests'
          name={t('dashboard.stats.requests')}
          stroke='var(--chart-1)'
          strokeWidth={2}
          fillOpacity={1}
          fill='url(#colorRequests)'
          dot={chartData.length === 1}
          activeDot={{ r: 5 }}
        />
        <Area
          yAxisId='tokens'
          type='monotone'
          dataKey='tokens'
          name={t('dashboard.stats.totalTokens')}
          stroke='var(--chart-2)'
          strokeWidth={2}
          fillOpacity={1}
          fill='url(#colorTokens)'
          dot={chartData.length === 1}
          activeDot={{ r: 4 }}
        />
        <Area
          yAxisId='cost'
          type='monotone'
          dataKey='cost'
          name={t('dashboard.stats.totalCost')}
          stroke='var(--chart-3)'
          strokeWidth={2}
          fillOpacity={1}
          fill='url(#colorCost)'
          dot={chartData.length === 1}
          activeDot={{ r: 4 }}
        />
      </AreaChart>
    </ResponsiveContainer>
  );
}
