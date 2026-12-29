import { z } from 'zod';
import { useQuery } from '@tanstack/react-query';
import { graphqlRequest } from '@/gql/graphql';
import { useSelectedProjectId } from '@/stores/projectStore';
import { usePermissions } from '@/hooks/usePermissions';

export const usageStatsByUserSchema = z.object({
  userId: z.string(),
  userName: z.string(),
  requestCount: z.number(),
  totalTokens: z.number(),
  totalCost: z.number(),
});

export type UsageStatsByUser = z.infer<typeof usageStatsByUserSchema>;

const USAGE_STATS_BY_USER_QUERY = `
  query GetUsageStatsByUser($timeWindow: String) {
    usageStatsByUser(timeWindow: $timeWindow) {
      userId
      userName
      requestCount
      totalTokens
      totalCost
    }
  }
`;

export function useUsageStatsByUser(timeWindow?: string) {
  const selectedProjectId = useSelectedProjectId();

  return useQuery({
    queryKey: ['usageStatsByUser', timeWindow, selectedProjectId],
    queryFn: async () => {
      const headers = selectedProjectId ? { 'X-Project-ID': selectedProjectId } : undefined;
      const data = await graphqlRequest<{ usageStatsByUser: UsageStatsByUser[] }>(
        USAGE_STATS_BY_USER_QUERY,
        { timeWindow },
        headers
      );
      return data.usageStatsByUser.map((item) => usageStatsByUserSchema.parse(item));
    },
    enabled: !!selectedProjectId,
    refetchInterval: 60000,
    placeholderData: (previousData) => previousData,
  });
}

export const recipientUsageStatsSchema = z.object({
  recipientLabel: z.string().nullable(),
  requestCount: z.number(),
  totalTokens: z.number(),
  totalCost: z.number(),
});

export type RecipientUsageStats = z.infer<typeof recipientUsageStatsSchema>;

const USAGE_STATS_BY_RECIPIENT_QUERY = `
  query GetUsageStatsByRecipient($timeWindow: String) {
    usageStatsByRecipient(timeWindow: $timeWindow) {
      recipientLabel
      requestCount
      totalTokens
      totalCost
    }
  }
`;

export function useUsageStatsByRecipient(timeWindow?: string) {
  const selectedProjectId = useSelectedProjectId();
  const { isOwner } = usePermissions();

  return useQuery({
    queryKey: ['usageStatsByRecipient', selectedProjectId, timeWindow],
    queryFn: async () => {
      const data = await graphqlRequest<{ usageStatsByRecipient: RecipientUsageStats[] }>(
        USAGE_STATS_BY_RECIPIENT_QUERY,
        { timeWindow },
        { 'X-Project-ID': selectedProjectId! }
      );
      return recipientUsageStatsSchema.array().parse(data.usageStatsByRecipient);
    },
    enabled: isOwner && !!selectedProjectId,
    refetchInterval: 60000,
  });
}

