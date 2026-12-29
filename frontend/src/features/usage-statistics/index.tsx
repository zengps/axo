import { useState, useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import { Loader2 } from 'lucide-react';
import { Skeleton } from '@/components/ui/skeleton';
import { Header } from '@/components/layout/header';
import { Main } from '@/components/layout/main';
import { Button } from '@/components/ui/button';
import { DateRangePicker, type DateTimeRangeValue } from '@/components/date-range-picker';
import { buildDateRangeWhereClause } from '@/utils/date-range';
import { formatNumber } from '@/utils/format-number';
import { useGeneralSettings } from '@/features/system/data/system';
import { usePermissions } from '@/hooks/usePermissions';
import { useUsageStatsByUser, useUsageStatsByRecipient } from './data/usage-stats';
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card';
import { RecipientUsageTable } from './components/recipient-usage-table';

export default function UsageStatisticsPage() {
  const { t, i18n } = useTranslation();
  const [dateRange, setDateRange] = useState<DateTimeRangeValue | undefined>();
  const { isOwner } = usePermissions();

  const timeWindowParam = useMemo(() => {
    if (!dateRange) return undefined;
    const where = buildDateRangeWhereClause(dateRange);
    if (!where.createdAtGTE && !where.createdAtLTE) return undefined;
    const fromStr = where.createdAtGTE || new Date(0).toISOString();
    const toStr = where.createdAtLTE || new Date().toISOString();
    return `custom:${fromStr},${toStr}`;
  }, [dateRange]);

  const { data, isLoading, isFetching, error, refetch } = useUsageStatsByUser(timeWindowParam);
  const recipientUsage = useUsageStatsByRecipient(timeWindowParam);
  const { data: generalSettings, isLoading: isSettingsLoading } = useGeneralSettings();

  const currencyCode = generalSettings?.currencyCode || 'USD';
  const locale = i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US';

  const formatCurrency = (val: number) =>
    t('currencies.format', {
      val,
      currency: currencyCode,
      locale,
      minimumFractionDigits: 2,
      maximumFractionDigits: 2,
    });

  const totals = useMemo(() => {
    return (data ?? []).reduce(
      (total, item) => ({
        requestCount: total.requestCount + item.requestCount,
        totalTokens: total.totalTokens + item.totalTokens,
        totalCost: total.totalCost + item.totalCost,
      }),
      { requestCount: 0, totalTokens: 0, totalCost: 0 }
    );
  }, [data]);

  return (
    <div className='flex flex-1 flex-col overflow-hidden'>
      <Header fixed>
        <div className='flex flex-1 items-center justify-between'>
          <div>
            <h2 className='text-xl font-bold tracking-tight'>{t('sidebar.items.usageStats')}</h2>
            <p className='text-sm text-muted-foreground'>{t('usageStats.description')}</p>
          </div>
        </div>
      </Header>

      <Main fixed className='flex flex-col overflow-y-auto'>
        <div className='flex items-center justify-between gap-4 mb-4 flex-shrink-0'>
          <div className='flex items-center gap-2'>
            <DateRangePicker value={dateRange} onChange={setDateRange} />
            {dateRange && (dateRange.from || dateRange.to) && (
              <Button
                variant='ghost'
                onClick={() => setDateRange(undefined)}
                className='h-8 px-2'
                size='sm'
              >
                {t('common.filters.reset')}
              </Button>
            )}
          </div>
        </div>

        {isOwner && (
          <RecipientUsageTable
            data={recipientUsage.data}
            isLoading={recipientUsage.isLoading}
            isFetching={recipientUsage.isFetching}
            error={recipientUsage.error}
            onRetry={() => void recipientUsage.refetch()}
            currencyCode={currencyCode}
            locale={locale}
          />
        )}

        <section className='mt-4 space-y-3 pb-4' aria-labelledby='creator-usage-title'>
          <div>
            <h3 id='creator-usage-title' className='text-lg font-semibold'>{t('usageStats.creator.title')}</h3>
            <p className='text-muted-foreground text-sm'>{t('usageStats.creator.description')}</p>
          </div>
          {isLoading || isSettingsLoading ? (
            <Skeleton className='h-36 w-full' />
          ) : error ? (
            <div role='alert' className='space-y-2'>
              <p className='text-destructive'>{t('common.loadError')} {error.message}</p>
              <Button variant='outline' onClick={() => void refetch()}>{t('common.buttons.retry')}</Button>
            </div>
          ) : (

        <div className='relative grid gap-4 md:grid-cols-3'>
          <Card>
            <CardHeader><CardTitle>{t('usageStats.creator.recordCount')}</CardTitle></CardHeader>
            <CardContent className='text-3xl font-semibold'>{formatNumber(totals.requestCount)}</CardContent>
          </Card>
          <Card>
            <CardHeader><CardTitle>{t('dashboard.stats.tokenCount')}</CardTitle></CardHeader>
            <CardContent className='text-3xl font-semibold'>{formatNumber(totals.totalTokens)}</CardContent>
          </Card>
          <Card>
            <CardHeader><CardTitle>{t('dashboard.stats.totalCost')}</CardTitle></CardHeader>
            <CardContent className='text-3xl font-semibold'>{formatCurrency(totals.totalCost)}</CardContent>
          </Card>
          {isFetching && (
            <div className='absolute inset-0 flex items-center justify-center rounded-xl bg-background/50'>
              <Loader2 className='h-6 w-6 animate-spin text-muted-foreground' />
            </div>
          )}
        </div>
          )}
        </section>
      </Main>
    </div>
  );
}

