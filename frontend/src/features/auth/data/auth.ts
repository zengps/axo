import { useEffect } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useRouter } from '@tanstack/react-router';
import { graphqlRequest } from '@/gql/graphql';
import { ME_QUERY } from '@/gql/users';
import { toast } from 'sonner';
import { useAuthStore } from '@/stores/authStore';
import { AuthUser } from '@/stores/authStore';
import { authApi } from '@/lib/api-client';
import i18n from '@/lib/i18n';

export interface SignInInput {
  username: string;
  password: string;
  rememberMe: boolean;
}

interface MeResponse {
  me: AuthUser;
}

export function useMe(enabled = true) {
  const setUser = useAuthStore((state) => state.auth.setUser);
  const accessToken = useAuthStore((state) => state.auth.accessToken);
  const queryClient = useQueryClient();

  const query = useQuery({
    queryKey: ['me'],
    queryFn: async ({ signal }) => {
      const data = await graphqlRequest<MeResponse>(ME_QUERY, undefined, undefined, { signal });
      return data.me;
    },
    enabled: enabled && !!accessToken,
    retry: false,
  });

  // Update auth store when data changes
  useEffect(() => {
    // An effect from before sign-out/account switch must not re-persist the evicted user.
    if (query.data && useAuthStore.getState().auth.accessToken && queryClient.getQueryData(['me']) === query.data) {
      const userLanguage = query.data.preferLanguage || 'en';

      // Every permission consumer shares this query. Persist and broadcast each
      // new user value once, not once per row observing the same cached object.
      if (useAuthStore.getState().auth.user !== query.data) {
        setUser(query.data);
      }

      // Initialize i18n with user's preferred language
      if (userLanguage !== i18n.language) {
        i18n.changeLanguage(userLanguage);
      }
    }
  }, [query.data, queryClient, setUser]);

  return query;
}

export function useSignIn() {
  const { setUser, setAccessToken } = useAuthStore((state) => state.auth);
  const router = useRouter();

  return useMutation({
    mutationFn: async (input: SignInInput) => {
      return await authApi.signIn({ email: input.username, password: input.password });
    },
    onSuccess: (data, input) => {

      const userLanguage = data.user.preferLanguage || 'en';

      // Update auth store
      setAccessToken(data.token, input.rememberMe);
      setUser(data.user);

      // Initialize i18n with user's preferred language
      if (userLanguage !== i18n.language) {
        i18n.changeLanguage(userLanguage);
      }

      toast.success(i18n.t('common.success.signedIn'));

      // Redirect based on user role
      // Owner users go to dashboard, non-owner users go to requests page
      const redirectPath = data.user.isOwner ? '/' : '/project/playground';
      router.navigate({ to: redirectPath });
    },
    onError: (error: Error) => {
      const errorMessage = error.message || i18n.t('auth.signIn.error');
      toast.error(errorMessage);
    },
  });
}

export function useSignOut() {
  const { reset } = useAuthStore((state) => state.auth);
  const router = useRouter();

  return () => {
    // Clear auth store
    reset();

    toast.success(i18n.t('common.success.signedOut'));

    // Redirect to sign in page
    router.navigate({ to: '/sign-in' });
  };
}


export function useOIDCProviders() {
  return useQuery({
    queryKey: ['oidc-providers'],
    queryFn: async () => {
      const response = await authApi.getOIDCProviders();
      return response.data || [];
    },
    staleTime: 5 * 60 * 1000, // 5 minutes
    retry: 1,
  });
}


export function useOIDCExchange() {
  const { setUser, setAccessToken } = useAuthStore((state) => state.auth);
  const router = useRouter();

  return useMutation({
    mutationFn: async (code: string) => {
      return await authApi.exchangeOIDCCode(code);
    },
    onSuccess: (response) => {
      const data = response.data;
      
      const userLanguage = data.user.preferLanguage || 'en';

      // Update auth store
      setAccessToken(data.token);
      setUser(data.user);

      // Initialize i18n with user's preferred language
      if (userLanguage !== i18n.language) {
        i18n.changeLanguage(userLanguage);
      }

      toast.success(i18n.t('common.success.signedIn'));

      // Redirect based on user role
      const redirectPath = data.user.isOwner ? '/' : '/project/playground';
      router.navigate({ to: redirectPath });
    },
    onError: (error: unknown) => {
      const errorMessage = error instanceof Error ? error.message : 'SSO login failed';
      toast.error(errorMessage);
      router.navigate({ to: '/sign-in' });
    },
  });
}
