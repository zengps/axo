import { Link } from '@tanstack/react-router';
import { FlaskConical, HeartPulse, RefreshCw, Trophy } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Header } from '@/components/layout/header';
import { Button } from '@/components/ui/button';
import { cn } from '@/lib/utils';

export function BenchHeader({ page, works, refreshing, refresh, actions }: {
  actions?: React.ReactNode;
  page: 'status' | 'works' | 'keepalive';
  works?: number;
  refreshing: boolean;
  refresh: () => void;
}) {
  const { t } = useTranslation();
  const tabs = [
    { id: 'status', path: '/bench', label: t('sidebar.items.bench'), Icon: FlaskConical },
    { id: 'works', path: '/bench-works', label: t('sidebar.items.benchWorks'), Icon: Trophy },
  ] as const;
  return (
    <Header className='h-auto min-h-14 flex-wrap justify-between gap-2 px-4 pt-3 pb-2 sm:gap-2'>
      {page === 'keepalive' ? (
        <div className='flex flex-wrap items-center gap-x-3 gap-y-1'>
          <h1 className='flex items-center gap-2 text-lg font-semibold tracking-tight'>
            <HeartPulse className='text-primary size-5' aria-hidden />{t('sidebar.items.keepalive')}
          </h1>
          <span className='text-muted-foreground hidden text-xs md:inline'>{t('bench.reading.summary')}</span>
        </div>
      ) : (
        <nav aria-label={t('sidebar.items.bench')} className='bg-muted/70 flex max-w-full flex-wrap gap-1 rounded-xl p-1'>
          {tabs.map(({ id, path, label, Icon }) => {
            const content = <><Icon className='size-4 shrink-0' aria-hidden />{label}
              {id === 'works' && !!works && <span className='bg-primary/10 text-primary rounded-md px-1.5 text-xs tabular-nums'>{works}</span>}
            </>;
            const style = 'inline-flex items-center gap-2 rounded-lg px-3 py-2 text-sm font-semibold sm:px-4 sm:text-[15px]';
            return id === page ? (
              <h1 key={id} aria-current='page' className={cn(style, 'bg-background text-foreground ring-border/70 shadow-xs ring-1')}>{content}</h1>
            ) : (
              <Link key={id} to={path} className={cn(style, 'text-primary hover:bg-background/80 focus-visible:ring-ring focus-visible:ring-2')}>{content}</Link>
            );
          })}
        </nav>
      )}
      <div className='ml-auto flex flex-wrap items-center gap-2'>
        <Button type='button' variant='outline' size='sm' className='h-8 gap-1.5 px-2.5 text-xs' disabled={refreshing} onClick={refresh} aria-label={t('common.refresh')}>
          <RefreshCw className={cn('size-3.5', refreshing && 'motion-safe:animate-spin')} aria-hidden />
          <span className='hidden sm:inline'>{t('common.refresh')}</span>
        </Button>
        {actions}
      </div>
    </Header>
  );
}
