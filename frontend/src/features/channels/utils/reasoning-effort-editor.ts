import type { ApiFormat, Channel, ChannelSettings } from '../data/schema';
import { getModelProtocolsForApiFormat } from '../data/protocol-options.ts';
import { getReasoningEffortCapability } from './reasoning-effort-capability.ts';
import { reasoningEffortPatch, type AdaptiveChange, type EffortChange } from './reasoning-effort.ts';

export interface EffortEditorSaveInput {
  apiFormat: ApiFormat;
  type: Channel['type'];
  baseURL: string;
  supportedModels: string[];
  autoSyncSupportedModels: boolean;
  passThroughUserAgent: boolean | null;
  passThroughBody: boolean | null;
  retryableStatusCodes?: ChannelSettings['retryableStatusCodes'];
  retryableErrorPatterns?: ChannelSettings['retryableErrorPatterns'];
  providerQuota?: ChannelSettings['providerQuota'];
  effort?: EffortChange;
  adaptive?: AdaptiveChange;
}

/** Only rewrite ZenMux video pins when the protocol or the selected models actually change. */
export function editorProtocolPatch(
  initial: Channel | undefined, protocols: ChannelSettings['modelProtocols'], initialFormat: ApiFormat,
  format: ApiFormat, models: string[]
): Pick<ChannelSettings, 'modelProtocols'> {
  const changedModels = !initial || models.length !== initial.supportedModels.length || models.some((m, i) => m !== initial.supportedModels[i]);
  if ((format === 'zenmux/video' && (format !== initialFormat || changedModels)) ||
    (format !== initialFormat && protocols?.some((p) => p.apiFormats.includes('zenmux/video')))) {
    return { modelProtocols: getModelProtocolsForApiFormat(format, models, protocols) };
  }
  return {};
}

/** Undefined means no settings write; null means a stale or protected effort or adaptive-thinking choice. */
export function channelEditorSettingsPatch(
  initial: Channel, latest: Channel, initialApiFormat: ApiFormat, input: EffortEditorSaveInput
): Partial<ChannelSettings> | null | undefined {
  const patch: Partial<ChannelSettings> = {};
  if (input.passThroughUserAgent !== (initial.settings?.passThroughUserAgent ?? null)) patch.passThroughUserAgent = input.passThroughUserAgent;
  if (input.passThroughBody !== (initial.settings?.passThroughBody ?? null)) patch.passThroughBody = input.passThroughBody;
  if (input.retryableStatusCodes !== undefined) patch.retryableStatusCodes = input.retryableStatusCodes;
  if (input.retryableErrorPatterns !== undefined) patch.retryableErrorPatterns = input.retryableErrorPatterns;
  if (input.providerQuota !== undefined) patch.providerQuota = input.providerQuota;
  const protocols = latest.settings?.modelProtocols;
  Object.assign(patch, editorProtocolPatch(initial, protocols, initialApiFormat, input.apiFormat, input.supportedModels));

  if (input.effort || input.adaptive) {
    if (latest.type !== initial.type || latest.baseURL !== initial.baseURL ||
      latest.autoSyncSupportedModels !== initial.autoSyncSupportedModels ||
      latest.supportedModels.length !== initial.supportedModels.length || latest.supportedModels.some((m, i) => m !== initial.supportedModels[i])) {
      return null; // Never overwrite a concurrent model/provider switch with a stale choice.
    }
    // Recheck in the serialized mutation: another editor may have added a rule or endpoint.
    const capability = getReasoningEffortCapability({
      channelType: input.type,
      apiFormat: input.apiFormat,
      supportedModels: input.supportedModels,
      autoSyncSupportedModels: input.autoSyncSupportedModels,
      modelMappings: latest.settings?.modelMappings,
      modelProtocols: patch.modelProtocols ?? protocols,
      endpoints: latest.endpoints,
      defaultEndpoints: latest.type === input.type ? latest.defaultEndpoints : undefined,
      baseURL: input.baseURL,
    });
    const effortPatch = reasoningEffortPatch(latest.settings, capability, input.effort, input.adaptive);
    if (effortPatch === null) return null;
    Object.assign(patch, effortPatch);
  }
  return Object.keys(patch).length ? patch : undefined;
}
