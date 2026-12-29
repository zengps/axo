import { useTranslation } from 'react-i18next';
import { useDefaultProject } from '@/features/projects/data/projects';
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert';
import { Button } from '@/components/ui/button';
import { Skeleton } from '@/components/ui/skeleton';

interface ProjectGuardProps {
  children: React.ReactNode;
}

export function ProjectGuard({ children }: ProjectGuardProps) {
  const { t } = useTranslation();
  const { selectedProjectId, error, isFetching, refetch } = useDefaultProject();

  if (error) {
    return (
      <div className='flex flex-1 items-center justify-center p-6'>
        <div className='w-full max-w-md space-y-4'>
          <Alert variant='destructive'>
            <AlertTitle>{t('common.errors.loadFailed')}</AlertTitle>
            <AlertDescription>{error.message}</AlertDescription>
          </Alert>
          <Button variant='outline' disabled={isFetching} onClick={() => void refetch()}>
            {t('common.buttons.retry')}
          </Button>
        </div>
      </div>
    );
  }

  if (!selectedProjectId) {
    return (
      <div className='flex flex-1 items-center justify-center p-6'>
        <div className='space-y-4'>
          <Skeleton className='h-8 w-48' />
          <Skeleton className='h-4 w-32' />
        </div>
      </div>
    );
  }

  return <>{children}</>;
}
