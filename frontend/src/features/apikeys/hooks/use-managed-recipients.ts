import { useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query';
import { apiRequest, type SystemStatus } from '@/lib/api-client';
import { useSystemStatus } from '@/features/auth/data/initialization';
import { getTokenFromStorage, useAuthStore, type AuthUser } from '@/stores/authStore';
import { useProjectStore, useSelectedProjectId } from '@/stores/projectStore';
import { readRecipients, RecipientError, writeRecipient, type RecipientChange, type RecipientDirectory } from '../data/managed-recipients';

export type RecipientScope = { ownerId: string; projectId: string; session: number };
export const recipientDirectoryKey = ({ ownerId, projectId }: RecipientScope) => ['managedRecipients', ownerId, projectId] as const;
const ownerProofKey = ({ ownerId, projectId, session }: RecipientScope) => ['managedRecipientOwner', ownerId, projectId, session] as const;

// /me elsewhere uses a global ['me'] cache. A previous login's cached owner must never
// authorize the next login, even for one render. Use an epoch, not a credential, in cache keys.
let session = 0;
useAuthStore.subscribe((next, previous) => {
  if (next.auth.accessToken !== previous.auth.accessToken) session++;
});

type Session = { accessToken: string; user: AuthUser | null };
function candidate(status: SystemStatus | undefined, auth: Session, projectId: string | null): RecipientScope | null {
  if (status?.capabilities?.managedRecipients !== true || auth.user?.isOwner !== true || typeof auth.user.id !== 'string' || !auth.user.id ||
      !auth.accessToken || getTokenFromStorage() !== auth.accessToken || !projectId || !/^gid:\/\/axonhub\/Project\/[1-9]\d*$/.test(projectId)) return null;
  return { ownerId: auth.user.id, projectId, session };
}

// A project owner, a wildcard scope or a persisted user without a verified /me is not sufficient.
export function useManagedRecipientScope() {
  const status = useSystemStatus();
  const auth = useAuthStore((s) => s.auth);
  const projectId = useSelectedProjectId();
  const scope = candidate(status.isSuccess ? status.data : undefined, auth, projectId);
  const owner = useQuery({
    queryKey: scope ? ownerProofKey(scope) : ['managedRecipientOwner', null], enabled: !!scope,
    queryFn: async () => {
      if (!scope || session !== scope.session || useProjectStore.getState().selectedProjectId !== scope.projectId) return false;
      try {
        const response = await apiRequest<{ data?: { me?: Pick<AuthUser, 'id' | 'isOwner'> }; errors?: unknown[] }>('/admin/graphql', {
          method: 'POST', requireAuth: true, headers: { 'X-Project-ID': scope.projectId },
          body: { operationName: 'ManagedRecipientOwner', query: 'query ManagedRecipientOwner { me { id isOwner } }' },
        });
        return !response.errors?.length && response.data?.me?.isOwner === true && response.data.me.id === scope.ownerId;
      } catch {
        return false; // No proof, no UI or directory request. Never expose a stale session's response/error.
      }
    },
    staleTime: 0, gcTime: 0, retry: false, refetchOnWindowFocus: true,
  });
  return scope && owner.isSuccess && owner.data === true ? scope : null;
}

function isCurrent(client: QueryClient, expected: RecipientScope): boolean {
  const auth = useAuthStore.getState().auth;
  const status = client.getQueryState<SystemStatus>(['systemStatus']);
  const scope = candidate(status?.status === 'success' ? status.data : undefined, auth, useProjectStore.getState().selectedProjectId);
  const proof = client.getQueryState<boolean>(ownerProofKey(expected));
  return scope !== null && scope.projectId === expected.projectId && scope.ownerId === expected.ownerId &&
    scope.session === expected.session && proof?.status === 'success' && proof.data === true;
}

// Check at dispatch as well as at completion. An old callback must neither retarget a new project
// nor show a late issuance response or apply an old session's 401 to a new owner.
async function inScope<T>(client: QueryClient, scope: RecipientScope, run: () => Promise<T>): Promise<T> {
  const check = () => { if (!isCurrent(client, scope)) throw new RecipientError('scope'); };
  check();
  const result = await run().catch((error) => { check(); throw error; });
  check();
  return result;
}

export function useManagedRecipients(scope: RecipientScope) {
  const client = useQueryClient();
  const queryKey = recipientDirectoryKey(scope);
  // The page's project guard already populated the owner-scoped project names. Never guess a default project.
  const projectName = client.getQueryData<{ id: string; name: string }[]>(['myProjects', scope.ownerId])?.find(({ id }) => id === scope.projectId)?.name;
  const query = useQuery({
    queryKey, queryFn: () => inScope(client, scope, () => readRecipients(scope.projectId)),
    staleTime: 0, retry: false, refetchOnWindowFocus: false, networkMode: 'always',
  });

  const submit = async (change: RecipientChange) => {
    try {
      return await inScope(client, scope, async () => {
        const state = client.getQueryState<RecipientDirectory>(queryKey);
        if (state?.status !== 'success' || !state.data || state.fetchStatus !== 'idle' || state.isInvalidated) {
          throw new RecipientError('changed');
        }
        const receipt = await writeRecipient(scope.projectId, state.data, change);
        if (receipt && isCurrent(client, scope)) {
          // The ordinary Key table may show the new non-authenticating reference, never the wire value.
          void client.invalidateQueries({ queryKey: ['apiKeys'], predicate: (q) => q.queryKey.at(-1) === scope.projectId });
        }
        return receipt;
      });
    } finally {
      // The server is authoritative even after a conflict or lost reply (especially on issue).
      // Reread only this owner's project. Never reconstruct or replay the write from new data.
      void client.invalidateQueries({ queryKey, exact: true, refetchType: isCurrent(client, scope) ? 'active' : 'none' });
    }
  };
  return { query, submit, projectName };
}
