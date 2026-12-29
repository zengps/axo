import { Database } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { formatNumber } from '@/utils/format-number';
import type { TimePeriod } from '@/components/time-period-selector';
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card';
import { Skeleton } from '@/components/ui/skeleton';
import { useDashboardRange } from '../data/dashboard';

const TITLE_KEYS: Record<TimePeriod, string> = {
  allTime: 'dashboard.stats.allTimeRequests',
  month: 'dashboard.stats.requestsThisMonth',
  week: 'dashboard.stats.requestsThisWeek',
  day: 'dashboard.stats.todayRequests',
};

interface TotalRequestsCardProps {
  scope: TimePeriod;
}

export function TotalRequestsCard({ scope }: TotalRequestsCardProps) {
  const { t } = useTranslation();
  const { data: range, isLoading, error } = useDashboardRange(scope);
  const title = t(TITLE_KEYS[scope]);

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
              <Database className='h-4 w-4' />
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
    <Card className='hover-card relative overflow-hidden'>
      <CardHeader className='flex flex-row items-center justify-between space-y-0 pb-2'>
        <div className='flex items-center gap-2'>
          <div className='bg-primary/10 text-primary dark:bg-primary/20 rounded-lg p-1.5'>
            <Database className='h-4 w-4' />
          </div>
          <CardTitle className='text-sm font-medium'>{title}</CardTitle>
        </div>
      </CardHeader>
      <CardContent>
        <div className='space-y-2'>
          <div className='font-mono text-3xl font-bold'>{formatNumber(range?.totalRequests || 0)}</div>
          <div className='flex items-center gap-1 text-xs font-medium'>
            <span className='bg-primary/10 border-primary/20 rounded-md border px-1.5 py-0.5 text-primary'>
              {t(`dashboard.scope.${scope}`)}
            </span>
            <span className='text-muted-foreground'>{t('dashboard.stats.currentScope')}</span>
          </div>
        </div>
      </CardContent>
      <div className='text-primary/5 absolute -right-4 -bottom-4 opacity-50'>
        <div className='h-24 w-24'>
          <svg viewBox='0 0 24 24' fill='none' xmlns='http://www.w3.org/2000/svg'>
            <path
              d='M3 13.5C3 13.5 7 19 12 19C17 19 21 13.5 21 13.5'
              stroke='currentColor'
              strokeWidth='2'
              strokeLinecap='round'
              strokeLinejoin='round'
            />
            <path
              d='M3 9C3 9 7 14 12 14C17 14 21 9 21 9'
              stroke='currentColor'
              strokeWidth='2'
              strokeLinecap='round'
              strokeLinejoin='round'
            />
            <path
              d='M3 4.5C3 4.5 7 10 12 10C17 10 21 4.5 21 4.5'
              stroke='currentColor'
              strokeWidth='2'
              strokeLinecap='round'
              strokeLinejoin='round'
            />
          </svg>
        </div>
      </div>
    </Card>
  );
}
