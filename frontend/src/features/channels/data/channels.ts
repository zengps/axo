import { z } from 'zod';
import { useEffect, useMemo } from 'react';
import { keepPreviousData, useIsMutating, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { GraphQLRequestError, graphqlRequest } from '@/gql/graphql';
import { probeNoticeReason } from '@/lib/probe-notice';
import { useSelectedProjectId } from '@/stores/projectStore';
import { getTokenFromStorage, useAuthStore } from '@/stores/authStore';
import { pageInfoSchema } from '@/gql/pagination';
import { shouldNotifyChannelQueryError } from './channel-query-error';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { useErrorHandler } from '@/hooks/use-error-handler';
import { usePermissions } from '@/hooks/usePermissions';
import {
  Channel,
  ChannelConnection,
  ChannelSummaryConnection,
  CreateChannelInput,
  UpdateChannelInput,
  type ChannelProbeData,
  channelCallNameSourceSchema,
  channelSummarySchema,
  channelConnectionSchema,
  channelSchema,
  channelEndpointsResponseSchema,
  BulkImportChannelsInput,
  BulkImportChannelsResult,
  bulkImportChannelsResultSchema,
  BulkUpdateChannelOrderingInput,
  BulkUpdateChannelOrderingResult,
  bulkUpdateChannelOrderingResultSchema,
  channelSummaryConnectionSchema,
  ChannelSettings,
  ProxyConfig,
  ChannelPolicies,
  ChannelModelPrice,
  SaveChannelModelPriceInput,
  channelModelPriceSchema,
  testChannelAPIKeysPayloadSchema,
  testAPIKeyResultSchema,
} from './schema';
import { mergeChannelSettingsForUpdate, mergeOverrideHeaders } from '../utils/merge';
import { sameEgressSnapshot } from '../utils/egress';
import type { ChannelEgressInput, ChannelEgressSettings } from './schema';
import { channelExitOptionsKey } from './channel-exit-options';
import type { OverrideOperation } from './schema';
import type { ChannelModelPriceSnapshot } from '../utils/model-price-editor';

const QUERY_CHANNEL_NAMES_QUERY = `
  query QueryChannelNames($input: QueryChannelInput!) {
    queryChannels(input: $input) {
      edges {
        node {
          name
        }
        cursor
      }
      pageInfo {
        hasNextPage
        endCursor
      }
    }
  }
`;

const channelNamesConnectionSchema = z.object({
  edges: z.array(
    z.object({
      node: z.object({
        name: z.string(),
      }),
      cursor: z.string(),
    })
  ),
  pageInfo: pageInfoSchema.pick({
    hasNextPage: true,
    endCursor: true,
  }),
});

const CHANNEL_EGRESS_SELECTION = `
          axoExcludedRoutingGroups
          axoEgress {
            config {
              persona
              profileID
              gate
              auth
              instructions
              isolation
              ompHistoryCompatibility
              ompToolNameRewrite
              geminiToolCallCompatibility
              nativeTurnRecovery
              headerTemplateID
            }
            bindings {
              credentialID
              accountID
            }
            defaultAccountID
          }
`;

const CREATE_CHANNEL_MUTATION = `
  mutation CreateChannel($input: CreateChannelInput!) {
    createChannel(input: $input) {
      id
      type
      createdAt
      updatedAt
      baseURL
      name
      status
      policies {
        stream
        apiKeyAutoDisableRules { statusCodes keywordPatterns times action disableDurationMinutes disableUntilCron disableUntilTimezone }
      }
      supportedModels
      autoSyncSupportedModels
      autoSyncModelPattern
      manualModels
      tags
      defaultTestModel
      settings {
        extraModelPrefix
        modelMappings {
          from
          to
        }
        autoTrimedModelPrefixes
        hideOriginalModels
        hideMappedModels
        lowercaseModelId
        proxy {
          type
          url
          username
          password
          disableConnectionReuse
        }
        transformOptions {
          forceArrayInstructions
          forceArrayInputs
          replaceDeveloperRoleWithSystem
          reasoningEffortMapping { from to }
        }
        passThroughUserAgent
        passThroughBody
        retryableStatusCodes
        retryableErrorPatterns {
          pattern
          regex
        }
        modelProtocols {
          model
          apiFormats
          enabled
        }
        providerQuota {
          commandCode {
            authCookie
          }
        }
        ${CHANNEL_EGRESS_SELECTION}
      }
      orderingWeight
      remark
      defaultEndpoints {
        apiFormat
        path
        baseURL
        transport
      }
      endpoints {
        apiFormat
        path
        baseURL
        transport
      }
    }
  }
`;

const DUPLICATE_CHANNEL_MUTATION = `
  mutation DuplicateChannel($sourceID: ID!, $input: CreateChannelInput!) {
    duplicateChannel(sourceID: $sourceID, input: $input) {
      id
      type
      createdAt
      updatedAt
      baseURL
      name
      status
      policies {
        stream
        apiKeyAutoDisableRules { statusCodes keywordPatterns times action disableDurationMinutes disableUntilCron disableUntilTimezone }
      }
      supportedModels
      autoSyncSupportedModels
      autoSyncModelPattern
      manualModels
      tags
      defaultTestModel
      settings {
        extraModelPrefix
        modelMappings {
          from
          to
        }
        autoTrimedModelPrefixes
        hideOriginalModels
        hideMappedModels
        lowercaseModelId
        proxy {
          type
          url
          username
          password
          disableConnectionReuse
        }
        transformOptions {
          forceArrayInstructions
          forceArrayInputs
          replaceDeveloperRoleWithSystem
          reasoningEffortMapping { from to }
        }
        passThroughUserAgent
        passThroughBody
        retryableStatusCodes
        retryableErrorPatterns {
          pattern
          regex
        }
        modelProtocols {
          model
          apiFormats
          enabled
        }
        providerQuota {
          commandCode {
            authCookie
          }
        }
        ${CHANNEL_EGRESS_SELECTION}
      }
      orderingWeight
      remark
      defaultEndpoints {
        apiFormat
        path
        baseURL
        transport
      }
      endpoints {
        apiFormat
        path
        baseURL
        transport
      }
    }
  }
`;

const BULK_CREATE_CHANNELS_MUTATION = `
  mutation BulkCreateChannels($input: BulkCreateChannelsInput!) {
    bulkCreateChannels(input: $input) {
      id
      type
      createdAt
      updatedAt
      baseURL
      name
      status
      policies {
        stream
        apiKeyAutoDisableRules { statusCodes keywordPatterns times action disableDurationMinutes disableUntilCron disableUntilTimezone }
      }
      supportedModels
      autoSyncSupportedModels
      autoSyncModelPattern
      manualModels
      tags
      defaultTestModel
      settings {
        extraModelPrefix
        modelMappings {
          from
          to
        }
        autoTrimedModelPrefixes
        hideOriginalModels
        hideMappedModels
        lowercaseModelId
        proxy {
          type
          url
          username
          password
          disableConnectionReuse
        }
        transformOptions {
          forceArrayInstructions
          forceArrayInputs
          replaceDeveloperRoleWithSystem
          reasoningEffortMapping { from to }
        }
        passThroughUserAgent
        passThroughBody
        retryableStatusCodes
        retryableErrorPatterns {
          pattern
          regex
        }
        modelProtocols {
          model
          apiFormats
          enabled
        }
        providerQuota {
          commandCode {
            authCookie
          }
        }
        ${CHANNEL_EGRESS_SELECTION}
      }
      orderingWeight
      remark
      defaultEndpoints {
        apiFormat
        path
        baseURL
        transport
      }
      endpoints {
        apiFormat
        path
        baseURL
        transport
      }
    }
  }
`;

const UPDATE_CHANNEL_MUTATION = `
  mutation UpdateChannel($id: ID!, $input: UpdateChannelInput!) {
    updateChannel(id: $id, input: $input) {
      id
      type
      createdAt
      updatedAt
      baseURL
      name
      status
      policies {
        stream
        apiKeyAutoDisableRules { statusCodes keywordPatterns times action disableDurationMinutes disableUntilCron disableUntilTimezone }
      }
      supportedModels
      autoSyncSupportedModels
      autoSyncModelPattern
      manualModels
      tags
      defaultTestModel
      settings {
        extraModelPrefix
        modelMappings {
          from
          to
        }
        autoTrimedModelPrefixes
        hideOriginalModels
        hideMappedModels
        lowercaseModelId
        proxy {
          type
          url
          username
          password
          disableConnectionReuse
        }
        transformOptions {
          forceArrayInstructions
          forceArrayInputs
          replaceDeveloperRoleWithSystem
          reasoningEffortMapping { from to }
        }
        passThroughUserAgent
        passThroughBody
        retryableStatusCodes
        retryableErrorPatterns {
          pattern
          regex
        }
        modelProtocols {
          model
          apiFormats
          enabled
        }
        providerQuota {
          commandCode {
            authCookie
          }
        }
        ${CHANNEL_EGRESS_SELECTION}
      }
      orderingWeight
      errorMessage
      remark
      defaultEndpoints {
        apiFormat
        path
        baseURL
        transport
      }
      endpoints {
        apiFormat
        path
        baseURL
        transport
      }
    }
  }
`;

const UPDATE_CHANNEL_STATUS_MUTATION = `
  mutation UpdateChannelStatus($id: ID!, $status: ChannelStatus!) {
    updateChannelStatus(id: $id, status: $status) {
      id
      status
    }
  }
`;

const BULK_ARCHIVE_CHANNELS_MUTATION = `
  mutation BulkArchiveChannels($ids: [ID!]!) {
    bulkArchiveChannels(ids: $ids)
  }
`;

const BULK_DISABLE_CHANNELS_MUTATION = `
  mutation BulkDisableChannels($ids: [ID!]!) {
    bulkDisableChannels(ids: $ids)
  }
`;

const BULK_ENABLE_CHANNELS_MUTATION = `
  mutation BulkEnableChannels($ids: [ID!]!) {
    bulkEnableChannels(ids: $ids)
  }
`;

const BULK_RECOVER_CHANNELS_MUTATION = `
  mutation BulkRecoverChannels($ids: [ID!]!) {
    bulkRecoverChannels(ids: $ids)
  }
`;

const DELETE_CHANNEL_MUTATION = `
  mutation DeleteChannel($id: ID!) {
    deleteChannel(id: $id)
  }
`;

const BULK_DELETE_CHANNELS_MUTATION = `
  mutation BulkDeleteChannels($ids: [ID!]!) {
    bulkDeleteChannels(ids: $ids)
  }
`;

const SAVE_CHANNEL_ENDPOINTS_MUTATION = `
  mutation SaveChannelEndpoints($input: SaveChannelEndpointsInput!) {
    saveChannelEndpoints(input: $input) {
      id
      type
      name
      defaultEndpoints {
        apiFormat
        path
        baseURL
        transport
      }
      endpoints {
        apiFormat
        path
        baseURL
        transport
      }
    }
  }
`;

const TEST_CHANNEL_MUTATION = `
  mutation TestChannel($input: TestChannelInput!) {
    testChannel(input: $input) {
      latency
      success
      error
      message
    }
  }
`;

const TEST_CHANNEL_API_KEYS_MUTATION = `
  mutation TestChannelAPIKeys($channelID: ID!, $modelID: String) {
    testChannelAPIKeys(channelID: $channelID, modelID: $modelID) {
      channelID
      total
      successCount
      failedCount
      results {
        keyPrefix
        success
        latency
        error
        disabled
      }
    }
  }
`;

const TEST_CHANNEL_API_KEY_MUTATION = `
  mutation TestChannelAPIKey($channelID: ID!, $key: String!, $modelID: String) {
    testChannelAPIKey(channelID: $channelID, key: $key, modelID: $modelID) {
      keyPrefix
      success
      latency
      error
      disabled
    }
  }
`;

const BULK_IMPORT_CHANNELS_MUTATION = `
  mutation BulkImportChannels($input: BulkImportChannelsInput!) {
    bulkImportChannels(input: $input) {
      success
      created
      failed
      errors
      channels {
        id
        createdAt
        updatedAt
        type
        baseURL
        name
        status
          supportedModels
        autoSyncSupportedModels
        autoSyncModelPattern
        manualModels
        tags
        defaultTestModel
        defaultEndpoints {
          apiFormat
          path
          baseURL
          transport
        }
        endpoints {
          apiFormat
          path
          baseURL
          transport
        }
        settings {
          extraModelPrefix
          modelMappings {
            from
            to
          }
          autoTrimedModelPrefixes
          hideOriginalModels
          hideMappedModels
          lowercaseModelId
          transformOptions {
            forceArrayInstructions
            forceArrayInputs
            replaceDeveloperRoleWithSystem
            reasoningEffortMapping { from to }
          }
          passThroughUserAgent
          passThroughBody
          retryableStatusCodes
          retryableErrorPatterns {
            pattern
            regex
          }
          modelProtocols {
            model
            apiFormats
            enabled
          }
          providerQuota {
            commandCode {
              authCookie
            }
          }
          ${CHANNEL_EGRESS_SELECTION}
        }
      }
    }
  }
`;

// Channel API Key Management Mutations
const DISABLE_CHANNEL_API_KEY_MUTATION = `
  mutation DisableChannelAPIKey($channelID: ID!, $key: String!) {
    disableChannelAPIKey(channelID: $channelID, key: $key)
  }
`;

const ENABLE_CHANNEL_API_KEY_MUTATION = `
  mutation EnableChannelAPIKey($channelID: ID!, $key: String!) {
    enableChannelAPIKey(channelID: $channelID, key: $key)
  }
`;

const ENABLE_ALL_CHANNEL_API_KEYS_MUTATION = `
  mutation EnableAllChannelAPIKeys($channelID: ID!) {
    enableAllChannelAPIKeys(channelID: $channelID)
  }
`;

const ENABLE_SELECTED_CHANNEL_API_KEYS_MUTATION = `
  mutation EnableSelectedChannelAPIKeys($channelID: ID!, $keys: [String!]!) {
    enableSelectedChannelAPIKeys(channelID: $channelID, keys: $keys)
  }
`;

const DELETE_DISABLED_CHANNEL_API_KEYS_MUTATION = `
  mutation DeleteDisabledChannelAPIKeys($channelID: ID!, $keys: [String!]!) {
    deleteDisabledChannelAPIKeys(channelID: $channelID, keys: $keys) {
      success
      message
    }
  }
`;

const GET_CHANNEL_DISABLED_API_KEYS_QUERY = `
  query GetChannelDisabledAPIKeys($id: ID!) {
    node(id: $id) {
      ... on Channel {
        id
        disabledAPIKeys {
          key
          disabledAt
          errorCode
          reason
          expiresAt
        }
      }
    }
  }
`;

const GET_CHANNEL_MODEL_PRICES_QUERY = `
  query GetChannelModelPrices($id: ID!) {
    node(id: $id) {
    ... on Channel {
      id
      channelModelPrices {
        id
        modelID
        referenceID
        price {
          items {
            itemCode
            pricing {
              mode
              flatFee
              usagePerUnit
              usageTiered {
                tiers {
                  upTo
                  pricePerUnit
                }
              }
            }
            promptWriteCacheVariants {
              variantCode
              pricing {
                mode
                flatFee
                usagePerUnit
                usageTiered {
                  tiers {
                    upTo
                    pricePerUnit
                  }
                }
              }
            }
          }
          schedule {
            timezone
            overrides {
              name
              priority
              when {
                dailyTime {
                  start
                  end
                }
                weekdays
                dateRange {
                  start
                  end
                }
              }
              items {
                itemCode
                pricing {
                  mode
                  flatFee
                  usagePerUnit
                  usageTiered {
                    tiers {
                      upTo
                      pricePerUnit
                    }
                  }
                }
              }
            }
          }
        }
      }
    }
  }
}
`;

const SAVE_CHANNEL_MODEL_PRICES_MUTATION = `
  mutation SaveChannelModelPrices($channelId: ID!, $input: [SaveChannelModelPriceInput!]!, $expectedPrices: [ChannelModelPriceSnapshotInput!]) {
    saveChannelModelPrices(channelId: $channelId, input: $input, expectedPrices: $expectedPrices) {
      id
      modelID
      referenceID
      price {
        items {
          itemCode
          pricing {
            mode
            flatFee
            usagePerUnit
            usageTiered {
              tiers {
                upTo
                pricePerUnit
              }
            }
          }
          promptWriteCacheVariants {
            variantCode
            pricing {
              mode
              flatFee
              usagePerUnit
              usageTiered {
                tiers {
                  upTo
                  pricePerUnit
                }
              }
            }
          }
        }
      }
    }
  }
`;

const BULK_UPDATE_CHANNEL_ORDERING_MUTATION = `
  mutation BulkUpdateChannelOrdering($input: BulkUpdateChannelOrderingInput!) {
    bulkUpdateChannelOrdering(input: $input) {
      success
      updated
      channels {
        id
        createdAt
        updatedAt
        type
        baseURL
        name
        status
        supportedModels
        autoSyncSupportedModels
        manualModels
        defaultTestModel
        orderingWeight
        defaultEndpoints {
          apiFormat
          path
          baseURL
          transport
        }
        endpoints {
          apiFormat
          path
          baseURL
          transport
        }
        settings {
          extraModelPrefix
          modelMappings {
            from
            to
          }
          autoTrimedModelPrefixes
          hideOriginalModels
          hideMappedModels
          lowercaseModelId
          transformOptions {
            forceArrayInstructions
            forceArrayInputs
            replaceDeveloperRoleWithSystem
            reasoningEffortMapping { from to }
          }
          passThroughUserAgent
          passThroughBody
          retryableStatusCodes
          retryableErrorPatterns {
            pattern
            regex
          }
          modelProtocols {
            model
            apiFormats
            enabled
          }
          providerQuota {
            commandCode {
              authCookie
            }
          }
          ${CHANNEL_EGRESS_SELECTION}
        }
      }
    }
  }
`;

const ALL_CHANNEL_SUMMARYS_QUERY = `
  query GetAllChannelSummarys($includeArchived: Boolean) {
    allChannelSummarys(includeArchived: $includeArchived) {
      id
      name
      type
      status
      baseURL
      orderingWeight
      tags
      settings { modelMappings { from to } }
      endpoints {
        apiFormat
        path
        baseURL
        transport
      }
      allModelEntries {
        requestModel
        actualModel
        source
      }
    }
  }
`;

const CHANNEL_CALL_NAMES_QUERY = `
  query GetChannelCallNames {
    allChannelSummarys(includeArchived: true) {
      id
      status
      settings { modelMappings { from } }
    }
  }
`;

const CHANNEL_FILTER_OPTIONS_QUERY = `
  query GetChannelFilterOptions($includeArchived: Boolean) {
    allChannelSummarys(includeArchived: $includeArchived) { id name status }
  }
`;

const callNameRowsSchema = z.array(channelCallNameSourceSchema);
const filterOptionRowsSchema = z.array(channelSummarySchema.pick({ id: true, name: true, status: true }));

const FETCH_MODELS_QUERY = `
  query FetchModels($input: FetchModelsInput!) {
    fetchModels(input: $input) {
      models {
        id
      }
      error
    }
  }
`;

const CHANNEL_TYPES_QUERY = `
  query CountChannelsByType($input: CountChannelsByTypeInput!) {
    countChannelsByType(input: $input) {
      type
      count
    }
  }
`;

const ALL_CHANNEL_TAGS_QUERY = `
  query AllChannelTags {
    allChannelTags
  }
`;

export type ChannelListColumnVisibility = Record<string, boolean>;

export const DEFAULT_CHANNEL_COLUMN_VISIBILITY: ChannelListColumnVisibility = {
  tags: false,
  proxy: true,
  behavior: true,
};

const CHANNEL_QUERY_FULL_NODE_SELECTION = `
          id
          createdAt
          updatedAt
          type
          baseURL
          nativeTurnRecoveryAvailable
          name
          status
          policies {
            stream
            apiKeyAutoDisableRules { statusCodes keywordPatterns times action disableDurationMinutes disableUntilCron disableUntilTimezone }
          }
          credentials {
            apiKey
            apiKeys
            gcp {
              region
              projectID
              jsonData
            }
          }
          supportedModels
          autoSyncSupportedModels
          autoSyncModelPattern
          manualModels
          tags
          defaultTestModel
          settings {
            extraModelPrefix
            modelMappings {
              from
              to
            }
            autoTrimedModelPrefixes
            hideOriginalModels
            hideMappedModels
            lowercaseModelId
            axoExcludedRoutingGroups
            bodyOverrideOperations {
              op
              path
              from
              to
              value
              condition
              match {
                path
                eq
              }
              index
              splat
            }
            headerOverrideOperations {
              op
              path
              from
              to
              value
              condition
              match {
                path
                eq
              }
              index
              splat
            }
            proxy {
              type
              url
              username
              password
              disableConnectionReuse
            }
            transformOptions {
              forceArrayInstructions
              forceArrayInputs
              replaceDeveloperRoleWithSystem
              reasoningEffortMapping { from to }
            }
            passThroughUserAgent
            passThroughBody
            rateLimit {
              rpm
              tpm
              maxConcurrent
              queueSize
              queueTimeoutMs
            }
            retryableStatusCodes
            retryableErrorPatterns {
              pattern
              regex
            }
            modelProtocols {
              model
              apiFormats
              enabled
            }
            providerQuota {
              commandCode {
                authCookie
              }
            }
            ${CHANNEL_EGRESS_SELECTION}
          }
          orderingWeight
          errorMessage
          remark
          defaultEndpoints {
            apiFormat
            path
            baseURL
            transport
          }
          endpoints {
            apiFormat
            path
            baseURL
            transport
          }
          disabledAPIKeys {
            key
            disabledAt
            errorCode
            reason
            expiresAt
          }
          liveLimiterStats {
            inFlight
            waiting
            capacity
            queueSize
          }
          providerQuotaStatus {
            status
            nextResetAt
            ready
            quotaData
            providerType
          }
`;

const CHANNEL_QUERY_LIST_NODE_BASE_SELECTION = `
          id
          createdAt
          updatedAt
          type
          baseURL
          name
          status
          defaultTestModel
          errorMessage
          disabledAPIKeys {
            key
            disabledAt
            errorCode
            reason
            expiresAt
          }
`;

const CHANNEL_QUERY_SUPPORTED_MODELS_SELECTION = `
          supportedModels
`;

const CHANNEL_QUERY_TAGS_SELECTION = `
          tags
`;

const CHANNEL_QUERY_BEHAVIOR_SELECTION = `
          nativeTurnRecoveryAvailable
          settings {
            axoEgress {
              config {
                persona
                profileID
                gate
                auth
                instructions
                isolation
                ompHistoryCompatibility
                ompToolNameRewrite
                geminiToolCallCompatibility
                nativeTurnRecovery
                headerTemplateID
              }
            }
            headerOverrideOperations { op }
            bodyOverrideOperations { op }
          }
`;

const CHANNEL_QUERY_ORDERING_WEIGHT_SELECTION = `
          orderingWeight
`;

const CHANNEL_QUERY_HEALTH_SELECTION = `
          liveLimiterStats {
            inFlight
            waiting
            capacity
            queueSize
          }
`;

const CHANNEL_QUERY_QUOTA_SELECTION = `
          providerQuotaStatus {
            status
            nextResetAt
            ready
            quotaData
            providerType
          }
`;

function isChannelColumnVisible(columnVisibility: ChannelListColumnVisibility | undefined, columnID: string): boolean {
  return columnVisibility?.[columnID] !== false;
}

export function buildQueryChannelsQuery(
  columnVisibility?: ChannelListColumnVisibility,
  options?: { full?: boolean }
): string {
  const nodeSelection = options?.full
    ? CHANNEL_QUERY_FULL_NODE_SELECTION
    : [
        CHANNEL_QUERY_LIST_NODE_BASE_SELECTION,
        isChannelColumnVisible(columnVisibility, 'supportedModels') ? CHANNEL_QUERY_SUPPORTED_MODELS_SELECTION : '',
        isChannelColumnVisible(columnVisibility, 'tags') ? CHANNEL_QUERY_TAGS_SELECTION : '',
        isChannelColumnVisible(columnVisibility, 'orderingWeight') ? CHANNEL_QUERY_ORDERING_WEIGHT_SELECTION : '',
        isChannelColumnVisible(columnVisibility, 'health') ? CHANNEL_QUERY_HEALTH_SELECTION : '',
        isChannelColumnVisible(columnVisibility, 'quota') ? CHANNEL_QUERY_QUOTA_SELECTION : '',
        isChannelColumnVisible(columnVisibility, 'behavior') ? CHANNEL_QUERY_BEHAVIOR_SELECTION : '',
      ].join('');

  return `
  query QueryChannels($input: QueryChannelInput!) {
    queryChannels(input: $input) {
      edges {
        node {
${nodeSelection}
        }
        cursor
      }
      pageInfo {
        hasNextPage
        hasPreviousPage
        startCursor
        endCursor
      }
      totalCount
    }
  }
`;
}

// Retain a full-field document for callers that do not have column state yet.
const QUERY_CHANNELS_QUERY = buildQueryChannelsQuery(undefined, { full: true });

export function useChannelModelPrices(channelId: string, projectId?: string | null) {
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();

  return useQuery({
    queryKey: ['channelModelPrices', projectId, channelId],
    queryFn: async ({ signal }) => {
      try {
        const data = await graphqlRequest<{ node: { id: string; channelModelPrices: ChannelModelPrice[] } | null }>(
          GET_CHANNEL_MODEL_PRICES_QUERY,
          { id: channelId },
          projectId ? { 'X-Project-ID': projectId } : undefined,
          { signal }
        );
        if (!data.node || data.node.id !== channelId) throw new Error(t('price.loadUnavailable'));
        return data.node.channelModelPrices.map((p) => channelModelPriceSchema.parse(p));
      } catch (error) {
        if (!(error instanceof DOMException && error.name === 'AbortError')) handleError(error, t('common.errors.internalServerError'));
        throw error;
      }
    },
    enabled: !!channelId,
    staleTime: 0,
    refetchOnMount: 'always',
  });
}

export function useSaveChannelModelPrices() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async ({ channelId, projectId, input, expectedPrices }: {
      channelId: string;
      projectId?: string | null;
      input: SaveChannelModelPriceInput[];
      expectedPrices: ChannelModelPriceSnapshot[];
    }) => {
      try {
        const data = await graphqlRequest<{ saveChannelModelPrices: ChannelModelPrice[] }>(SAVE_CHANNEL_MODEL_PRICES_MUTATION, {
          channelId,
          input,
          expectedPrices,
        }, projectId ? { 'X-Project-ID': projectId } : undefined);
        return data.saveChannelModelPrices.map((p) => channelModelPriceSchema.parse(p));
      } catch (error) {
        if (error instanceof Error && error.message.includes('CHANNEL_MODEL_PRICES_STALE')) {
          toast.error(t('price.stale'));
        } else handleError(error, { context: 'Save Channel Model Prices' });
        throw error;
      }
    },
    onSuccess: (_, variables) => {
      queryClient.invalidateQueries({ queryKey: ['channelModelPrices', variables.projectId, variables.channelId] });
      toast.success(t('channels.messages.savePricesSuccess'));
    },
  });
}

// Use this hook to query channels with pagination and filtering
export type ChannelOrderField = 'CREATED_AT' | 'UPDATED_AT' | 'ORDERING_WEIGHT' | 'NAME' | 'STATUS' | 'TYPE';

export interface ChannelOrder {
  field: ChannelOrderField;
  direction: 'ASC' | 'DESC';
}

export function useQueryChannels(
  variables?: {
    first?: number;
    after?: string;
    before?: string;
    last?: number;
    where?: Record<string, unknown>;
    orderBy?: ChannelOrder;
    secondaryOrderBy?: ChannelOrder;
    hasTag?: string;
    model?: string;
    columnVisibility?: ChannelListColumnVisibility;
  },
  options?: {
    disableAutoFetch?: boolean;
  }
) {
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();
  const { columnVisibility, ...queryInput } = variables ?? {};
  // Rendering-only toggles (and equivalent visibility maps) request the same snapshot.
  const query = useMemo(() => buildQueryChannelsQuery(columnVisibility), [columnVisibility]);

  const result = useQuery({
    enabled: !options?.disableAutoFetch,
    queryKey: ['channels', 'list', queryInput, query],
    queryFn: async ({ signal }) => {
      const data = await graphqlRequest<{ queryChannels: ChannelConnection }>(query, { input: queryInput }, undefined, { signal });
      return channelConnectionSchema.parse(data?.queryChannels);
    },
    // Keep the list, including live limiter and quota snapshots, on its original foreground cadence.
    refetchInterval: 5000,
    refetchIntervalInBackground: false,
    // Keep showing the previous data while a refetch is in-flight or fails,
    // so the component never renders with data = undefined and crashes.
    placeholderData: keepPreviousData,
  });

  useEffect(() => {
    if (shouldNotifyChannelQueryError(result.error, result.data !== undefined, result.isPlaceholderData)) {
      handleError(result.error, t('common.errors.internalServerError'));
    }
  }, [handleError, result.data, result.error, result.isPlaceholderData, t]);

  return result;
}

export function useChannelDetails(channelID?: string, options?: { enabled?: boolean }) {
  return useQuery({
    queryKey: ['channel', channelID],
    queryFn: () => fetchLatestChannel(channelID as string),
    enabled: Boolean(channelID) && (options?.enabled ?? true),
    staleTime: 0,
  });
}

export function useAllChannelNames(options?: { enabled?: boolean }) {
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();

  return useQuery({
    enabled: options?.enabled ?? true,
    queryKey: ['channels', 'names'],
    queryFn: async () => {
      try {
        const names: string[] = [];
        let after: string | undefined;

        for (;;) {
          const data = await graphqlRequest<{ queryChannels: unknown }>(QUERY_CHANNEL_NAMES_QUERY, {
            input: {
              first: 200,
              after,
              where: {
                statusIn: ['enabled', 'disabled', 'archived'],
              },
            },
          });

          const parsed = channelNamesConnectionSchema.parse(data?.queryChannels);
          names.push(...parsed.edges.map((e) => e.node.name));

          if (!parsed.pageInfo.hasNextPage || !parsed.pageInfo.endCursor) {
            break;
          }

          after = parsed.pageInfo.endCursor;
        }

        return names;
      } catch (error) {
        handleError(error, t('common.errors.internalServerError'));
        throw error;
      }
    },
    staleTime: 5 * 60 * 1000, // 5 minutes
  });
}

// Mutation hooks
export function useCreateChannel() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    networkMode: 'always',
    retry: false,
    mutationFn: async (input: CreateChannelInput) => {
      const data = await graphqlRequest<{ createChannel: Channel }>(CREATE_CHANNEL_MUTATION, { input });
      return channelSchema.parse(data.createChannel);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      void queryClient.invalidateQueries({ queryKey: ['provider-quotas'] });
      queryClient.invalidateQueries({ queryKey: ['axo', 'egress', 'state'] });
      queryClient.invalidateQueries({ queryKey: channelExitOptionsKey });
      toast.success(t('channels.messages.createSuccess'));
    },
    onError: (error) => {
      handleError(error, { context: t('channels.dialogs.create.title') });
    },
  });
}

export function useDuplicateChannel() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    networkMode: 'always',
    retry: false,
    mutationFn: async ({ sourceID, input }: { sourceID: string; input: CreateChannelInput }) => {
      const data = await graphqlRequest<{ duplicateChannel: Channel }>(DUPLICATE_CHANNEL_MUTATION, { sourceID, input });
      return channelSchema.parse(data.duplicateChannel);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      void queryClient.invalidateQueries({ queryKey: ['provider-quotas'] });
      queryClient.invalidateQueries({ queryKey: ['axo', 'egress', 'state'] });
      queryClient.invalidateQueries({ queryKey: channelExitOptionsKey });
      toast.success(t('common.success.duplicated'));
    },
    onError: (error) => {
      handleError(error, { context: t('common.actions.duplicate') });
    },
  });
}

export interface BulkCreateChannelsInput {
  type: string;
  name: string;
  baseURL?: string;
  tags?: string[];
  apiKeys: string[];
  supportedModels: string[];
  autoSyncSupportedModels?: boolean;
  defaultTestModel: string;
  settings?: ChannelSettings;
  policies?: ChannelPolicies;
  orderingWeight?: number;
  remark?: string;
}

export function useBulkCreateChannels() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async (input: BulkCreateChannelsInput) => {
      try {
        const data = await graphqlRequest<{ bulkCreateChannels: Channel[] }>(BULK_CREATE_CHANNELS_MUTATION, { input });
        return data.bulkCreateChannels.map((ch) => channelSchema.parse(ch));
      } catch (error) {
        handleError(error, { context: 'Batch Create Channels' });
        throw error;
      }
    },
    onSuccess: (channels) => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      void queryClient.invalidateQueries({ queryKey: ['provider-quotas'] });
      queryClient.invalidateQueries({ queryKey: ['axo', 'egress', 'state'] });
      toast.success(t('channels.messages.batchCreateSuccess', { count: channels.length }));
    },
  });
}

async function updateChannelRequest(id: string, input: UpdateChannelInput): Promise<Channel> {
  const data = await graphqlRequest<{ updateChannel: Channel }>(UPDATE_CHANNEL_MUTATION, { id, input });
  return channelSchema.parse(data.updateChannel);
}

async function fetchLatestChannel(channelID: string): Promise<Channel> {
  const data = await graphqlRequest<{ queryChannels: ChannelConnection }>(QUERY_CHANNELS_QUERY, {
    input: {
      first: 1,
      where: { id: channelID },
    },
  });
  const channels = channelConnectionSchema.parse(data.queryChannels);
  const channel = channels.edges[0]?.node;
  if (!channel) {
    throw new Error(`Channel ${channelID} was not found`);
  }
  return channel;
}

const channelSettingsUpdateQueues = new Map<string, Promise<void>>();

function enqueueChannelSettingsUpdate<T>(channelID: string, operation: () => Promise<T>): Promise<T> {
  const previous = channelSettingsUpdateQueues.get(channelID) ?? Promise.resolve();
  let release: () => void = () => {};
  const completion = new Promise<void>((resolve) => {
    release = resolve;
  });
  channelSettingsUpdateQueues.set(channelID, completion);

  const queued = previous.then(operation);
  return queued.finally(() => {
    release();
    if (channelSettingsUpdateQueues.get(channelID) === completion) {
      channelSettingsUpdateQueues.delete(channelID);
    }
  });
}

export function useUpdateChannel() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async ({ id, input }: { id: string; input: UpdateChannelInput }) => {
      return updateChannelRequest(id, input);
    },
    onSuccess: (data) => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      void queryClient.invalidateQueries({ queryKey: ['provider-quotas'] });
      queryClient.invalidateQueries({ queryKey: ['channel', data.id] });
      toast.success(t('channels.messages.updateSuccess'));
    },
    onError: (error) => {
      handleError(error, { context: t('channels.dialogs.edit.title') });
    },
  });
}

export interface UpdateChannelSettingsMutationInput {
  id: string;
  patch: Partial<ChannelSettings> | ((latest: Channel) => Partial<ChannelSettings> | undefined);
  input?: Omit<UpdateChannelInput, 'settings'>;
  egress?: { before?: ChannelEgressSettings | null; input: ChannelEgressInput };
  templateHeaderOperations?: OverrideOperation[];
}

/**
 * Updates one settings patch against the latest server snapshot. Mutations for
 * the same channel are serialized so a stale dialog cannot overwrite a patch
 * that was committed immediately before it.
 */
export function useUpdateChannelSettings() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();
  const auth = useAuthStore((state) => state.auth);

  return useMutation({
    networkMode: 'always',
    retry: false,
    mutationFn: ({ id, patch, input, egress, templateHeaderOperations }: UpdateChannelSettingsMutationInput) =>
      enqueueChannelSettingsUpdate(id, async () => {
        const ensureSession = () => {
          const current = useAuthStore.getState().auth;
          if (!auth.accessToken || current.accessToken !== auth.accessToken || getTokenFromStorage() !== auth.accessToken || current.user?.id !== auth.user?.id) {
            throw new Error(t('common.errors.sessionExpiredSignIn'));
          }
        };
        ensureSession();
        const latest = await fetchLatestChannel(id);
        ensureSession();
        const latestPatch = typeof patch === 'function' ? patch(latest) : patch;
        // Don't round-trip the entire settings object for a name-only/no-op edit.
        // GraphQL exposes effective operations, not the raw legacy JSON behind them.
        if (!latestPatch && !egress && templateHeaderOperations === undefined) {
          return updateChannelRequest(id, input ?? {});
        }
        if (egress && !sameEgressSnapshot(egress.before, latest.settings?.axoEgress)) {
          throw new Error(t('channels.dialogs.egress.conflict'));
        }
        const settings = mergeChannelSettingsForUpdate(latest.settings, {
          ...latestPatch,
          ...(egress ? { axoEgress: egress.input } : {}),
          ...(templateHeaderOperations === undefined ? {} : {
            headerOverrideOperations: mergeOverrideHeaders(latest.settings?.headerOverrideOperations ?? [], templateHeaderOperations),
          }),
        });
        // Bindings are live account assignments, not part of an unrelated settings patch.
        if (!egress && !Object.hasOwn(latestPatch ?? {}, 'axoEgress')) delete settings.axoEgress;
        return updateChannelRequest(id, { ...input, settings });
      }),
    onSuccess: (data) => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      queryClient.invalidateQueries({ queryKey: ['channel', data.id] });
      queryClient.invalidateQueries({ queryKey: ['provider-quotas'] });
      queryClient.invalidateQueries({ queryKey: ['axo', 'egress', 'state'] });
      queryClient.invalidateQueries({ queryKey: channelExitOptionsKey });
    },
    onError: (error) => {
      handleError(error, { context: t('channels.dialogs.edit.title') });
    },
  });
}

export interface SaveChannelEndpointsInput {
  channelID: string;
  endpoints: Array<{ apiFormat: string; path?: string; baseURL?: string; transport?: string }>;
}

export function useSaveChannelEndpoints() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async (input: SaveChannelEndpointsInput) => {
      const data = await graphqlRequest<{ saveChannelEndpoints: Channel }>(SAVE_CHANNEL_ENDPOINTS_MUTATION, { input });
      return channelEndpointsResponseSchema.parse(data.saveChannelEndpoints);
    },
    onSuccess: (_data, variables) => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      queryClient.invalidateQueries({ queryKey: ['channel', variables.channelID] });
      toast.success(t('channels.messages.updateSuccess'));
    },
    onError: (error) => {
      handleError(error, { context: t('channels.dialogs.edit.title') });
    },
  });
}

export function useClearChannelErrorMessage() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async ({ id }: { id: string }) => {
      try {
        const data = await graphqlRequest<{ updateChannel: Channel }>(UPDATE_CHANNEL_MUTATION, {
          id,
          input: { clearErrorMessage: true },
        });
        return channelSchema.parse(data.updateChannel);
      } catch (error) {
        handleError(error, { context: 'Clear Channel Error' });
        throw error;
      }
    },
    onSuccess: (data) => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      queryClient.invalidateQueries({ queryKey: ['channel', data.id] });
      queryClient.invalidateQueries({ queryKey: ['errorChannelsCount'] });
      toast.success(t('channels.messages.errorResolvedSuccess'));
    },
  });
}

export function useUpdateChannelStatus(id: string) {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();
  const { channelPermissions: { canWrite } } = usePermissions();
  const filter = { mutationKey: ['updateChannelStatus', id], exact: true };
  const isPending = useIsMutating(filter) > 0;

  const { mutate } = useMutation({
    mutationKey: filter.mutationKey,
    retry: false,
    networkMode: 'always', // Never queue an admin click to replay on reconnect.
    mutationFn: async (status: Channel['status']) => {
      const data = await graphqlRequest<{ updateChannelStatus: Pick<Channel, 'id' | 'status'> }>(UPDATE_CHANNEL_STATUS_MUTATION, { id, status });
      if (data?.updateChannelStatus?.id !== id || data.updateChannelStatus.status !== status) {
        throw new Error(t('channels.messages.statusUpdateUnconfirmed'));
      }
      return data.updateChannelStatus;
    },
    onError: (error) => {
      if (error instanceof GraphQLRequestError) {
        if (error.isAuthError) return; // The transport already reports session expiry and redirects.
        if (error.status === 403 && error.message === 'Forbidden') {
          toast.error(t('common.errors.forbidden'));
          return;
        }
      }
      handleError(error); // Preserve the server's specific denial or runtime validation reason.
    },
    onSuccess: ({ status }) => {
      // A poll started before this acknowledgement must not put the old status back.
      void queryClient.cancelQueries({ queryKey: ['channels', 'list'] });
      void queryClient.cancelQueries({ queryKey: ['channel', id] });
      queryClient.setQueriesData<ChannelConnection>({ queryKey: ['channels', 'list'] }, (data) => {
        if (!data?.edges.some(({ node }) => node.id === id)) return data;
        return { ...data, edges: data.edges.map((edge) => edge.node.id === id ? { ...edge, node: { ...edge.node, status } } : edge) };
      });
      queryClient.setQueryData<Channel>(['channel', id], (data) => data && ({ ...data, status }));
      void queryClient.invalidateQueries({ queryKey: ['provider-quotas'] });
      void queryClient.invalidateQueries({ queryKey: ['channel', id] });
      void queryClient.invalidateQueries({ queryKey: ['axo', 'egress', 'state'] });
      toast.success(status === 'archived' ? t('channels.messages.archiveSuccess') :
        t('channels.messages.statusUpdateSuccess', { status: t(`channels.status.${status}`) }));
      void queryClient.invalidateQueries({ queryKey: ['channels'] });
    },
  });

  return {
    canWrite, isPending,
    updateStatus(status: Channel['status'], onSuccess?: () => void) {
      // Unlike a rendered isPending prop, the cache also sees a click earlier in this event turn or before a remount.
      if (canWrite && !queryClient.isMutating(filter)) mutate(status, { onSuccess });
    },
  };
}

export function useBulkArchiveChannels() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async (ids: string[]) => {
      try {
        const data = await graphqlRequest<{ bulkArchiveChannels: boolean }>(BULK_ARCHIVE_CHANNELS_MUTATION, { ids });
        return data.bulkArchiveChannels;
      } catch (error) {
        handleError(error, { context: 'Bulk Archive Channels' });
        throw error;
      }
    },
    onSuccess: (_data, variables) => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      queryClient.invalidateQueries({ queryKey: ['provider-quotas'] });
      queryClient.invalidateQueries({ queryKey: ['axo', 'egress', 'state'] });
      toast.success(t('channels.messages.bulkArchiveSuccess', { count: variables.length }));
    },
  });
}

export function useBulkDisableChannels() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async (ids: string[]) => {
      try {
        const data = await graphqlRequest<{ bulkDisableChannels: boolean }>(BULK_DISABLE_CHANNELS_MUTATION, { ids });
        return data.bulkDisableChannels;
      } catch (error) {
        handleError(error, { context: 'Bulk Disable Channels' });
        throw error;
      }
    },
    onSuccess: (_data, variables) => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      queryClient.invalidateQueries({ queryKey: ['provider-quotas'] });
      queryClient.invalidateQueries({ queryKey: ['axo', 'egress', 'state'] });
      toast.success(t('channels.messages.bulkDisableSuccess', { count: variables.length }));
    },
  });
}

export function useBulkEnableChannels() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async (ids: string[]) => {
      try {
        const data = await graphqlRequest<{ bulkEnableChannels: boolean }>(BULK_ENABLE_CHANNELS_MUTATION, { ids });
        return data.bulkEnableChannels;
      } catch (error) {
        handleError(error, { context: 'Bulk Enable Channels' });
        throw error;
      }
    },
    onSuccess: (_data, variables) => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      queryClient.invalidateQueries({ queryKey: ['provider-quotas'] });
      queryClient.invalidateQueries({ queryKey: ['axo', 'egress', 'state'] });
      toast.success(t('channels.messages.bulkEnableSuccess', { count: variables.length }));
    },
  });
}

export function useBulkRecoverChannels() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async (ids: string[]) => {
      try {
        const data = await graphqlRequest<{ bulkRecoverChannels: boolean }>(BULK_RECOVER_CHANNELS_MUTATION, { ids });
        return data.bulkRecoverChannels;
      } catch (error) {
        handleError(error, { context: 'Bulk Recover Channels' });
        throw error;
      }
    },
    onSuccess: (_data, variables) => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      queryClient.invalidateQueries({ queryKey: ['errorChannelsCount'] });
      toast.success(t('channels.messages.bulkRecoverSuccess', { count: variables.length }));
    },
  });
}

export function useDeleteChannel() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async (id: string) => {
      try {
        const data = await graphqlRequest<{ deleteChannel: boolean }>(DELETE_CHANNEL_MUTATION, { id });
        return data.deleteChannel;
      } catch (error) {
        handleError(error, { context: 'Delete Channel' });
        throw error;
      }
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      queryClient.invalidateQueries({ queryKey: channelExitOptionsKey });
      queryClient.invalidateQueries({ queryKey: ['axo', 'egress', 'state'] });
      toast.success(t('channels.messages.deleteSuccess'));
    },
  });
}

export function useBulkDeleteChannels() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async (ids: string[]) => {
      try {
        const data = await graphqlRequest<{ bulkDeleteChannels: boolean }>(BULK_DELETE_CHANNELS_MUTATION, { ids });
        return data.bulkDeleteChannels;
      } catch (error) {
        handleError(error, { context: 'Bulk Delete Channels' });
        throw error;
      }
    },
    onSuccess: (_data, variables) => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      queryClient.invalidateQueries({ queryKey: channelExitOptionsKey });
      queryClient.invalidateQueries({ queryKey: ['axo', 'egress', 'state'] });
      toast.success(t('channels.messages.bulkDeleteSuccess', { count: variables.length }));
    },
  });
}

type TestChannelReply = {
  latency: number;
  success: boolean;
  message?: string | null;
  error?: string | null;
  notApplicable?: true;
};

export function useTestChannel(options?: { silent?: boolean }) {
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();
  const queryClient = useQueryClient();
  const selectedProjectId = useSelectedProjectId();
  const silent = options?.silent ?? false;

  return useMutation({
    mutationFn: async ({
      channelID,
      modelID,
      proxy,
    }: {
      channelID: string;
      modelID?: string;
      proxy?: ProxyConfig;
    }): Promise<TestChannelReply> => {
      try {
        const data = await graphqlRequest<{ testChannel: Omit<TestChannelReply, 'notApplicable'> }>(
          TEST_CHANNEL_MUTATION,
          { input: { channelID, modelID, proxy } },
          selectedProjectId ? { 'X-Project-ID': selectedProjectId } : undefined
        );
        const result = data.testChannel;
        const notice = !result.success ? probeNoticeReason(result.error) : null;
        if (notice !== null) return { ...result, notApplicable: true, error: notice };
        return result;
      } catch (error) {
        if (!silent) {
          handleError(error, { context: 'Test Channel' });
        }
        throw error;
      }
    },
    onSuccess: (data) => {
      if (silent) {
        return;
      }

      if (data.success) {
        toast.success(t('channels.messages.testSuccess', { latency: data.latency.toFixed(2) }));
      } else if (data.notApplicable) {
        toast.info(t('channels.dialogs.test.notApplicable'), { description: data.error || undefined });
      } else {
        // Handle case where GraphQL request succeeds but test fails
        const errorMsg = data.error || t('common.errors.internalServerError');
        toast.error(errorMsg);
      }
    },
    onSettled: () => {
      queryClient.invalidateQueries({ queryKey: ['requests'] });
    },
  });
}

export function useTestChannelAPIKeys(options?: { silent?: boolean }) {
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();
  const queryClient = useQueryClient();
  const selectedProjectId = useSelectedProjectId();
  const silent = options?.silent ?? false;

  return useMutation({
    mutationFn: async ({ channelID, modelID }: { channelID: string; modelID?: string }) => {
      try {
        const data = await graphqlRequest<{ testChannelAPIKeys: z.input<typeof testChannelAPIKeysPayloadSchema> }>(
          TEST_CHANNEL_API_KEYS_MUTATION,
          {
            channelID,
            modelID,
          },
          selectedProjectId ? { 'X-Project-ID': selectedProjectId } : undefined
        );
        return testChannelAPIKeysPayloadSchema.parse(data.testChannelAPIKeys);
      } catch (error) {
        if (!silent) {
          handleError(error, { context: 'Test Channel API Keys' });
        }
        throw error;
      }
    },
    onSuccess: (data) => {
      if (silent) {
        return;
      }

      const summary = data.notApplicableCount > 0
        ? t('channels.dialogs.testAPIKeys.resultSummary', {
          success: data.successCount, failed: data.failedCount, notApplicable: data.notApplicableCount, total: data.total,
        })
        : t('channels.dialogs.testAPIKeys.successSummary', { success: data.successCount, total: data.total });
      if (data.failedCount > 0) {
        toast.error(summary);
      } else if (data.notApplicableCount > 0) {
        toast.info(summary);
      } else {
        toast.success(summary);
      }
    },
    onSettled: () => {
      queryClient.invalidateQueries({ queryKey: ['requests'] });
    },
  });
}

export function useTestChannelAPIKey() {
  const queryClient = useQueryClient();
  const selectedProjectId = useSelectedProjectId();

  return useMutation({
    mutationFn: async ({ channelID, key, modelID }: { channelID: string; key: string; modelID?: string }) => {
      const data = await graphqlRequest<{ testChannelAPIKey: z.input<typeof testAPIKeyResultSchema> }>(
        TEST_CHANNEL_API_KEY_MUTATION,
        {
          channelID,
          key,
          modelID,
        },
        selectedProjectId ? { 'X-Project-ID': selectedProjectId } : undefined
      );
      return testAPIKeyResultSchema.parse(data.testChannelAPIKey);
    },
    onSettled: () => {
      queryClient.invalidateQueries({ queryKey: ['requests'] });
    },
  });
}

export function useBulkImportChannels() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async (input: BulkImportChannelsInput) => {
      try {
        const data = await graphqlRequest<{ bulkImportChannels: BulkImportChannelsResult }>(BULK_IMPORT_CHANNELS_MUTATION, { input });
        return bulkImportChannelsResultSchema.parse(data.bulkImportChannels);
      } catch (error) {
        handleError(error, { context: 'Bulk Import Channels' });
        throw error;
      }
    },
    onSuccess: (data) => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      void queryClient.invalidateQueries({ queryKey: ['provider-quotas'] });

      if (data.created) queryClient.invalidateQueries({ queryKey: ['axo', 'egress', 'state'] });
      if (data.success) {
        toast.success(
          t('channels.messages.bulkImportSuccess', {
            created: data.created,
          })
        );
      } else {
        toast.error(
          t('channels.messages.bulkImportPartialError', {
            created: data.created,
            failed: data.failed,
          })
        );
      }
    },
  });
}

// Keep narrow projections out of the full-summary cache. All are invalidated by ['channels'].
export function useChannelCallNameSources(enabled: boolean) {
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();
  return useQuery({
    queryKey: ['channels', 'callNameSources'],
    enabled,
    queryFn: async () => {
      try {
        const data = await graphqlRequest<{ allChannelSummarys: unknown }>(CHANNEL_CALL_NAMES_QUERY);
        return callNameRowsSchema.parse(data.allChannelSummarys);
      } catch (error) {
        handleError(error, t('common.errors.internalServerError'));
        throw error;
      }
    },
  });
}

export function useChannelFilterOptions(projectId?: string | null, options?: { enabled?: boolean; includeArchived?: boolean }) {
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();
  const { enabled = true, includeArchived } = options ?? {};
  return useQuery({
    queryKey: ['channels', 'filterOptions', projectId, includeArchived],
    enabled,
    queryFn: async () => {
      try {
        const headers = projectId ? { 'X-Project-ID': projectId } : undefined;
        const data = await graphqlRequest<{ allChannelSummarys: unknown }>(CHANNEL_FILTER_OPTIONS_QUERY, { includeArchived }, headers);
        const nodes = filterOptionRowsSchema.parse(data.allChannelSummarys);
        return { edges: nodes.map((node) => ({ node })), totalCount: nodes.length };
      } catch (error) {
        handleError(error, t('common.errors.internalServerError'));
        throw error;
      }
    },
  });
}

export function useAllChannelSummarys(projectId?: string | null, options?: { enabled?: boolean; includeArchived?: boolean }) {
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();

  return useQuery({
    queryKey: ['channels', 'summaries', projectId, options?.includeArchived],
    queryFn: async () => {
      try {
        const headers = projectId ? { 'X-Project-ID': projectId } : undefined;
        const data = await graphqlRequest<{ allChannelSummarys: ChannelSummaryConnection['edges'][number]['node'][] }>(
          ALL_CHANNEL_SUMMARYS_QUERY,
          { includeArchived: options?.includeArchived },
          headers
        );
        return channelSummaryConnectionSchema.parse({
          edges: (data?.allChannelSummarys || []).map((node) => ({ node })),
          totalCount: data?.allChannelSummarys?.length || 0,
        });
      } catch (error) {
        handleError(error, t('common.errors.internalServerError'));
        throw error;
      }
    },
    enabled: options?.enabled !== false,
  });
}

export function useBulkUpdateChannelOrdering() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async (input: BulkUpdateChannelOrderingInput) => {
      try {
        const data = await graphqlRequest<{ bulkUpdateChannelOrdering: BulkUpdateChannelOrderingResult }>(
          BULK_UPDATE_CHANNEL_ORDERING_MUTATION,
          { input }
        );
        return bulkUpdateChannelOrderingResultSchema.parse(data.bulkUpdateChannelOrdering);
      } catch (error) {
        handleError(error, { context: 'Update Channel Ordering' });
        throw error;
      }
    },
    onSuccess: (data) => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      toast.success(
        t('channels.messages.orderingUpdateSuccess', {
          updated: data.updated,
        })
      );
    },
  });
}

const SYNC_CHANNEL_MODELS_MUTATION = `
  mutation SyncChannelModels($channelID: ID!, $pattern: String) {
    syncChannelModels(channelID: $channelID, pattern: $pattern) {
      channelID
      supportedModels
    }
  }
`;

const syncChannelModelsPayloadSchema = z.object({
  channelID: z.string(),
  supportedModels: z.array(z.string()),
});

export function useSyncChannelModels() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    networkMode: 'always', // Never replay a directory operation after reconnect or a protection change.
    retry: false,
    mutationFn: async (input: { channelID: string; pattern?: string }) => {
      try {
        const data = await graphqlRequest<{ syncChannelModels: unknown }>(SYNC_CHANNEL_MODELS_MUTATION, input);
        return syncChannelModelsPayloadSchema.parse(data.syncChannelModels);
      } catch (error) {
        handleError(error, { context: 'Sync Channel Models' });
        throw error;
      }
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      toast.success(t('channels.messages.syncModelsSuccess'));
    },
  });
}

export function useFetchModels() {
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    networkMode: 'always',
    retry: false,
    mutationFn: async (input: { channelType: string; baseURL: string; apiKey?: string; channelID?: string }) => {
      try {
        const data = await graphqlRequest<{
          fetchModels: {
            models: Array<{ id: string }>;
            error?: string | null;
          };
        }>(FETCH_MODELS_QUERY, { input });
        return data.fetchModels;
      } catch (error) {
        handleError(error, { context: 'Fetch Models' });
        throw error;
      }
    },
    onSuccess: (data) => {
      if (data.error) {
        toast.error(t('common.errors.internalServerError'));
      } else {
        const count = data.models.length;
        if (count > 100) {
          toast.success(t('channels.messages.fetchModelsSuccessLarge', { count }));
        } else {
          toast.success(t('channels.messages.fetchModelsSuccess', { count }));
        }
      }
    },
  });
}

export interface ChannelTypeCount {
  type: string;
  count: number;
}

export function useChannelTypes(statusIn?: string[], options?: { enabled?: boolean }) {
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();

  return useQuery({
    queryKey: ['channelTypes', statusIn],
    enabled: options?.enabled,
    queryFn: async () => {
      try {
        const input: { statusIn?: string[] } = {};
        if (statusIn && statusIn.length > 0) {
          input.statusIn = statusIn;
        }
        const data = await graphqlRequest<{ countChannelsByType: ChannelTypeCount[] }>(CHANNEL_TYPES_QUERY, { input });
        return data.countChannelsByType || [];
      } catch (error) {
        handleError(error, t('common.errors.internalServerError'));
        throw error;
      }
    },
    staleTime: 5 * 60 * 1000, // 5 minutes
  });
}

const ERROR_CHANNELS_COUNT_QUERY = `
  query GetErrorChannelsCount {
    channels(
      first: 1,
      where: { errorMessageNotNil: true }
    ) {
      totalCount
    }
  }
`;

export function useErrorChannelsCount() {
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();

  return useQuery({
    queryKey: ['errorChannelsCount'],
    queryFn: async () => {
      try {
        const data = await graphqlRequest<{ channels: { totalCount: number } }>(ERROR_CHANNELS_COUNT_QUERY);
        return data.channels.totalCount;
      } catch (error) {
        handleError(error, t('common.errors.internalServerError'));
        throw error;
      }
    },
    staleTime: 5 * 60 * 1000, // 5 minutes cache
  });
}

export function useAllChannelTags(projectId?: string | null) {
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();

  return useQuery({
    queryKey: ['allChannelTags', projectId],
    queryFn: async () => {
      try {
        const headers = projectId ? { 'X-Project-ID': projectId } : undefined;
        const data = await graphqlRequest<{ allChannelTags: string[] }>(ALL_CHANNEL_TAGS_QUERY, undefined, headers);
        return data.allChannelTags || [];
      } catch (error) {
        handleError(error, t('common.errors.internalServerError'));
        throw error;
      }
    },
    staleTime: 5 * 60 * 1000, // 5 minutes
  });
}

const CHANNEL_PROBE_DATA_QUERY = `
  query GetChannelProbeData($input: GetChannelProbeDataInput!) {
    channelProbeData(input: $input) {
      channelID
      points {
        timestamp
        totalRequestCount
        successRequestCount
        avgTokensPerSecond
        avgTimeToFirstTokenMs
      }
    }
  }
`;

export function useChannelProbeData(channelIDs: string[], options?: { enabled?: boolean }) {
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();

  return useQuery({
    queryKey: ['channelProbeData', channelIDs],
    queryFn: async () => {
      try {
        const data = await graphqlRequest<{ channelProbeData: ChannelProbeData[] }>(CHANNEL_PROBE_DATA_QUERY, {
          input: { channelIDs },
        });
        return data.channelProbeData;
      } catch (error) {
        handleError(error, t('common.errors.internalServerError'));
        throw error;
      }
    },
    enabled: channelIDs.length > 0 && options?.enabled !== false,
    retry: false, // One attempt as before; a failed refresh must not replace good points with a cached [].
    staleTime: 5_000,
    refetchInterval: (query) => query.state.status === 'error' ? 30_000 : 5_000,
    refetchIntervalInBackground: false,
  });
}

// Channel Disabled API Keys Hooks
export function useChannelDisabledAPIKeys(channelId: string, options?: { enabled?: boolean }) {
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();

  return useQuery({
    queryKey: ['channelDisabledAPIKeys', channelId],
    queryFn: async () => {
      try {
        const data = await graphqlRequest<{
          node: {
            id: string;
            disabledAPIKeys: Array<{
              key: string;
              disabledAt: string;
              errorCode: number;
              reason?: string | null;
              expiresAt?: string | null;
            }>;
          };
        }>(GET_CHANNEL_DISABLED_API_KEYS_QUERY, { id: channelId });
        return data.node?.disabledAPIKeys || [];
      } catch (error) {
        handleError(error, t('common.errors.internalServerError'));
        return [];
      }
    },
    enabled: !!channelId && options?.enabled !== false,
  });
}

export function useDisableChannelAPIKey() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async ({ channelID, key }: { channelID: string; key: string }) => {
      try {
        const data = await graphqlRequest<{ disableChannelAPIKey: boolean }>(DISABLE_CHANNEL_API_KEY_MUTATION, {
          channelID,
          key,
        });
        return data.disableChannelAPIKey;
      } catch (error) {
        handleError(error, { context: 'Disable Channel API Key' });
        throw error;
      }
    },
    onSuccess: (_data, variables) => {
      queryClient.invalidateQueries({ queryKey: ['channelDisabledAPIKeys', variables.channelID] });
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      toast.success(t('channels.messages.disableAPIKeySuccess'));
    },
  });
}

export function useEnableChannelAPIKey() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async ({ channelID, key }: { channelID: string; key: string }) => {
      try {
        const data = await graphqlRequest<{ enableChannelAPIKey: boolean }>(ENABLE_CHANNEL_API_KEY_MUTATION, {
          channelID,
          key,
        });
        return data.enableChannelAPIKey;
      } catch (error) {
        handleError(error, { context: 'Enable Channel API Key' });
        throw error;
      }
    },
    onSuccess: (_data, variables) => {
      queryClient.invalidateQueries({ queryKey: ['channelDisabledAPIKeys', variables.channelID] });
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      toast.success(t('channels.messages.enableAPIKeySuccess'));
    },
  });
}

export function useEnableAllChannelAPIKeys() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async ({ channelID }: { channelID: string }) => {
      try {
        const data = await graphqlRequest<{ enableAllChannelAPIKeys: boolean }>(ENABLE_ALL_CHANNEL_API_KEYS_MUTATION, {
          channelID,
        });
        return data.enableAllChannelAPIKeys;
      } catch (error) {
        handleError(error, { context: 'Enable All Channel API Keys' });
        throw error;
      }
    },
    onSuccess: (_data, variables) => {
      queryClient.invalidateQueries({ queryKey: ['channelDisabledAPIKeys', variables.channelID] });
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      toast.success(t('channels.messages.enableAllAPIKeysSuccess'));
    },
  });
}

export function useEnableSelectedChannelAPIKeys() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async ({ channelID, keys }: { channelID: string; keys: string[] }) => {
      try {
        const data = await graphqlRequest<{ enableSelectedChannelAPIKeys: boolean }>(ENABLE_SELECTED_CHANNEL_API_KEYS_MUTATION, {
          channelID,
          keys,
        });
        return data.enableSelectedChannelAPIKeys;
      } catch (error) {
        handleError(error, { context: 'Enable Selected API Keys' });
        throw error;
      }
    },
    onSuccess: (_data, variables) => {
      queryClient.invalidateQueries({ queryKey: ['channelDisabledAPIKeys', variables.channelID] });
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      toast.success(t('channels.messages.enableSelectedAPIKeysSuccess'));
    },
  });
}

export function useDeleteDisabledChannelAPIKeys() {
  const queryClient = useQueryClient();
  const { t } = useTranslation();
  const { handleError } = useErrorHandler();

  return useMutation({
    mutationFn: async ({ channelID, keys }: { channelID: string; keys: string[] }) => {
      try {
        const data = await graphqlRequest<{ deleteDisabledChannelAPIKeys: { success: boolean; message?: string } }>(
          DELETE_DISABLED_CHANNEL_API_KEYS_MUTATION,
          { channelID, keys }
        );
        return data.deleteDisabledChannelAPIKeys;
      } catch (error) {
        handleError(error, { context: 'Delete Disabled API Keys' });
        throw error;
      }
    },
    onSuccess: (data, variables) => {
      queryClient.invalidateQueries({ queryKey: ['channelDisabledAPIKeys', variables.channelID] });
      queryClient.invalidateQueries({ queryKey: ['channels'] });

      // Show appropriate message based on the result
      if (data.message === 'ONE_KEY_PRESERVED') {
        toast.success(t('channels.messages.deleteDisabledAPIKeysPreserved'));
      } else {
        toast.success(t('channels.messages.deleteDisabledAPIKeysSuccess'));
      }
    },
  });
}
