import { useIsMutating, useQuery } from '@tanstack/react-query';
import { usePermissions } from '@/hooks/usePermissions';
import { apiRequest } from '@/lib/api-client';

/** Snapshot rates are USD per million tokens. An omitted cache rate is not zero. */
type ReferenceRates = {
  input: number;
  output: number;
  cache_read?: number;
  cache_write?: number;
};

export interface ModelReferencePrice extends ReferenceRates {
  model: string;
  provider: string;
  tiers?: (ReferenceRates & { tier: { type: 'context'; size: number } })[];
}

export interface ModelPricesSnapshot {
  source: string;
  interval_hours: number;
  updated_at: string | null;
  prices: ModelReferencePrice[];
  issues?: { model: string; provider: string; reason: string; retained: boolean }[];
}

export const MODEL_PRICES_ENDPOINT = '/admin/axo/model-prices';

// Share the settings page's last-good snapshot, including explicit refreshes.
// GET reads this instance's saved catalog; matching must never refresh the upstream.
export function useReferencePriceCatalog(open = true) {
  const { isOwner, user } = usePermissions();
  const ownerId = isOwner ? user?.id : undefined;
  const queryKey = ['axo', 'model-prices', ownerId] as const;
  const writing = useIsMutating({ mutationKey: queryKey }) > 0;
  const catalog = useQuery({
    queryKey,
    enabled: Boolean(ownerId) && open && !writing,
    queryFn: ({ signal }) => apiRequest<ModelPricesSnapshot>(MODEL_PRICES_ENDPOINT, { requireAuth: true, signal }),
    retry: false,
    staleTime: 30_000,
  });
  return { isOwner, queryKey, catalog, writing };
}
