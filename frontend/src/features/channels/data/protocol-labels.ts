import type { TFunction } from 'i18next';

// Matches biz.SupportedAPIFormats (custom channel endpoints); display-only
// formats below must not become eligible for endpoint creation by accident.
export const configurableChannelEndpointApiFormats = [
  'openai/chat_completions', 'openai/completions', 'openai/responses', 'openai/responses_compact',
  'openai/embeddings', 'openai/image_generation', 'openai/image_edit', 'openai/image_variation',
  'openai/video', 'openai/moderations', 'openai/alpha_search',
  'openai/audio_speech', 'openai/audio_transcriptions', 'openai/audio_translations',
  'anthropic/messages', 'gemini/contents', 'gemini/embeddings',
  'jina/rerank', 'jina/embeddings', 'zenmux/video',
] as const;

export const apiFormats = [
  ...configurableChannelEndpointApiFormats,
  'openai/responses-ws', 'aisdk/text', 'aisdk/datastream', 'ollama/chat', 'seedance/video',
] as const;

/** Only format labels are translated. IDs and selection order stay untouched. */
export function apiFormatLabel(format: string, t: TFunction, transport?: string | null): string {
  if (!format) return '—';
  const id = format === 'openai/responses' && transport === 'websocket' ? 'openai/responses-ws' : format;
  return t(`channels.dialogs.fields.apiFormat.formats.${id}`, { defaultValue: id });
}

/** Index 0 is the primary adapter endpoint; never sort this list alphabetically. */
export function orderedProtocolFormats(formats: readonly string[]): string[] {
  return Array.from(new Set(formats.filter(Boolean)));
}

type DisplayEndpoint = { apiFormat: string; baseURL?: string | null; transport?: string | null };

/** Mirror endpoint override order; adding an override does not move its default. */
export function resolvedProtocolFormats(defaults: readonly DisplayEndpoint[], overrides: readonly DisplayEndpoint[], baseURL: string): string[] {
  const remaining = new Map(overrides.map((ep) => [ep.apiFormat, ep]));
  const resolved = defaults.map((ep) => {
    const value = remaining.get(ep.apiFormat) ?? ep;
    remaining.delete(ep.apiFormat);
    return value;
  });
  resolved.push(...remaining.values());
  return orderedProtocolFormats(resolved.map((ep) => {
    const transport = ep.transport || (/^wss?:\/\//i.test((ep.baseURL || baseURL).trim()) ? 'websocket' : 'http');
    return ep.apiFormat === 'openai/responses' && transport === 'websocket' ? 'openai/responses-ws' : ep.apiFormat;
  }));
}
