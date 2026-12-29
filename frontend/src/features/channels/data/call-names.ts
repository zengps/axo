import type { ChannelCallNameSource } from './schema';

const preferred = ['any', 'gpt', 'glm', 'ds', 'mm', 'opus'];

// Global summaries, never the visible page. Raw mappings include disabled
// channels; the server's model matcher still decides which rows can handle a call.
export function callNames(channels: readonly ChannelCallNameSource[], statuses: readonly string[]): string[] {
  const allowed = new Set(statuses.length ? statuses : ['enabled', 'disabled']);
  const names = new Set<string>();
  for (const channel of channels) {
    if (!allowed.has(channel.status)) continue;
    for (const mapping of channel.settings?.modelMappings ?? []) {
      if (mapping.from.trim()) names.add(mapping.from);
    }
  }
  const rank = (name: string) => {
    const i = preferred.indexOf(name);
    return i < 0 ? preferred.length : i;
  };
  return [...names].sort((a, b) => rank(a) - rank(b) || a.localeCompare(b));
}
