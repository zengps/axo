import type { TFunction } from 'i18next';
import type { ChannelConfig, Credential } from '@/features/axo-egress/data/egress';
import type { ProxyPreset } from '@/features/system/data/system';
import type { ChannelEgressConfig, ChannelEgressInput, ChannelEgressSettings, ChannelSettings, OverrideOperation } from '../data/schema';

// A saved proxy is a URL + credentials snapshot, not merely a matching port or display name.
export function matchingProxyPreset(presets: readonly ProxyPreset[], url?: string, username?: string, password?: string) {
  return presets.find((preset) => preset.url === url && (preset.username ?? '') === (username ?? '') &&
    (preset.password ?? '') === (password ?? ''))?.url ?? '';
}

// The resolved value, not the channel's proxy selector, determines whether a key is direct.
export function describeCredentialProxy(key: Pick<Credential, 'effective_proxy' | 'proxy_source'>, t: TFunction): { label: string; detail?: string } {
  const value = key.effective_proxy;
  if (key.proxy_source === 'scoped_only') return { label: t('axoEgress.source.scoped_only') };
  if (value === 'direct') return { label: t('axoEgress.source.direct') };
  if (value && value !== 'unconfigured') {
    try {
      const { protocol, host } = new URL(value);
      if (host) {
        const source = key.proxy_source;
        const address = `${protocol}//${host}`;
        const detail = source === 'account' || source === 'channel' || source === 'environment'
          ? `${t(`axoEgress.source.${source}`)} · ${address}` : address;
        return { label: host, detail };
      }
    } catch { /* Do not show an unparseable proxy URL or its credentials. */ }
  }
  return { label: t('axoEgress.source.unconfigured') };
}

export function channelConfigFromGraphQL(config?: ChannelEgressConfig | null): ChannelConfig {
  return {
    persona: config?.persona ?? 'none',
    profile_id: config?.profileID ?? '',
    gate: config?.gate ?? 'basic',
    auth: config?.auth ?? 'x-api-key',
    instructions: config?.instructions ?? 'top',
    isolation: config?.isolation ?? 'standard',
    omp_history_compatibility: config?.ompHistoryCompatibility ?? false,
    omp_tool_name_rewrite: config?.ompToolNameRewrite ?? false,
    gemini_tool_call_compatibility: config?.geminiToolCallCompatibility ?? false,
    native_turn_recovery: config?.nativeTurnRecovery ?? false,
    header_template_id: config?.headerTemplateID ?? '',
  };
}

export function channelConfigToGraphQL(config: ChannelConfig): ChannelEgressConfig {
  return {
    persona: config.persona,
    profileID: config.profile_id,
    gate: config.gate,
    auth: config.auth,
    instructions: config.instructions,
    isolation: config.isolation,
    ompHistoryCompatibility: config.omp_history_compatibility,
    ompToolNameRewrite: config.omp_tool_name_rewrite,
    geminiToolCallCompatibility: config.gemini_tool_call_compatibility,
    nativeTurnRecovery: config.native_turn_recovery ?? false,
    headerTemplateID: config.header_template_id,
  };
}

export function needsEgressAccount(config: ChannelConfig): boolean {
  return config.persona === 'claude-code' || config.persona === 'codex-cli' || config.isolation === 'strict';
}

export function egressAccountCounts(settings?: Pick<ChannelEgressSettings, 'bindings'> | null): Map<number, number> {
  const counts = new Map<number, number>();
  for (const { accountID } of settings?.bindings ?? []) {
    if (accountID > 0) counts.set(accountID, (counts.get(accountID) ?? 0) + 1);
  }
  return counts;
}

// A mixed binding is not the automatic-account choice, even though neither has a single ID.
export type EgressAccountChoice = number | 'keep';
export function initialEgressAccount(counts: Map<number, number>): EgressAccountChoice {
  return counts.size > 1 ? 'keep' : (counts.keys().next().value ?? 0);
}

export function sameEgressSnapshot(a?: ChannelEgressSettings | null, b?: ChannelEgressSettings | null) {
  if (JSON.stringify(channelConfigFromGraphQL(a?.config)) !== JSON.stringify(channelConfigFromGraphQL(b?.config))) return false;
  const prior = a?.bindings ?? [];
  const next = b?.bindings ?? [];
  if (prior.length !== next.length) return false;
  const byKey = new Map(prior.map((binding) => [binding.credentialID, binding.accountID]));
  return next.every((binding) => byKey.get(binding.credentialID) === binding.accountID);
}

// Omitted bindings tell the server to preserve live per-credential bindings and
// prune removed credentials. defaultAccountID then only fills new or missing
// credentials, never rebinding existing ones. An explicit [] plus
// defaultAccountID is a rebind; duplicate/create never copy source credential
// IDs. Callers pass 0 when existing bindings span multiple accounts, because
// no single account can be inferred.
export function channelEgressForSave(
  config: ChannelConfig,
  accountID: number,
  accountChanged: boolean,
  isEdit: boolean,
  presetURL?: string
): ChannelEgressInput {
  return {
    config: channelConfigToGraphQL(config),
    ...(isEdit && !accountChanged ? {} : { bindings: [] }),
    defaultAccountID: accountID,
    ...(config.isolation === 'strict' && !accountID && presetURL ? { accountExitPresetURL: presetURL } : {}),
  };
}

export function channelOverrideCounts(settings?: ChannelSettings | null) {
  // GraphQL resolves effective operations, including legacy overrides. The
  // fallback also supports callers holding a pre-migration settings snapshot.
  const legacy = settings as (ChannelSettings & { overrideHeaders?: unknown[]; overrideParameters?: string }) | null | undefined;
  let bodyCount = settings?.bodyOverrideOperations?.length;
  if (bodyCount === undefined && legacy?.overrideParameters) {
    try { bodyCount = Object.keys(JSON.parse(legacy.overrideParameters)).length; } catch { bodyCount = 0; }
  }
  return {
    headerOverrideCount: settings?.headerOverrideOperations?.length ?? legacy?.overrideHeaders?.length ?? 0,
    bodyOverrideCount: bodyCount ?? 0,
  };
}

export function hasHeaderOperations(template: { headerOverrideOperations?: OverrideOperation[] | null }): boolean {
  return (template.headerOverrideOperations?.length ?? 0) > 0;
}
