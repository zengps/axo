import { z } from 'zod';
import {
  channelModelAssociationSchema,
  channelRegexAssociationSchema,
  channelTagsModelAssociationSchema,
  channelTagsRegexAssociationSchema,
  excludeAssociationSchema,
  modelAssociationSchema,
  modelAssociationWhenSchema,
  modelIDAssociationSchema,
  modelSettingsSchema,
  normalizeModelRoutingPolicyValue,
  regexAssociationSchema,
  type FilterCondition,
  type ModelAssociation,
} from '../data/schema';

// Strict parsing is a save gate, not the displayed document. Keep the raw JSON
// separately so unknown fields and unsupported shapes remain visible unchanged.
const conditionSchema: z.ZodType<FilterCondition> = z.lazy(() => z.object({
  type: z.enum(['condition', 'group']),
  logic: z.string().optional(),
  conditions: z.array(conditionSchema).optional(),
  field: z.string().optional(),
  operator: z.string().optional(),
  value: z.union([z.string(), z.number(), z.boolean()]).optional(),
}).strict());

const excludesSchema = z.array(excludeAssociationSchema.strict()).nullish();
const associationSchema = modelAssociationSchema.extend({
  when: modelAssociationWhenSchema.extend({ condition: conditionSchema.nullish() }).strict().nullish(),
  channelModel: channelModelAssociationSchema.strict().nullish(),
  channelRegex: channelRegexAssociationSchema.strict().nullish(),
  regex: regexAssociationSchema.extend({ exclude: excludesSchema }).strict().nullish(),
  modelId: modelIDAssociationSchema.extend({ exclude: excludesSchema }).strict().nullish(),
  channelTagsModel: channelTagsModelAssociationSchema.strict().nullish(),
  channelTagsRegex: channelTagsRegexAssociationSchema.strict().nullish(),
}).strict();

const associationsSchema = z.array(associationSchema).nullish().transform((value) => value ?? []);
const modelSnapshotSchema = modelSettingsSchema.extend({
  associations: associationsSchema,
  loadBalancerStrategy: z.preprocess((value) => typeof value === 'string' || value == null ? normalizeModelRoutingPolicyValue(value) : value, modelSettingsSchema.shape.loadBalancerStrategy),
  traceStickyMode: z.preprocess((value) => typeof value === 'string' || value == null ? normalizeModelRoutingPolicyValue(value) : value, modelSettingsSchema.shape.traceStickyMode),
}).strict();
const developerSnapshotSchema = z.object({
  fallback_to_channels_on_model_not_found: z.boolean().optional().default(false),
  query_all_channel_models: z.boolean().optional().default(false),
  default_model_api_include_all: z.boolean().optional().default(false),
  auto_reasoning_effort: z.boolean().optional().default(false),
  model_blacklist_regex: z.string().optional().default(''),
  hide_unroutable_models_in_list: z.boolean().optional().default(false),
  developer_settings: z.array(z.object({
    developer: z.string(),
    associations: associationsSchema,
  }).strict()).nullish(),
}).strict();

export function parseAssociationSnapshot(raw: unknown, developerMode: boolean, developer?: string | null) {
  const model = modelSnapshotSchema.safeParse(developerMode ? {} : raw ?? {});
  const system = developerSnapshotSchema.safeParse(developerMode
    ? raw ?? { fallback_to_channels_on_model_not_found: true, query_all_channel_models: true }
    : {});
  const developerSettings = system.success ? system.data.developer_settings ?? [] : [];
  const associations: ModelAssociation[] = developerMode
    ? developerSettings.find((item) => item.developer === developer)?.associations ?? []
    : model.success ? model.data.associations : [];
  return {
    supported: model.success && system.success,
    modelSettings: model.success ? model.data : undefined,
    systemSettings: system.success ? {
      fallbackToChannelsOnModelNotFound: system.data.fallback_to_channels_on_model_not_found,
      queryAllChannelModels: system.data.query_all_channel_models,
      defaultModelAPIIncludeAll: system.data.default_model_api_include_all,
      autoReasoningEffort: system.data.auto_reasoning_effort,
      modelBlacklistRegex: system.data.model_blacklist_regex,
      hideUnroutableModelsInList: system.data.hide_unroutable_models_in_list,
    } : undefined,
    developerSettings,
    associations,
  };
}
