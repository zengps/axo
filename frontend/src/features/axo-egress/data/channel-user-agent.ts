import type { TFunction } from 'i18next';
import type { ChannelSettings, OverrideOperation } from '@/features/channels/data/schema';
import type { EgressChannel } from './egress';

export type EditableUserAgentMode = 'inherit' | 'client' | 'custom' | 'removed';
export type ChannelUserAgentDraft = {
  mode: EditableUserAgentMode | 'gateway-default' | 'rules';
  value: string;
  rules: OverrideOperation[];
};

function changesUserAgent(operation: OverrideOperation): boolean {
  switch (operation.op) {
    case 'set':
    case 'delete':
      return operation.path?.trim().toLowerCase() === 'user-agent';
    case 'rename':
      return operation.from?.trim().toLowerCase() === 'user-agent' || operation.to?.trim().toLowerCase() === 'user-agent';
    case 'copy':
      return operation.to?.trim().toLowerCase() === 'user-agent';
    default:
      return false;
  }
}

export function readChannelUserAgent(settings?: ChannelSettings | null): ChannelUserAgentDraft {
  const rules = settings?.headerOverrideOperations?.filter(changesUserAgent) ?? [];
  if (rules.length > 0) {
    const rule = rules[0];
    if (rules.length === 1 && rule.op === 'set' && !rule.condition && typeof rule.value === 'string' && !rule.value.includes('{{') && rule.value !== '__AXONHUB_CLEAR__') {
      return { mode: rule.value === '' ? 'removed' : 'custom', value: rule.value, rules };
    }
    // A delete or rename does not establish explicit suppression at the HTTP sender.
    return { mode: 'rules', value: '', rules };
  }
  return {
    mode: settings?.passThroughUserAgent === true ? 'client' : settings?.passThroughUserAgent === false ? 'gateway-default' : 'inherit',
    value: settings?.passThroughUserAgent === false ? 'axonhub/1.0' : '',
    rules,
  };
}

export function channelUserAgentPatch(
  settings: ChannelSettings | null | undefined,
  mode: EditableUserAgentMode,
  value: string
): Pick<ChannelSettings, 'passThroughUserAgent' | 'headerOverrideOperations'> {
  const headerOverrideOperations = settings?.headerOverrideOperations?.filter((operation) => !changesUserAgent(operation)) ?? [];
  if (mode === 'custom' || mode === 'removed') {
    // An explicit empty value suppresses User-Agent; deleting it lets a sender add its default.
    headerOverrideOperations.push({ op: 'set', path: 'User-Agent', value: mode === 'removed' ? '' : value.trim() });
  }
  return {
    passThroughUserAgent: mode === 'inherit' ? null : mode === 'client',
    headerOverrideOperations,
  };
}

export function channelUserAgentLabel(channel: EgressChannel, t: TFunction): string {
  if (channel.user_agent_source === 'client') return t('axoEgress.agent.mode.client');
  if (channel.user_agent_source === 'removed') return t('axoEgress.agent.mode.removed');
  if (channel.user_agent) return channel.user_agent;
  if (channel.user_agent_source === 'custom') return t('axoEgress.agent.mode.rules');
  if (channel.user_agent_source === 'profile') return t('axoEgress.agent.templateControlled');
  return t('axoEgress.agent.default');
}
