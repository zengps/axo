import { Activity } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { formatNumber } from '@/utils/format-number';
import type { TimePeriod } from '@/components/time-period-selector';
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card';
import { Skeleton } from '@/components/ui/skeleton';
import { useDashboardRange } from '../data/dashboard';

interface SuccessfulRequestsCardProps {
  scope: TimePeriod;
}

export function SuccessfulRequestsCard({ scope }: SuccessfulRequestsCardProps) {
  const { t } = useTranslation();
  const { data: range, isLoading, error } = useDashboardRange(scope);
  const title = t('dashboard.stats.successfulRequests');

  if (isLoading) {
    return (
      <Card>
        <CardHeader className='flex flex-row items-center justify-between space-y-0 pb-2'>
          <Skeleton className='h-4 w-[120px]' />
          <Skeleton className='h-4 w-4' />
        </CardHeader>
        <CardContent>
          <div className='space-y-2'>
            <Skeleton className='h-8 w-[80px]' />
            <Skeleton className='mt-1 h-4 w-[140px]' />
          </div>
        </CardContent>
      </Card>
    );
  }

  if (error) {
    return (
      <Card>
        <CardHeader className='flex flex-row items-center justify-between space-y-0 pb-2'>
          <div className='flex items-center gap-2'>
            <div className='bg-primary/10 text-primary dark:bg-primary/20 rounded-lg p-1.5'>
              <Activity className='h-4 w-4' />
            </div>
            <CardTitle className='text-sm font-medium'>{title}</CardTitle>
          </div>
        </CardHeader>
        <CardContent>
          <div className='text-sm text-red-500'>{t('common.loadError')}</div>
        </CardContent>
      </Card>
    );
  }

  return (
    <Card className='bg-primary text-primary-foreground hover-card'>
      <CardHeader className='flex flex-row items-center justify-between space-y-0 pb-2'>
        <div className='flex items-center gap-2'>
          <Activity className='text-primary-foreground/70 h-4 w-4' />
          <CardTitle className='text-primary-foreground/90 text-sm font-medium'>{title}</CardTitle>
        </div>
      </CardHeader>
      <CardContent>
        <div className='space-y-4'>
          <div className='mt-2 font-mono text-3xl font-bold tracking-tight'>{formatNumber(range?.successfulRequests || 0)}</div>
          <div className='border-primary-foreground/10 text-primary-foreground/70 mt-4 flex justify-between border-t pt-3 text-xs'>
            <span>{t(`dashboard.scope.${scope}`)}</span>
            <span>
              {t('dashboard.stats.failedRequests')}: {formatNumber(range?.failedRequests || 0)}
            </span>
          </div>
        </div>
      </CardContent>
    </Card>
  );
}
