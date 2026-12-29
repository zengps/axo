import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { apiRequest } from '@/lib/api-client';
import { useAuthStore } from '@/stores/authStore';
import { usePermissions } from '@/hooks/usePermissions';
import type { OverrideOperation } from '@/features/channels/data/schema';
import { channelExitOptionsKey } from '@/features/channels/data/channel-exit-options';

export interface SiteAccount {
  id: number;
  name: string;
  site: string;
  display_group?: string;
  proxy_url: string;
  remark: string;
  identity?: {
    claude_device_id: string;
    codex_installation_id: string;
    claude_namespace: string;
    codex_namespace: string;
    error?: string;
  };
}

export type AccountInput = Pick<SiteAccount, 'name' | 'site' | 'display_group' | 'proxy_url' | 'remark'>;

export function accountDisplayGroup(account: SiteAccount): string {
  return account.display_group?.trim() || account.site.trim();
}

export interface Credential {
  id: string;
  label: string;
  enabled: boolean;
  account_id: number;
  masked?: string;
  effective_proxy?: string;
  proxy_source?: 'account' | 'channel' | 'environment' | 'direct' | 'unconfigured' | 'scoped_only';
}

export interface ChannelConfig {
  persona: 'none' | 'headers' | 'claude-code' | 'codex-cli';
  profile_id: string;
  gate: 'basic' | 'any' | 'ag' | 'cc';
  auth: 'x-api-key' | 'bearer';
  instructions: 'top' | 'fold';
  isolation: 'standard' | 'strict';
  omp_history_compatibility: boolean;
  omp_tool_name_rewrite: boolean;
  gemini_tool_call_compatibility: boolean;
  native_turn_recovery?: boolean;
  header_template_id: string;
}

export interface EgressChannel {
  id: number;
  name: string;
  type: string;
  api_formats?: string[];
  native_turn_recovery_available?: boolean;
  enabled: boolean;
  models: string[];
  credentials: Credential[];
  config: ChannelConfig;
  user_agent?: string;
  user_agent_source?: 'profile' | 'custom' | 'client' | 'removed' | 'default';
  header_override_count: number;
  body_override_count: number;
}

export interface TransportProfile {
  id: string;
  family: string;
  source?: string;
  is_default?: boolean;
  channel_count?: number;
  user_agent?: string;
  tls_stack?: string;
  tls_config?: string;
  tls_alpn: string[];
  template_ja3?: string;
  template_ja4?: string;
  template_ja3_string?: string;
  template_fingerprint_source?: 'captured-template' | 'configured-template';
  observed_ja3?: string;
  observed_ja4?: string;
  observed_ja3_string?: string;
  observed_alpn: string[];
  observed_source?: 'local-helper-sample' | 'local-profile-sample';
  observed_error?: string;
  header_order: string[];
  header_order_source?: 'configured-template';
  error?: string;
}

export interface EgressState {
  accounts: SiteAccount[];
  channels: EgressChannel[];
  profiles: TransportProfile[];
  local_cli?: Partial<Record<'claude' | 'codex', string>>;
}

export interface EgressTransport {
  stack: string;
  generation: number;
  channel_id: number;
  channel_name: string;
  account_id?: number;
  retired: boolean;
  kind: string;
  profile?: string;
  proxy: string;
  installation_id?: string;
  session?: string;
  sent: number;
  recorded: number;
  sessions: number;
  failed: number;
  avg_duration_ms?: number;
  avg_first_token_ms?: number;
  latest_at?: string;
  latest_status?: number;
  latest_outcome?: string;
  in_flight: number;
  closed: boolean;
  pool: { idle: number; active: number; dials: number; reused: number; resumed: number };
}

export interface EgressStatus {
  transports: EgressTransport[];
  checks: {
    severity: 'error' | 'warning' | 'ok';
    code: string;
    message: string;
    channel_name?: string;
    credential_label?: string;
  }[];
}

export interface APIKeyProfile {
  id: number;
  name: string;
  client_profile: 'default' | 'omp';
}

const base = '/admin/axo';
const stateKey = ['axo', 'egress', 'state'];
const statusKey = ['axo', 'egress', 'status'];
const clientsKey = ['axo', 'egress', 'api-key-profiles'];

const request = async <T>(path: string, options: Parameters<typeof apiRequest>[1] = {}): Promise<T> => {
  try {
    return await apiRequest<T>(`${base}${path}`, { ...options, requireAuth: true });
  } catch (error) {
    if (error && typeof error === 'object' && 'status' in error && error.status === 401) {
      useAuthStore.getState().auth.reset();
    }
    throw error;
  }
};

export const egressApi = {
  state: (signal?: AbortSignal) => request<EgressState>('/state', { signal }),
  status: (signal?: AbortSignal) => request<EgressStatus>('/status', { signal }),
  createAccount: (input: AccountInput) => request<SiteAccount>('/accounts', { method: 'POST', body: input }),
  updateAccount: (id: number, input: AccountInput) =>
    request<SiteAccount>(`/accounts/${id}`, { method: 'PUT', body: input }),
  deleteAccount: (id: number) => request<void>(`/accounts/${id}`, { method: 'DELETE' }),
  renameAccountGroup: (account_ids: number[], display_group: string) =>
    request<SiteAccount[]>('/account-groups/rename', { method: 'POST', body: { account_ids, display_group } }),
  moveAccountGroup: (id: number, display_group: string) =>
    request<SiteAccount[]>(`/accounts/${id}/display-group`, { method: 'PUT', body: { display_group } }),
  saveChannel: (id: number, config: ChannelConfig, bindings?: { credential_id: string; account_id: number }[], header_override_operations?: OverrideOperation[]) =>
    request<EgressChannel>(`/channels/${id}`, { method: 'PUT', body: { config, bindings, ...(header_override_operations === undefined ? {} : { header_override_operations }) } }),
  clientProfiles: (signal?: AbortSignal) => request<APIKeyProfile[]>('/api-key-profiles', { signal }),
  saveClientProfile: (id: number, client_profile: APIKeyProfile['client_profile']) =>
    request<APIKeyProfile>(`/api-key-profiles/${id}`, { method: 'PUT', body: { client_profile } }),
};

function useIsOwnerAllowed(enabled: boolean) {
  const { user, isOwner } = usePermissions();
  const auth = useAuthStore((state) => state.auth);
  const allowed = enabled && !!auth.accessToken && auth.user?.isOwner === true && isOwner && auth.user.id === user?.id;
  return { allowed, userId: user?.id };
}

export function useEgressState(enabled = true) {
  const { allowed, userId } = useIsOwnerAllowed(enabled);
  const query = useQuery({ queryKey: [...stateKey, userId], queryFn: ({ signal }) => egressApi.state(signal), enabled: allowed, retry: false, staleTime: 30_000 });
  return { ...query, data: allowed && query.isSuccess ? query.data : undefined };
}

export function useEgressStatus(enabled = true) {
  const { allowed, userId } = useIsOwnerAllowed(enabled);
  const query = useQuery({ queryKey: [...statusKey, userId], queryFn: ({ signal }) => egressApi.status(signal), enabled: allowed, retry: false });
  return { ...query, data: allowed && query.isSuccess ? query.data : undefined };
}

export function useClientProfiles(enabled: boolean) {
  const { allowed, userId } = useIsOwnerAllowed(enabled);
  const query = useQuery({ queryKey: [...clientsKey, userId], queryFn: ({ signal }) => egressApi.clientProfiles(signal), enabled: allowed, retry: false });
  return { ...query, data: allowed && query.isSuccess ? query.data : undefined };
}
export function useSaveAccount() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ id, input }: { id?: number; input: AccountInput }) =>
      id === undefined ? egressApi.createAccount(input) : egressApi.updateAccount(id, input),
    onSuccess: async () => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: stateKey }),
        queryClient.invalidateQueries({ queryKey: channelExitOptionsKey }),
        queryClient.invalidateQueries({ queryKey: statusKey }),
      ]);
    },
  });
}

export function useDeleteAccount() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: egressApi.deleteAccount,
    onSuccess: async () => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: stateKey }),
        queryClient.invalidateQueries({ queryKey: statusKey }),
        queryClient.invalidateQueries({ queryKey: channelExitOptionsKey }),
      ]);
    },
  });
}

export function useSaveAccountGroup() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (input: { id: number; display_group: string } | { account_ids: number[]; display_group: string }) =>
      'id' in input
        ? egressApi.moveAccountGroup(input.id, input.display_group)
        : egressApi.renameAccountGroup(input.account_ids, input.display_group),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: stateKey });
    },
  });
}

export function useSaveChannel() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ id, config, bindings, header_override_operations }: {
      id: number;
      config: ChannelConfig;
      bindings?: { credential_id: string; account_id: number }[];
      header_override_operations?: OverrideOperation[];
    }) => egressApi.saveChannel(id, config, bindings, header_override_operations),
    onSuccess: async () => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: stateKey }),
        queryClient.invalidateQueries({ queryKey: channelExitOptionsKey }),
        queryClient.invalidateQueries({ queryKey: statusKey }),
        queryClient.invalidateQueries({ queryKey: ['channels'] }),
      ]);
    },
  });
}

export function useSaveClientProfile() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ id, client_profile }: Pick<APIKeyProfile, 'id' | 'client_profile'>) =>
      egressApi.saveClientProfile(id, client_profile),
    onMutate: () => useAuthStore.getState().auth.user?.id,
    onSuccess: async (profile, _input, userId) => {
      if (!userId) return;
      const queryKey = [...clientsKey, userId];
      await queryClient.cancelQueries({ queryKey, exact: true });
      queryClient.setQueryData<APIKeyProfile[]>(queryKey, (profiles) =>
        profiles?.map((item) => item.id === profile.id ? profile : item)
      );
    },
  });
}

export function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}
