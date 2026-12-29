import { useEffect } from 'react';
import { useRouter } from '@tanstack/react-router';
import { useTranslation } from 'react-i18next';
import { isAuthError } from '@/gql/graphql';
import { useAuthStore } from '@/stores/authStore';
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert';
import { Button } from '@/components/ui/button';
import { Skeleton } from '@/components/ui/skeleton';
import { useMe } from '@/features/auth/data/auth';

interface AuthGuardProps {
  children: React.ReactNode;
}

export function AuthGuard({ children }: AuthGuardProps) {
  const router = useRouter();
  const { t } = useTranslation();
  const { accessToken, reset } = useAuthStore((state) => state.auth);
  const { data: me, isPending, error, isFetching, refetch } = useMe();
  const authFailed = !!error && isAuthError(error);

  useEffect(() => {
    if (accessToken && authFailed) {
      // Clear both the persisted token and cached user before returning to sign-in.
      reset();
    }
    if (!accessToken || authFailed) {
      void router.navigate({ to: '/sign-in', replace: true });
    }
  }, [accessToken, authFailed, reset, router]);

  if (!accessToken || isPending || authFailed) {
    return (
      <div className='flex h-screen items-center justify-center'>
        <div className='space-y-4'>
          <Skeleton className='h-8 w-48' />
          <Skeleton className='h-4 w-32' />
        </div>
      </div>
    );
  }

  if (error) {
    return (
      <div className='flex h-screen items-center justify-center p-6'>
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

  return me ? <>{children}</> : null;
}
