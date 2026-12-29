import { useSyncExternalStore } from 'react';
import { onlineManager, useQuery, useQueryClient } from '@tanstack/react-query';
import { z } from 'zod';
import { usePermissions } from '@/hooks/usePermissions';
import { apiRequest } from '@/lib/api-client';
import { getTokenFromStorage, useAuthStore, type AuthUser } from '@/stores/authStore';
import { inspectPresetAddress, presetName } from '@/features/system/data/proxy-preset-address';

// The value is the exact, credential-free server key, not a port, normalized URL or array index.
const reference = z.string().refine((value) => inspectPresetAddress(value)?.editable === true);
const preset = z.object({ name: z.string().min(1), url: reference });
const account = z.object({
  id: z.number().int().positive(), name: z.string(), site: z.string(), exitURL: reference.nullable(),
  channelIDs: z.array(z.number().int().positive()), bindingCount: z.number().int().nonnegative(),
  revision: z.string(), editSupported: z.boolean(),
});
const directory = z.object({
  presets: z.array(preset), accounts: z.array(account), profiles: z.array(z.object({ id: z.string(), family: z.string() })),
});
export type ChannelExitPreset = z.infer<typeof preset>;
export type ChannelExitAccount = z.infer<typeof account>;
export type ChannelExitOptions = z.infer<typeof directory>;
export type ExitDirectoryStatus = 'loading' | 'failed' | 'forbidden' | 'ready';
export const channelExitOptionsKey = ['axo', 'egress', 'exit-options'] as const;
// A new login (even as the same owner) must prove access with its own GET. Never key by a bearer.
let sessionEpoch = 0;
useAuthStore.subscribe(({ auth }, { auth: previous }) => {
  if (auth.accessToken !== previous.accessToken || auth.user?.id !== previous.user?.id || auth.user?.isOwner !== previous.user?.isOwner) sessionEpoch++;
});
export const channelExitOptionsOwnerKey = (ownerID: string | undefined) => [...channelExitOptionsKey, globalThis.location?.origin, ownerID, sessionEpoch] as const;

function subscribeStorage(notify: () => void) {
  window.addEventListener('storage', notify);
  return () => window.removeEventListener('storage', notify);
}

export type BoundExitTarget = { channelID: number; accountID: number; bindingCount: number };
export function exclusiveExitAccount(data: ChannelExitOptions | undefined, target: BoundExitTarget) {
  if (!data) return;
  const account = data.accounts.find((a) => a.id === target.accountID);
  if (account?.editSupported && account.exitURL && account.revision.trim() && account.bindingCount === target.bindingCount &&
      account.channelIDs.length === 1 && account.channelIDs[0] === target.channelID &&
      !data.accounts.some((a) => a.id !== target.accountID && a.channelIDs.includes(target.channelID))) return account;
}

// An idle reread can still return the very revision the server just rejected. Retire it in this
// session's directory, including across cancel/reopen; don't ever rebase a click onto a new revision.
const rejectedRevisions = new WeakMap<object, Map<number, string>>();
export type BoundExitResult = 'updated' | 'conflict' | 'failed' | 'forbidden' | 'unverified';
export interface BoundExitDirectory {
  data?: ChannelExitOptions;
  status: ExitDirectoryStatus;
  refreshing: boolean;
  rejectedRevision: (accountID: number) => string | undefined;
  changeBoundExit: (target: BoundExitTarget, expectedRevision: string, presetURL: string) => Promise<BoundExitResult>;
}

export function duplicateExitNames(presets: readonly ChannelExitPreset[]) {
  const seen = new Set<string>();
  const repeated = new Set<string>();
  for (const { name } of presets) {
    if (seen.has(name)) repeated.add(name); else seen.add(name);
  }
  return repeated;
}

// One or more retained accounts are read-only here. Only the automatic-account case takes a preset command.
export function fixedExitFeedback(status: ExitDirectoryStatus, directory: ChannelExitOptions | undefined, counts: Map<number, number>, draft: string) {
  if (status !== 'ready' || !directory) return status === 'ready' ? 'loading' : status;
  if (counts.size) {
    for (const id of counts.keys()) {
      if (!directory.accounts.find((a) => a.id === id)?.exitURL) return 'noAccountExit';
    }
    return 'inherited';
  }
  if (draft && !directory.presets.some((p) => p.url === draft)) return 'removed';
  if (!directory.presets.length) return 'empty';
  return draft ? 'selected' : 'choose';
}

export function useChannelExitOptions(enabled: boolean) {
  const { user, isOwner } = usePermissions();
  const auth = useAuthStore((state) => state.auth);
  const client = useQueryClient();
  const sessionMatches = useSyncExternalStore(subscribeStorage, () => auth.accessToken === getTokenFromStorage(), () => false);
  const owner = !!auth.accessToken && sessionMatches && auth.user?.isOwner === true && isOwner && auth.user.id === user?.id;
  const selectionScope = owner ? sessionEpoch : -1;
  const queryKey = channelExitOptionsOwnerKey(user?.id);
  const currentOwner = () => {
    const current = useAuthStore.getState().auth;
    const me = client.getQueryData<AuthUser>(['me']);
    return owner && selectionScope === sessionEpoch && current.user?.isOwner === true && current.user.id === user?.id &&
      (!me || (me.isOwner === true && me.id === current.user.id)) && current.accessToken === getTokenFromStorage();
  };
  const allowed = enabled && owner;
  const query = useQuery({
    queryKey,
    enabled: allowed,
    retry: false,
    networkMode: 'always',
    staleTime: 15_000,
    refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => {
      if (!currentOwner()) throw new Error('forbidden');
      try {
        const result = directory.parse(await apiRequest<unknown>('/admin/axo/channel-exit-options', { requireAuth: true, signal }));
        if (!currentOwner()) throw new Error('forbidden');
        // Never use the address or an unsafe legacy name as a display name.
        result.presets = result.presets.filter((p) => presetName(p.name) !== '');
        return result;
      } catch (error) {
        const status = error && typeof error === 'object' && 'status' in error ? error.status : 0;
        // Neither the server error body nor Zod's input belongs in the query cache or user feedback.
        throw new Error(!currentOwner() || status === 401 || status === 403 ? 'forbidden' : 'failed');
      }
    },
  });
  const data = allowed && query.isSuccess ? query.data : undefined;
  const status: ExitDirectoryStatus = !owner || query.error?.message === 'forbidden' ? 'forbidden'
    : query.isError ? 'failed' : data ? 'ready' : 'loading';
  const directoryQuery = () => client.getQueryCache().find<ChannelExitOptions>({ queryKey, exact: true });
  const rejectedRevision = (accountID: number) => {
    const entry = directoryQuery();
    return entry && rejectedRevisions.get(entry)?.get(accountID);
  };
  const changeBoundExit = async (target: BoundExitTarget, expectedRevision: string, presetURL: string): Promise<BoundExitResult> => {
    if (!allowed || !currentOwner()) return 'forbidden';
    const entry = directoryQuery();
    const state = entry?.state;
    const current = exclusiveExitAccount(state?.data, target);
    if (!entry || state?.status !== 'success' || state.fetchStatus !== 'idle' || state.isInvalidated || !onlineManager.isOnline() || globalThis.navigator?.onLine === false ||
        !current || current.revision !== expectedRevision || rejectedRevision(target.accountID) === expectedRevision ||
        current.exitURL === presetURL || !state.data?.presets.some((p) => p.url === presetURL)) return 'conflict';

    // Dispatch only this manual click. No mutation queue, optimistic update, retry or raw error body.
    const retired = rejectedRevisions.get(entry) ?? new Map<number, string>();
    retired.set(target.accountID, expectedRevision); // Synchronous single flight, even if the dialog is reopened.
    rejectedRevisions.set(entry, retired);
    let result: BoundExitResult = 'updated';
    try {
      await apiRequest<void>(`/admin/axo/accounts/${target.accountID}/exit-preset`, {
        method: 'PUT', requireAuth: true, expectedStatus: 204, responseType: 'none', body: { channelID: target.channelID, expectedRevision, presetURL, confirmed: true },
      });
    } catch (error) {
      const code = error && typeof error === 'object' && 'status' in error ? error.status : 0;
      result = code === 409 ? 'conflict' : code === 401 || code === 403 ? 'forbidden' : 'failed';
    }
    if (!currentOwner() || directoryQuery() !== entry) return 'forbidden';
    if (result === 'failed' && retired.get(target.accountID) === expectedRevision) retired.delete(target.accountID);
    if (result === 'updated') {
      // These views also display account routes. Mark them stale for their next open, without
      // requesting /state, transport status or any upstream as part of this action.
      void client.invalidateQueries({ queryKey: ['axo', 'egress', 'state', user?.id], refetchType: 'none' });
      void client.invalidateQueries({ queryKey: ['axo', 'egress', 'status'], exact: true, refetchType: 'none' });
    }
    // Explicitly reread even if the user closed the form while the confirmed PUT was in flight.
    const after = await query.refetch();
    if (!currentOwner()) return 'forbidden';
    if (result === 'updated') {
      const observed = after.isSuccess && exclusiveExitAccount(after.data, target);
      if (!observed || observed.exitURL !== presetURL || observed.revision === expectedRevision) return 'unverified';
    }
    return result;
  };
  return {
    data, owner, selectionScope, status, refreshing: allowed && query.isFetching, changeBoundExit, rejectedRevision,
    reload: () => {
      if (!enabled) return;
      if (allowed) void query.refetch();
      else void client.invalidateQueries({ queryKey: ['me'], exact: true });
    },
  };
}
