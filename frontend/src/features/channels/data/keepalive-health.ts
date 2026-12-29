import { useQuery } from '@tanstack/react-query';
import { z } from 'zod';
import { apiRequest } from '@/lib/api-client';
import { usePermissions } from '@/hooks/usePermissions';
import { isBenchEnabled } from '@/config/bench';
import { useSelectedProjectId } from '@/stores/projectStore';

const keepaliveSampleSchema = z.object({
  id: z.string(),
  model: z.string(),
  probed_at: z.number(),
  ok: z.boolean(),
  latency_ms: z.number(),
});

export type KeepaliveHealthSample = z.infer<typeof keepaliveSampleSchema>;
export type KeepaliveHealth = Record<string, KeepaliveHealthSample[]>;

const keepaliveHealthSchema = z.record(z.string(), z.array(keepaliveSampleSchema));

export const KEEPALIVE_HEALTH_PATH = '/admin/axo/bench/keepalive/health';
export const KEEPALIVE_HEALTH_POLL_MS = 10_000;

export function keepaliveHealthQueryKey(userId: string | undefined, projectId: string | null | undefined) {
  return ['axo', 'bench', 'keepalive', 'channel-health', userId, projectId] as const;
}

/**
 * Additive channel health from completed keepalive runs. Only the local host owner
 * may read it, and only for the selected project. Failures are isolated from the
 * ordinary probe/monitor health queries; the caller ignores this query's data
 * whenever access or project scope no longer matches.
 */
export function useKeepaliveChannelHealth(enabled: boolean) {
  const { user, isOwner } = usePermissions();
  const projectId = useSelectedProjectId();
  const allowed = enabled && isBenchEnabled() && !!projectId && isOwner && !!user;

  const query = useQuery({
    queryKey: keepaliveHealthQueryKey(allowed ? user?.id : undefined, allowed ? projectId : undefined),
    enabled: allowed,
    queryFn: async ({ signal }) => {
      if (!projectId) throw new Error('No project selected');
      const data = await apiRequest<unknown>(KEEPALIVE_HEALTH_PATH, {
        requireAuth: true,
        headers: { 'X-Project-ID': projectId },
        signal,
      });
      return keepaliveHealthSchema.parse(data);
    },
    staleTime: 0,
    refetchInterval: KEEPALIVE_HEALTH_POLL_MS,
    refetchIntervalInBackground: false,
    retry: false,
  });
  return { ...query, data: allowed && query.isSuccess ? query.data : undefined };
}
