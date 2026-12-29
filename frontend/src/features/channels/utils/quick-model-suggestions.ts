import type { ProviderModel, ProvidersData } from '@/features/models/data/providers.schema';
import type { ChannelType } from '../data/schema';

const catalogProviderAliases: Partial<Record<string, string>> = {
  gemini: 'google',
  zhipu: 'zai',
  bailian: 'alibaba',
  doubao: 'bytedance',
};

export function getQuickModelCatalogProvider(provider: string, providers: ProvidersData['providers']) {
  // A live catalog may already use the channel's branding. Its exact entry wins,
  // even when empty; only known names for the same service may fall back.
  const alias = catalogProviderAliases[provider];
  return providers[provider] ?? (alias ? providers[alias] : undefined);
}

const claude = ['claude-opus-5-5', 'claude-fable-5-2'] as const;
const gpt = ['gpt-6.2-sol', 'gpt-6.2-astra'] as const;
const gemini = ['gemini-4-neon', 'gemini-4-carbon'] as const;

// Model IDs belong to a provider, not to every service that speaks its wire format.
const flagships: Partial<Record<ChannelType, readonly string[]>> = {
  anthropic: claude,
  claudecode: claude,
  openai: gpt,
  openai_responses: gpt,
  codex: gpt,
  gemini,
  gemini_vertex: gemini,
};

export function getQuickModelSuggestions(channelType: ChannelType, models: readonly ProviderModel[] = []): readonly string[] {
  const fixed = flagships[channelType];
  if (fixed) return fixed;

  // Only this provider's recent text-chat IDs; do not sort the shared catalog in place.
  const recent = models
    .filter(
      (m) => m.id && (!m.type || m.type === 'chat') && m.experimental !== true &&
        (!m.modalities?.input || m.modalities.input.includes('text')) &&
        (!m.modalities?.output || m.modalities.output.includes('text'))
    )
    .map(({ id, release_date }) => ({ id, released: Date.parse(release_date || '') || 0 }))
    .sort((a, b) => b.released - a.released || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));

  const ids: string[] = [];
  for (const { id } of recent) {
    if (!ids.includes(id)) ids.push(id);
    if (ids.length === 3) break;
  }
  return ids;
}
