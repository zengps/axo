import { useQuery } from '@tanstack/react-query';
import { z } from 'zod';
import { graphqlRequest } from '@/gql/graphql';
import { usePermissions } from '@/hooks/usePermissions';
import { channelModelEntrySchema, channelStatusSchema } from './schema';

const associationChannelSchema = z.object({
  id: z.string(),
  name: z.string(),
  type: z.string(),
  status: channelStatusSchema,
  allModelEntries: z.array(channelModelEntrySchema),
  settings: z.object({
    hideOriginalModels: z.boolean().nullish(),
    hideMappedModels: z.boolean().nullish(),
    lowercaseModelId: z.boolean().nullish(),
    axoExcludedRoutingGroups: z.array(z.string()).nullish(),
  }).nullish(),
});

const associationCheckSchema = z.object({
  queryUnassociatedChannels: z.array(z.object({
    channel: associationChannelSchema,
    models: z.array(z.string()),
  })),
  models: z.object({ edges: z.array(z.object({ node: z.object({ modelID: z.string() }) })) }),
  systemModelSettings: z.object({
    fallbackToChannelsOnModelNotFound: z.boolean(),
    queryAllChannelModels: z.boolean(),
    modelBlacklistRegex: z.string(),
    hideUnroutableModelsInList: z.boolean(),
  }).optional(),
});

export type ChannelModelAssociationSnapshot = z.infer<typeof associationCheckSchema>;
export type AssociationChannel = z.infer<typeof associationChannelSchema>;

// The existing server matcher supplies the uncovered pairs and effective entries.
// Do not reproduce alias, hiding or developer-rule matching in the browser.
const CHANNEL_MODEL_ASSOCIATION_QUERY = `
  query ChannelModelAssociationCheck($includeSettings: Boolean!) {
    queryUnassociatedChannels {
      channel {
        id name type status
        allModelEntries { requestModel actualModel source }
        settings { hideOriginalModels hideMappedModels lowercaseModelId axoExcludedRoutingGroups }
      }
      models
    }
    models(where: { status: enabled }) {
      edges { node { modelID } }
    }
    systemModelSettings @include(if: $includeSettings) {
      fallbackToChannelsOnModelNotFound
      queryAllChannelModels
      modelBlacklistRegex
      hideUnroutableModelsInList
    }
  }
`;

export function useChannelModelAssociationCheck(open: boolean) {
  const { hasSystemScope } = usePermissions();
  const canRead = hasSystemScope('read_channels');
  const includeSettings = hasSystemScope('read_settings');

  return useQuery({
    queryKey: ['channelModelAssociationCheck', includeSettings],
    enabled: open && canRead,
    queryFn: async ({ signal }) => associationCheckSchema.parse(await graphqlRequest(
      CHANNEL_MODEL_ASSOCIATION_QUERY,
      { includeSettings },
      undefined,
      { signal }
    )),
    retry: false,
    staleTime: Infinity,
    refetchOnMount: 'always',
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
}
