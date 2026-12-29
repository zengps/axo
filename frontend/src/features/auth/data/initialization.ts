import { useMutation, useQuery } from '@tanstack/react-query';
import { useRouter } from '@tanstack/react-router';
import { toast } from 'sonner';
import { systemApi } from '@/lib/api-client';
import i18n from '@/lib/i18n';
import { useMe } from './auth';

export interface InitializeSystemInput {
  username: string;
  ownerPassword: string;
  ownerFirstName: string;
  ownerLastName: string;
  brandName: string;
  preferLanguage?: string;
}

export interface InitializeSystemPayload {
  success: boolean;
  message: string;
}

export function useSystemStatus() {
  return useQuery({
    queryKey: ['systemStatus'],
    queryFn: systemApi.getStatus,
    retry: 1, // Allow one retry to handle network hiccups on first load
    retryDelay: 500, // Wait 500ms before retry
    refetchOnWindowFocus: false,
    staleTime: 5 * 60 * 1000, // Consider data fresh for 5 minutes
  });
}

// Neither the instance capability alone nor channel-read scopes grant owner-only monitor access.
export function useMonitorEnabled(): boolean | undefined {
  const status = useSystemStatus();
  const me = useMe();
  if (status.isPending || me.isPending) return undefined;
  return status.isSuccess && status.data?.capabilities?.monitor === true && me.isSuccess && me.data?.isOwner === true;
}


export function useInitializeSystem() {
  const router = useRouter();

  return useMutation({
    mutationFn: async (input: InitializeSystemInput): Promise<InitializeSystemPayload> => {
      const { username, ...settings } = input;
      const data = await systemApi.initialize({ ownerEmail: username, ...settings });
      if (!data.success) {
        throw new Error(data.message || i18n.t('initialization.form.error'));
      }
      return data;
    },
    onSuccess: (data) => {
      toast.success(data.message);

      // 初始化成功后跳转到登录页面
      router.navigate({ to: '/sign-in' });
    },
    onError: (error: Error) => {
      const errorMessage = error.message || i18n.t('common.errors.initializationFailed');
      toast.error(errorMessage);
    },
  });
}
