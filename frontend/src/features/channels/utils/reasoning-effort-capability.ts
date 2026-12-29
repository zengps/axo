import catalog from '../../models/data/providers.json' with { type: 'json' };
import type { ApiFormat, Channel, ChannelSettings, ChannelType } from '../data/schema';
import { configurableChannelEndpointApiFormats } from '../data/protocol-labels.ts';

export interface ReasoningEffortCapabilityInput {
  channelType: ChannelType;
  apiFormat: ApiFormat;
  supportedModels: readonly string[];
  autoSyncSupportedModels?: boolean | null;
  modelMappings?: ChannelSettings['modelMappings'];
  modelProtocols?: ChannelSettings['modelProtocols'];
  endpoints?: Channel['endpoints'];
  defaultEndpoints?: Channel['defaultEndpoints'];
  /** Used when a custom endpoint inherits the channel's transport. */
  baseURL?: Channel['baseURL'];
}

export type ReasoningEffortCapability = { path: string | null; levels: readonly string[] };
type Endpoint = NonNullable<Channel['endpoints']>[number];

const CHAT = 'openai/chat_completions';
const RESPONSES = 'openai/responses';
const MESSAGES = 'anthropic/messages';
const GEMINI = 'gemini/contents';
const OLLAMA = 'ollama/chat';
const COMPACT = 'openai/responses_compact';
const RESPONSES_WS = 'openai/responses-ws';

const paths: Readonly<Partial<Record<string, string>>> = {
  [CHAT]: 'reasoning_effort',
  [RESPONSES]: 'reasoning.effort',
  [MESSAGES]: 'output_config.effort',
  [GEMINI]: 'generationConfig.thinkingConfig.thinkingLevel',
};
const chatFormats = new Set([...Object.keys(paths), OLLAMA]);
const audio = ['openai/audio_speech', 'openai/audio_transcriptions', 'openai/audio_translations'];
const compatible = [CHAT, 'openai/embeddings', 'openai/image_generation', 'openai/image_edit', 'openai/image_variation', 'openai/video', 'openai/moderations'];
const full = [...compatible, ...audio];
const gemini = [GEMINI, 'gemini/embeddings'];

// Go's defaultEndpointsForChannelType, grouped by endpoint list. It is needed before
// the first save and when a dialog still holds a source row from a different type.
const builtIns = new Map<ChannelType, readonly string[]>();
function addDefaults(formats: readonly string[], ...types: ChannelType[]) {
  for (const type of types) builtIns.set(type, formats);
}
addDefaults(full, 'openai', 'nanogpt');
addDefaults([...full, 'zenmux/video'], 'zenmux');
addDefaults(compatible, 'atlascloud', 'vercel', 'deepinfra', 'ppio', 'siliconflow', 'aihubmix', 'burncloud', 'github', 'evolink');
addDefaults([CHAT, ...audio], 'openrouter', 'groq');
addDefaults([CHAT, 'openai/completions'], 'deepseek');
addDefaults([CHAT, 'seedance/video'], 'doubao');
addDefaults([CHAT, RESPONSES], 'xai');
addDefaults([CHAT], 'qiniu', 'cline', 'gemini_openai', 'fireworks', 'moonshot', 'zhipu', 'zai', 'openai_fake', 'xiaomi',
  'volcengine', 'longcat', 'minimax', 'modelscope', 'bailian', 'github_copilot', 'cerebras', 'opencode_go', 'commandcode');
addDefaults([RESPONSES], 'openai_responses', 'zenmux_responses', 'fenno', 'xai_responses', 'xai_subscription', 'nanogpt_responses');
addDefaults([RESPONSES, 'openai/alpha_search', 'openai/image_generation', 'openai/image_edit'], 'codex');
addDefaults([MESSAGES], 'qiniu_anthropic', 'anthropic', 'zenmux_anthropic', 'anthropic_aws', 'anthropic_gcp', 'deepseek_anthropic',
  'doubao_anthropic', 'moonshot_anthropic', 'zhipu_anthropic', 'zai_anthropic', 'anthropic_fake', 'xiaomi_anthropic',
  'volcengine_anthropic', 'longcat_anthropic', 'minimax_anthropic', 'aihubmix_anthropic', 'bailian_anthropic', 'moonshot_coding',
  'claudecode', 'ollama_anthropic', 'evolink_anthropic', 'commandcode_anthropic');
addDefaults(gemini, 'gemini', 'gemini_vertex', 'zenmux_gemini');
addDefaults([GEMINI], 'antigravity');
addDefaults([OLLAMA], 'ollama');
addDefaults(['jina/rerank', 'jina/embeddings'], 'jina');
// No built-in endpoint object; channel_llm.go still installs a Messages transformer.
addDefaults([], 'opencode_go_anthropic');

const customFormats = new Set<string>(configurableChannelEndpointApiFormats);
const unknownCapability: ReasoningEffortCapability = { path: null, levels: [] };

type Route = { format: string; custom?: Endpoint };

function resolveRoutes(input: ReasoningEffortCapabilityInput): Map<string, Route> | null {
  const defaults = builtIns.get(input.channelType);
  if (!defaults) return null;

  const routes = new Map<string, Route>(defaults.map((format) => [format, { format }]));
  // The GraphQL resolver returns type-owned defaults, never the user overrides. If
  // its primary format agrees with this type, keep additional server-reported routes
  // conservatively; a stale list from a different primary type is not inherited.
  const reported = input.defaultEndpoints ?? [];
  if (reported.length > 0 && reported[0].apiFormat === defaults[0]) {
    for (const { apiFormat: format } of reported) routes.set(format, { format });
  }

  const seen = new Set<string>();
  for (const endpoint of input.endpoints ?? []) {
    const { apiFormat: format, path, transport } = endpoint;
    const baseURL = endpoint.baseURL || input.baseURL || '';
    const websocket = transport === 'websocket' || (!transport && /^wss?:\/\//i.test(baseURL.trim()));
    // ValidateEndpoints rejects duplicates and invalid transports even if a model
    // protocol would not use that endpoint. Endpoints have no Go enabled flag.
    if (!customFormats.has(format) || seen.has(format) || (format === 'zenmux/video' && input.channelType !== 'zenmux') ||
      (transport && transport !== 'http' && transport !== 'websocket') || (websocket && format !== RESPONSES) ||
      (path && !path.startsWith('/'))) return null;
    seen.add(format);
    routes.set(format, { format, custom: endpoint });
  }
  return routes;
}

function formatForModel(type: ChannelType, route: Route, model: string): string | null {
  const { format, custom } = route;
  if (custom) return format;
  if (type === 'antigravity' || type === 'anthropic_fake' || type === 'openai_fake') return null;
  // Built-in adapters dispatch on the *actual* model after endpoint selection.
  // Custom endpoints use buildNonDefaultEndpointOutbound instead.
  if (type === 'opencode_go' && format === CHAT) {
    if (!model) return null;
    if (/^(gpt|grok)/.test(model)) return RESPONSES;
    if (/^(minimax|qwen3)/.test(model)) return MESSAGES;
  }
  if (type === 'github_copilot' && format === CHAT) {
    if (!model) return null;
    const name = model.toLowerCase();
    if (name.startsWith('grok-') || (!name.startsWith('gpt-5-mini') && Number(/^gpt-(\d+)/.exec(name)?.[1]) >= 5)) return RESPONSES;
  }
  return format;
}

type CatalogProvider = 'openai' | 'anthropic' | 'google' | 'deepseek' | 'zai' | 'xai';
type EffortOption = { type: string; values?: readonly (string | null)[] };
type CatalogModel = {
  id: string;
  type?: string;
  reasoning_options?: readonly EffortOption[];
  extra_capabilities?: { reasoning?: { effort_options?: readonly string[]; level_options?: readonly string[] } };
};

// These channel/format pairs have a known wire dialect in Go. A catalog model
// on an unrelated relay or on a Responses-only model's Chat route is not proof.
function catalogProvider(type: ChannelType, format: string, model: string): CatalogProvider | undefined {
  switch (format) {
    case CHAT:
      if ((type === 'openai' || type === 'nanogpt' || type === 'zenmux') && !/-pro$|-codex(?:-|$)|^gpt-6-|^gpt-realtime/.test(model)) return 'openai';
      if (type === 'deepseek' || (type === 'opencode_go' && model.startsWith('deepseek'))) return 'deepseek';
      if (type === 'zai' || type === 'zhipu' || type === 'opencode_go') return 'zai';
      if (type === 'xai') return 'xai';
      return undefined;
    case RESPONSES:
      // Responses WS changes only the envelope/transport, not the effort field.
      if (type === 'xai' || type === 'xai_responses' || type === 'xai_subscription' || (type === 'opencode_go' && model.startsWith('grok'))) return 'xai';
      if (type === 'openai' || type === 'openai_responses' || type === 'codex' || type === 'fenno' || type === 'zenmux_responses' ||
        type === 'nanogpt_responses' || type === 'opencode_go') return 'openai';
      return undefined;
    case MESSAGES:
      if (type === 'deepseek_anthropic') return 'deepseek';
      if (type === 'anthropic' || type === 'anthropic_aws' || type === 'anthropic_gcp' || type === 'claudecode' || type === 'zenmux_anthropic') return 'anthropic';
      return undefined;
    case GEMINI:
      if (type === 'gemini' || type === 'gemini_vertex' || type === 'zenmux_gemini') return 'google';
      return undefined;
    default:
      return undefined;
  }
}

const effortValues: Readonly<Record<CatalogProvider, ReadonlySet<string>>> = {
  openai: new Set(['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max']),
  anthropic: new Set(['low', 'medium', 'high', 'xhigh', 'max']),
  // Gemini's Go request struct serializes thinkingLevel, not thinking_level.
  // Use native lowercase enums; a final override bypasses the converter's mapping.
  google: new Set(['minimal', 'low', 'medium', 'high']),
  deepseek: new Set(['low', 'high', 'max']),
  zai: new Set(['low', 'high', 'max']),
  xai: new Set(['none', 'low', 'medium', 'high', 'xhigh']),
};

function levelsForModel(type: ChannelType, format: string, model: string): string[] {
  const provider = catalogProvider(type, format, model);
  if (!provider) return [];
  const models: readonly CatalogModel[] = catalog.providers[provider].models;
  // Exact upstream IDs only, not aliases, guessed snapshots, or arbitrary suffixes.
  // The checked-in catalog is also embedded in internal/server/biz/catalogdata.
  if (provider === 'openai' && model.startsWith('gpt-realtime')) return [];
  if (provider === 'google' && (!/^gemini-3[.-]/.test(model) || /-(live|audio|image|tts)(-|$)/.test(model))) return [];
  const entry = models.find((candidate) => candidate.id === model && candidate.type === 'chat');
  const values = entry?.reasoning_options?.find((option) => option.type === 'effort')?.values;
  const native = provider === 'google' ? entry?.extra_capabilities?.reasoning?.level_options : entry?.extra_capabilities?.reasoning?.effort_options;
  // The catalog exposes both generic and native lists. Require agreement when
  // both exist (e.g. Gemini 3.1 Pro's native list has only low/high).
  return values?.filter((value): value is string => value !== null && effortValues[provider].has(value) && (!native || native.includes(value))) ?? [];
}

/**
 * The path is final outbound JSON, not a unified/inbound parameter. A managed
 * Gemini set must also remove its generated thinkingBudget sibling before send.
 */
export function getReasoningEffortCapability(input: ReasoningEffortCapabilityInput): ReasoningEffortCapability {
  const selected = input.apiFormat === RESPONSES_WS ? RESPONSES : input.apiFormat;
  if (!Object.hasOwn(paths, selected)) return unknownCapability;
  const available = resolveRoutes(input);
  if (!available || (!available.has(selected) && !(input.channelType === 'opencode_go_anthropic' && selected === MESSAGES))) {
    return unknownCapability;
  }

  const models = new Set(input.supportedModels);
  const protocols = new Map<string, readonly string[]>();
  for (const protocol of input.modelProtocols ?? []) {
    if (!protocol.model || protocols.has(protocol.model) || !protocol.apiFormats.length) return unknownCapability;
    if (protocol.enabled === false) {
      protocols.set(protocol.model, []);
      continue;
    }
    if (protocol.apiFormats.some((format) => !available.has(format))) return unknownCapability;
    protocols.set(protocol.model, protocol.apiFormats);
  }

  const aliases = new Map<string, Set<string>>();
  const matchedNames = new Set(models);
  for (const { from, to } of input.modelMappings ?? []) {
    if (!models.has(to)) continue;
    const names = aliases.get(to) ?? new Set<string>();
    names.add(from);
    aliases.set(to, names);
    matchedNames.add(from);
  }
  // Additional keys can be request aliases (e.g. auto-trimmed or prefixed IDs).
  // They never prove a model can be narrowed, but can add a possible route.
  const otherProtocols = [...protocols].filter(([model, formats]) => !matchedNames.has(model) && formats.length > 0).map(([, formats]) => formats);

  let shape = '';
  let uncertainEndpoint = false;
  const addRoutes = (model: string, forced: readonly string[]) => {
    let found = false;
    for (const route of available.values()) {
      const { format, custom } = route;
      if (forced.length > 0) {
        if (!forced.includes(format)) continue;
      } else if (!chatFormats.has(format) && format !== COMPACT && (customFormats.has(format) || format === 'seedance/video')) {
        // Ordinary embeddings/images/audio peers do not add chat body shapes.
        // In a forced list, however, a non-chat format may be Go's fallback.
        continue;
      }

      const actualFormat = formatForModel(input.channelType, route, model);
      if (!actualFormat || !Object.hasOwn(paths, actualFormat) || (shape && shape !== actualFormat)) return false;
      shape = actualFormat;
      uncertainEndpoint ||= Boolean(custom?.baseURL || custom?.path);
      found = true;
    }
    if (found) return true;
    if (available.size > 0 || input.channelType !== 'opencode_go_anthropic' || (shape && shape !== MESSAGES)) return false;
    shape = MESSAGES;
    return true;
  };

  for (const model of models) {
    const actual = protocols.get(model) ?? [];
    if (!addRoutes(model, actual)) return unknownCapability;
    for (const alias of aliases.get(model) ?? []) {
      if (!addRoutes(model, [...actual, ...(protocols.get(alias) ?? [])])) return unknownCapability;
    }
    for (const protocol of otherProtocols) {
      if (!addRoutes(model, [...actual, ...protocol])) return unknownCapability;
    }
  }
  // A future unspecialized model can route through any default/custom endpoint;
  // the current fetched list must not establish a channel-wide invariant.
  if (models.size === 0 || input.autoSyncSupportedModels) {
    if (!addRoutes('', [])) return unknownCapability;
    for (const protocol of otherProtocols) {
      if (!addRoutes('', protocol)) return unknownCapability;
    }
  }
  const path = shape && paths[shape];
  if (!shape || !path) return unknownCapability;
  if (input.autoSyncSupportedModels || uncertainEndpoint) return { path, levels: [] };

  let levels: string[] | undefined;
  for (const model of models) {
    const supported = levelsForModel(input.channelType, shape, model);
    levels = levels ? levels.filter((level) => supported.includes(level)) : supported;
    if (levels.length === 0) break;
  }
  return { path, levels: levels ?? [] };
}
