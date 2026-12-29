'use client';

import { useCallback, useEffect, useId, useMemo, useRef, useState, memo } from 'react';
import { z } from 'zod';
import { useForm } from 'react-hook-form';
import { zodResolver } from '@hookform/resolvers/zod';
import { useVirtualizer } from '@tanstack/react-virtual';
import { X, RefreshCw, Search, ChevronLeft, ChevronRight, PanelLeft, Plus, Trash2, Eye, EyeOff, Copy, Play, Info, Ban } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { copyTextToClipboard } from '@/lib/clipboard';
import { extractNumberIDAsNumber } from '@/lib/utils';
import { useHorizontalScroll } from '@/hooks/use-horizontal-scroll';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { Dialog, DialogClose, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Form, FormControl, FormDescription, FormField, FormItem, FormLabel, FormMessage } from '@/components/ui/form';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover';
import { RadioGroup, RadioGroupItem } from '@/components/ui/radio-group';
import { ScrollArea } from '@/components/ui/scroll-area';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { TagsAutocompleteInput } from '@/components/ui/tags-autocomplete-input';
import { Textarea } from '@/components/ui/textarea';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { SelectDropdown } from '@/components/select-dropdown';
import { useProxyPresets } from '@/features/system/data/system';
import { antigravityOAuthExchange, antigravityOAuthStart } from '../data/antigravity';
import {
  useCreateChannel,
  useDuplicateChannel,
  useUpdateChannelSettings,
  useFetchModels,
  useAllChannelNames,
  useAllChannelTags,
  useChannelDisabledAPIKeys,
  useDisableChannelAPIKey,
  useEnableChannelAPIKey,
  useSyncChannelModels,
} from '../data/channels';
import { claudecodeOAuthExchange, claudecodeOAuthStart } from '../data/claudecode';
import { codexDecodeAuthJSON, codexOAuthExchange, codexOAuthStart } from '../data/codex';
import { xaiDecodeSSO, xaiOAuthExchange, xaiOAuthStart } from '../data/xai';
import {
  getDefaultBaseURL,
  getProvider,
  CHANNEL_CONFIGS,
  OPENAI_CHAT_COMPLETIONS,
  OPENAI_RESPONSES,
  ANTHROPIC_MESSAGES,
  GEMINI_CONTENTS,
} from '../data/config_channels';
import {
  PROVIDER_CONFIGS,
  getProviderFromChannelType,
  getApiFormatsForProvider,
  getChannelTypeForApiFormat,
} from '../data/config_providers';
import { useProvidersData } from '@/features/models/data/providers';
import { getInitialApiFormatForChannel } from '../data/protocol-options';
import { Channel, ChannelType, ApiFormat, RetryableErrorPattern, createChannelInputSchema, updateChannelInputSchema } from '../data/schema';
import { ProxyConfig, useOAuthFlow } from '../hooks/use-oauth-flow';
import { mergeChannelSettingsForUpdate, mergeOverrideHeaders } from '../utils/merge';
import { modelOptions } from '../utils/model-selection';
import { getQuickModelCatalogProvider, getQuickModelSuggestions } from '../utils/quick-model-suggestions';
import { getReasoningEffortCapability } from '../utils/reasoning-effort-capability';
import {
  hasUnresolvedLegacyBody, inspectAdaptiveThinking, inspectReasoningEffort, reasoningEffortPatch, type AdaptiveChange, type EffortChange,
} from '../utils/reasoning-effort';
import { channelEditorSettingsPatch, editorProtocolPatch } from '../utils/reasoning-effort-editor';
import { ChannelReasoningEffortField } from './channel-reasoning-effort-field';
import { fixedExitFeedback, useChannelExitOptions } from '../data/channel-exit-options';
import { ChannelFixedExitField } from './channel-fixed-exit-field';
import { ChannelBoundExitEditor } from './channel-bound-exit-editor';
import { ChannelEgressFields } from './channel-egress-fields';
import {
  channelConfigFromGraphQL, channelEgressForSave, egressAccountCounts, initialEgressAccount, matchingProxyPreset, needsEgressAccount, sameEgressSnapshot, type EgressAccountChoice,
} from '../utils/egress';
import type { OverrideOperation } from '../data/schema';
import { isValidModelPattern, matchesModelPattern } from '../utils/pattern';
import { ProxyType } from './channels-proxy-dialog';
import { CopilotDeviceFlow } from './copilot-device-flow';
import { ManualModelBadge } from './manual-model-badge';

interface Props {
  currentRow?: Channel;
  duplicateFromRow?: Channel;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  showModelsPanel?: boolean;
}

const MAX_MODELS_DISPLAY = 2;
const fieldRow = 'grid min-w-0 grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8';

const duplicateNameRegex = /^(.*) \((\d+)\)$/;

type ApiFormatOption = ApiFormat;
type ResponsesTransport = 'http' | 'websocket';

const OPENAI_RESPONSES_WEBSOCKET: ApiFormatOption = 'openai/responses-ws';
// A single trailing # suppresses automatic version suffix appending while still
// allowing the Responses transformer to append /responses. Do not replace these
// defaults with ## unless the upstream URL should be used fully raw.
const OPENAI_RESPONSES_WEBSOCKET_BASE_URL = 'wss://api.openai.com/v1#';
const CODEX_RESPONSES_WEBSOCKET_BASE_URL = 'wss://chatgpt.com/backend-api/codex#';

function getResponsesTransportFromBaseURL(baseURL?: string): ResponsesTransport {
  return baseURL?.trim().toLowerCase().startsWith('ws') ? 'websocket' : 'http';
}

function baseURLMatchesResponsesTransport(baseURL: string | undefined, transport: ResponsesTransport): boolean {
  const normalized = baseURL?.trim().toLowerCase() ?? '';
  if (transport === 'websocket') {
    return normalized.startsWith('ws://') || normalized.startsWith('wss://');
  }
  return normalized.startsWith('http://') || normalized.startsWith('https://');
}

function getResponsesTransportBaseURLError(transport: ResponsesTransport): string {
  return transport === 'websocket'
    ? 'channels.dialogs.fields.baseURL.errors.websocketScheme'
    : 'channels.dialogs.fields.baseURL.errors.httpScheme';
}

function formatRetryableStatusCodes(codes: number[] | null | undefined): string {
  return (codes ?? []).join(', ');
}

function parseRetryableStatusCodesInput(value: string): number[] | null {
  const tokens = value.split(/[,\s]+/).filter(Boolean);

  if (tokens.length === 0) {
    return [];
  }

  const codes: number[] = [];
  for (const token of tokens) {
    if (!/^\d+$/.test(token)) {
      return null;
    }

    const code = Number(token);
    if (code < 400 || code > 599) {
      return null;
    }

    codes.push(code);
  }

  return Array.from(new Set(codes)).sort((a, b) => a - b);
}

function formatRetryableErrorPatterns(patterns: RetryableErrorPattern[] | null | undefined): string {
  return (patterns ?? []).map(({ pattern, regex }) => (regex ? `regex:${pattern}` : pattern)).join('\n');
}

function parseRetryableErrorPatternsInput(value: string): RetryableErrorPattern[] | null {
  const patterns: RetryableErrorPattern[] = [];
  const seen = new Set<string>();

  for (const rawLine of value.split(/\r?\n/)) {
    let line = rawLine.trim();
    if (!line) {
      continue;
    }

    const regex = line.toLowerCase().startsWith('regex:');
    if (regex) {
      line = line.slice('regex:'.length).trim();
    }

    if (!line) {
      return null;
    }

    const key = `${regex}\0${line}`;
    if (!seen.has(key)) {
      seen.add(key);
      patterns.push({ pattern: line, regex });
    }
  }

  return patterns;
}

function getResponsesTransportFromChannel(channel?: Pick<Channel, 'baseURL' | 'endpoints'>): ResponsesTransport {
  const responsesEndpoint = channel?.endpoints?.find((endpoint) => endpoint.apiFormat === OPENAI_RESPONSES);
  if (responsesEndpoint?.transport === 'http' || responsesEndpoint?.transport === 'websocket') return responsesEndpoint.transport;
  return getResponsesTransportFromBaseURL(channel?.baseURL);
}

function getResponsesWebSocketBaseURL(channelType: ChannelType): string | undefined {
  if (channelType === 'codex') return CODEX_RESPONSES_WEBSOCKET_BASE_URL;
  if (channelType === 'openai_responses') return OPENAI_RESPONSES_WEBSOCKET_BASE_URL;
  return undefined;
}

// Custom hook for debounced value
function useDebounce<T>(value: T, delay: number): T {
  const [debouncedValue, setDebouncedValue] = useState<T>(value);

  useEffect(() => {
    const handler = setTimeout(() => {
      setDebouncedValue(value);
    }, delay);

    return () => {
      clearTimeout(handler);
    };
  }, [value, delay]);

  return debouncedValue;
}

// Memoized FetchedModelItem component
const FetchedModelItem = memo(
  ({
    model,
    isAdded,
    isSelected,
    onToggle,
    addedLabel,
    willRemoveLabel,
  }: {
    model: string;
    isAdded: boolean;
    isSelected: boolean;
    onToggle: () => void;
    addedLabel: string;
    willRemoveLabel: string;
  }) => (
    <div
      className={`flex items-center gap-2 rounded-md p-2 text-sm transition-colors ${
        isAdded && !isSelected
          ? 'bg-muted/50 text-muted-foreground'
          : isSelected
            ? 'bg-primary/10 border-primary/30 border'
            : 'hover:bg-accent cursor-pointer'
      }`}
    >
      <Checkbox checked={isSelected} onCheckedChange={onToggle} />
      <Tooltip>
        <TooltipTrigger asChild>
          <span className='flex-1 cursor-pointer truncate' onClick={onToggle}>
            {model}
          </span>
        </TooltipTrigger>
        <TooltipContent>
          <p className='max-w-xs break-all'>{model}</p>
        </TooltipContent>
      </Tooltip>
      {isAdded && !isSelected && (
        <Badge variant='secondary' className='shrink-0 text-xs'>
          {addedLabel}
        </Badge>
      )}
      {isAdded && isSelected && (
        <Badge variant='destructive' className='shrink-0 text-xs'>
          {willRemoveLabel}
        </Badge>
      )}
    </div>
  )
);
FetchedModelItem.displayName = 'FetchedModelItem';

// Memoized SupportedModelItem component
const SupportedModelItem = memo(({ model, isManual, onRemove }: { model: string; isManual: boolean; onRemove: () => void }) => (
  <div className='hover:bg-accent flex items-center gap-2 rounded-md p-2 text-sm'>
    <Tooltip>
      <TooltipTrigger asChild>
        <span className='w-0 flex-1 cursor-help truncate'>{model}</span>
      </TooltipTrigger>
      <TooltipContent>
        <p className='max-w-xs break-all'>{model}</p>
      </TooltipContent>
    </Tooltip>
    <ManualModelBadge isManual={isManual} />
    <Button type='button' variant='ghost' size='sm' className='hover:text-destructive h-6 w-6 shrink-0 p-0' onClick={onRemove}>
      <X className='h-3 w-3' />
    </Button>
  </div>
));
SupportedModelItem.displayName = 'SupportedModelItem';

function getDuplicateBaseName(name: string) {
  const match = name.match(duplicateNameRegex);
  if (match?.[1]) {
    return match[1];
  }
  return name;
}

function getNextDuplicateName(name: string, existingNames: Set<string>) {
  const baseName = getDuplicateBaseName(name);
  let i = 1;
  for (;;) {
    const candidate = `${baseName} (${i})`;
    if (!existingNames.has(candidate)) {
      return candidate;
    }
    i++;
  }
}

// Providers that are always OAuth (no third-party API key mode)
const alwaysOAuthProviderKeys = ['antigravity', 'github_copilot', 'xai_subscription'];

function isOfficialCodexChannel(channel: { credentials?: { apiKey?: string } }): boolean {
  try {
    const apiKey = channel.credentials?.apiKey || '';
    const json = JSON.parse(apiKey);
    return !!((json.access_token && json.refresh_token) || (json.tokens?.access_token && json.tokens?.refresh_token));
  } catch {
    return false;
  }
}

function isOfficialClaudeCodeChannel(channel: { credentials?: { apiKey?: string }; baseURL: string }): boolean {
  const apiKey = channel.credentials?.apiKey || '';
  const defaultURL = getDefaultBaseURL('claudecode');
  return apiKey.includes('sk-ant-oat') || apiKey.includes('sk-ant-api03') || channel.baseURL === defaultURL;
}

function extractCodexAuthJSONText(apiKey: string | undefined): string | undefined {
  if (!apiKey) return apiKey;

  try {
    const parsed = JSON.parse(apiKey);
    return parsed?.tokens?.access_token ? apiKey : undefined;
  } catch {
    return undefined;
  }
}

export function ChannelsActionDialog({ currentRow: rowToEdit, duplicateFromRow: rowToCopy, open, onOpenChange, showModelsPanel = false }: Props) {
  const { t } = useTranslation();
  const isEdit = !!rowToEdit;
  const isDuplicate = !!rowToCopy && !isEdit;
  // A directory/detail refresh must not silently become the baseline for an open draft.
  const [initialRow] = useState<Channel | undefined>(rowToEdit || rowToCopy);
  const currentRow = isEdit ? initialRow : undefined;
  const duplicateFromRow = isDuplicate ? initialRow : undefined;
  const createChannel = useCreateChannel();
  const duplicateChannel = useDuplicateChannel();
  const updateChannelSettings = useUpdateChannelSettings();
  const fetchModels = useFetchModels();
  const syncChannelModels = useSyncChannelModels();
  const { data: allChannelNames = [], isSuccess: allChannelNamesLoaded } = useAllChannelNames({ enabled: open && isDuplicate });
  const { data: allTags = [], isLoading: isLoadingTags } = useAllChannelTags();
  const [newModel, setNewModel] = useState('');
  const modelListID = useId();
  const syncedModels = useRef(initialRow?.supportedModels ?? []);
  const [selectedDefaultModels, setSelectedDefaultModels] = useState<string[]>([]);
  const [fetchedModels, setFetchedModels] = useState<string[]>([]);
  const providerRefs = useRef<Record<string, HTMLDivElement | null>>({});
  const modelSourceVersionRef = useRef(0);
  const providerListRef = useRef<HTMLDivElement | null>(null);
  const providerHorizontalScrollRef = useHorizontalScroll<HTMLDivElement>();

  // Expandable panel states
  const [showFetchedModelsPanel, setShowFetchedModelsPanel] = useState(false);
  const [showSupportedModelsPanel, setShowSupportedModelsPanel] = useState(false);
  const [fetchedModelsSearch, setFetchedModelsSearch] = useState('');
  const [supportedModelsSearch, setSupportedModelsSearch] = useState('');
  const [selectedFetchedModels, setSelectedFetchedModels] = useState<string[]>([]);
  const [showNotAddedModelsOnly, setShowNotAddedModelsOnly] = useState(false);
  const [supportedModelsExpanded, setSupportedModelsExpanded] = useState(false);
  const [showClearAllPopover, setShowClearAllPopover] = useState(false);
  const [applyPatternFilter, setApplyPatternFilter] = useState(false);
  const hasAutoSetDuplicateNameRef = useRef(false);
  const [showApiKey, setShowApiKey] = useState(false);
  const [showCommandCodeAuthCookie, setShowCommandCodeAuthCookie] = useState(false);
  const [showApiKeysPanel, setShowApiKeysPanel] = useState(false);
  const [apiKeysSearch, setApiKeysSearch] = useState('');
  const [selectedKeysToRemove, setSelectedKeysToRemove] = useState<Set<string>>(new Set());
  const [confirmRemoveSelectedOpen, setConfirmRemoveSelectedOpen] = useState(false);
  const [confirmRemoveKey, setConfirmRemoveKey] = useState<string | null>(null);
  const [confirmDisableKey, setConfirmDisableKey] = useState<string | null>(null);
  const [authMode, setAuthMode] = useState<'official' | 'auth-json' | 'third-party'>('official');
  const [codexAuthJSONText, setCodexAuthJSONText] = useState('');
  const [xaiSSOToken, setXaiSSOToken] = useState('');
  const [isImportingXAISSO, setIsImportingXAISSO] = useState(false);
  const [patternError, setPatternError] = useState<string | null>(null);

  // Debounced search values for better performance
  const debouncedFetchedModelsSearch = useDebounce(fetchedModelsSearch, 300);
  const debouncedSupportedModelsSearch = useDebounce(supportedModelsSearch, 300);

  // Refs for virtual scrolling
  const fetchedModelsParentRef = useRef<HTMLDivElement>(null);
  const supportedModelsParentRef = useRef<HTMLDivElement>(null);

  const [proxyType, setProxyType] = useState<ProxyType>(() => {
    if (initialRow?.settings?.proxy?.type) {
      return initialRow.settings.proxy.type as ProxyType;
    }
    return ProxyType.ENVIRONMENT;
  });
  const [proxyUrl, setProxyUrl] = useState(() => initialRow?.settings?.proxy?.url || '');
  const [proxyUsername, setProxyUsername] = useState(() => initialRow?.settings?.proxy?.username || '');
  const [proxyPassword, setProxyPassword] = useState(() => initialRow?.settings?.proxy?.password || '');
  // Ordinary proxy credentials are only needed if the user opens that separate preset picker.
  const [proxyPickerOpened, setProxyPickerOpened] = useState(false);
  const proxyDirectory = useProxyPresets(open && !isEdit && proxyType === ProxyType.URL && proxyPickerOpened);
  const proxyPresets = proxyDirectory.data ?? [];
  const selectedProxyPreset = matchingProxyPreset(proxyPresets, proxyUrl, proxyUsername, proxyPassword);
  const [passThroughUserAgent, setPassThroughUserAgent] = useState<boolean | null>(() => {
    return initialRow?.settings?.passThroughUserAgent ?? null;
  });
  const bodyCompatibilityId = useId();
  const savedPassThroughBody = initialRow?.settings?.passThroughBody ?? null;
  const [passThroughBody, setPassThroughBody] = useState(savedPassThroughBody);
  const [retryableStatusCodesText, setRetryableStatusCodesText] = useState(() =>
    formatRetryableStatusCodes(initialRow?.settings?.retryableStatusCodes)
  );
  const [retryableErrorPatternsText, setRetryableErrorPatternsText] = useState(() =>
    formatRetryableErrorPatterns(initialRow?.settings?.retryableErrorPatterns)
  );
  const originalEgress = initialRow?.settings?.axoEgress;
  const originalAccounts = useMemo(() => egressAccountCounts(originalEgress), [originalEgress]);
  const originalChoice = initialEgressAccount(originalAccounts);
  const originalConfig = useMemo(() => channelConfigFromGraphQL(originalEgress?.config), [originalEgress]);
  const [egressConfig, setEgressConfig] = useState(originalConfig);
  const needsAccount = needsEgressAccount(egressConfig);
  const strict = egressConfig.isolation === 'strict';
  // A saved strict source still protects its keys during a not-yet-saved standard edit/copy.
  // The draft directory client cannot prove it is using the account's fixed exit.
  const modelDirectoryBlocked = strict || originalConfig.isolation === 'strict' || (rowToEdit ?? rowToCopy)?.settings?.axoEgress?.config.isolation === 'strict';
  const exits = useChannelExitOptions(open && needsAccount);
  const [standardAccount, setStandardAccount] = useState<EgressAccountChoice>(originalChoice);
  const [strictAccount, setStrictAccount] = useState<EgressAccountChoice>();
  const [exitDraft, setExitDraft] = useState('');
  const [exitSaveRejected, setExitSaveRejected] = useState(false);
  const [selectionScope, setSelectionScope] = useState(exits.selectionScope);
  if (selectionScope !== exits.selectionScope) {
    setSelectionScope(exits.selectionScope);
    setExitDraft('');
    setExitSaveRejected(false);
    setStrictAccount(undefined);
    setStandardAccount(originalChoice);
  }
  const allowAutomaticAccount = !isEdit || !strict || !originalAccounts.size;
  const strictChoice = strictAccount ?? (!allowAutomaticAccount && standardAccount === 0 ? originalChoice : standardAccount);
  const accountChoice = needsAccount ? (strict ? strictChoice : standardAccount) : originalChoice;
  const egressAccountChanged = accountChoice !== originalChoice;
  const egressAccountID = needsAccount && typeof accountChoice === 'number' ? accountChoice : 0;
  const boundAccounts = useMemo(() => accountChoice === originalChoice ? originalAccounts
    : typeof accountChoice === 'number' && accountChoice > 0 ? new Map([[accountChoice, 1]]) : new Map<number, number>(),
  [accountChoice, originalChoice, originalAccounts]);
  const exitFeedback = useMemo(() => fixedExitFeedback(exits.status, exits.data, boundAccounts, exitDraft), [exits.status, exits.data, boundAccounts, exitDraft]);
  const selectedExitURL = strict && exitFeedback === 'selected' ? exitDraft : undefined;
  const configChanged = useMemo(() => JSON.stringify(egressConfig) !== JSON.stringify(originalConfig), [egressConfig, originalConfig]);
  const [templateHeaderOperations, setTemplateHeaderOperations] = useState<OverrideOperation[] | undefined>();
  const [effortDraft, setEffortDraft] = useState<EffortChange>();
  const [adaptiveDraft, setAdaptiveDraft] = useState<AdaptiveChange>();
  const accountOptions = exits.data?.accounts ?? [];
  const missingAccount = egressAccountID > 0 && !accountOptions.some(({ id }) => id === egressAccountID);
  const missingProfile = !!egressConfig.profile_id && (egressConfig.persona === 'claude-code' || egressConfig.persona === 'codex-cli') &&
    !exits.data?.profiles.some(({ id, family }) => id === egressConfig.profile_id && family === egressConfig.persona);
  const invalidDirectoryChoice = (missingAccount && egressAccountChanged) ||
    (missingProfile && (egressConfig.persona !== originalConfig.persona || egressConfig.profile_id !== originalConfig.profile_id));

  // Memoized proxy config for OAuth exchange
  const proxyConfig: ProxyConfig | undefined = useMemo(() => {
    if (proxyType === ProxyType.URL && proxyUrl) {
      return {
        type: proxyType,
        url: proxyUrl,
        ...(proxyUsername && { username: proxyUsername }),
        ...(proxyPassword && { password: proxyPassword }),
      };
    }
    return undefined;
  }, [proxyType, proxyUrl, proxyUsername, proxyPassword]);

  const handleProxyPresetSelect = (presetUrl: string) => {
    const preset = proxyPresets.find((p) => p.url === presetUrl);
    if (preset) {
      setProxyType(ProxyType.URL);
      setProxyUrl(preset.url);
      setProxyUsername(preset.username || '');
      setProxyPassword(preset.password || '');
    }
  };

  // OAuth flows using the reusable hook
  // OAuth credentials are stored in apiKey field as JSON string, not in apiKeys array
  const codexOAuth = useOAuthFlow({
    startFn: codexOAuthStart,
    exchangeFn: codexOAuthExchange,
    proxyConfig,
    onSuccess: (credentials) => {
      form.setValue('credentials.apiKey', credentials);
    },
  });

  const claudecodeOAuth = useOAuthFlow({
    startFn: claudecodeOAuthStart,
    exchangeFn: claudecodeOAuthExchange,
    proxyConfig,
    onSuccess: (credentials) => {
      form.setValue('credentials.apiKey', credentials);
    },
  });

  const xaiOAuth = useOAuthFlow({
    startFn: xaiOAuthStart,
    exchangeFn: xaiOAuthExchange,
    proxyConfig,
    onSuccess: (credentials) => {
      form.setValue('credentials.apiKey', credentials);
    },
  });

  const antigravityOAuth = useOAuthFlow({
    startFn: antigravityOAuthStart,
    exchangeFn: antigravityOAuthExchange,
    proxyConfig,
    onSuccess: (credentials) => {
      form.setValue('credentials.apiKey', credentials);
    },
  });
  const { reset: resetCodexOAuth } = codexOAuth;
  const { reset: resetClaudecodeOAuth } = claudecodeOAuth;
  const { reset: resetXaiOAuth } = xaiOAuth;
  const { reset: resetAntigravityOAuth } = antigravityOAuth;

  // Provider-based selection state
  const [selectedProvider, setSelectedProvider] = useState<string>(() => {
    if (initialRow) {
      return getProviderFromChannelType(initialRow.type) || 'openai';
    }
    return 'openai';
  });
  const [selectedApiFormat, setSelectedApiFormat] = useState<ApiFormat>(() => {
    if (initialRow) {
      return getInitialApiFormatForChannel(
        initialRow.type,
        CHANNEL_CONFIGS[initialRow.type as ChannelType]?.apiFormat || OPENAI_CHAT_COMPLETIONS,
        initialRow.settings?.modelProtocols
      );
    }
    return OPENAI_CHAT_COMPLETIONS;
  });
  const [responsesTransport, setResponsesTransport] = useState<ResponsesTransport>(() => getResponsesTransportFromChannel(initialRow));
  const [useGeminiVertex, setUseGeminiVertex] = useState(() => {
    if (initialRow) {
      return initialRow.type === 'gemini_vertex';
    }
    return false;
  });
  const [useAnthropicAws, setUseAnthropicAws] = useState(() => {
    if (initialRow) {
      return initialRow.type === 'anthropic_aws';
    }
    return false;
  });
  const [useKimiCoding, setUseKimiCoding] = useState(() => {
    if (initialRow) {
      return initialRow.type === 'moonshot_coding';
    }
    return false;
  });

  useEffect(() => {
    if (!initialRow) return;

    const provider = getProviderFromChannelType(initialRow.type) || 'openai';
    setSelectedProvider(provider);
    const apiFormat = getInitialApiFormatForChannel(
      initialRow.type,
      CHANNEL_CONFIGS[initialRow.type as ChannelType]?.apiFormat || OPENAI_CHAT_COMPLETIONS,
      initialRow.settings?.modelProtocols
    );
    setSelectedApiFormat(apiFormat);
    setResponsesTransport(getResponsesTransportFromChannel(initialRow));
    setUseGeminiVertex(initialRow.type === 'gemini_vertex');
    setUseAnthropicAws(initialRow.type === 'anthropic_aws');
    setUseKimiCoding(initialRow.type === 'moonshot_coding');

    // Detect authMode for codex and claudecode
    if (initialRow.type === 'codex') {
      setAuthMode(isOfficialCodexChannel(initialRow) ? 'official' : 'third-party');
      setCodexAuthJSONText(extractCodexAuthJSONText(initialRow.credentials?.apiKey) || '');
    } else if (initialRow.type === 'claudecode') {
      setAuthMode(isOfficialClaudeCodeChannel(initialRow) ? 'official' : 'third-party');
    }
  }, [initialRow]);

  // Cancel and successful submit can close the still-mounted editor without a Radix close event.
  useEffect(() => {
    if (!open) setPassThroughBody(savedPassThroughBody);
  }, [open, savedPassThroughBody]);

  useEffect(() => {
    if (!open) {
      setEffortDraft(undefined);
      setAdaptiveDraft(undefined);
      hasAutoSetDuplicateNameRef.current = false;
      resetCodexOAuth();
      resetClaudecodeOAuth();
      resetAntigravityOAuth();
      resetXaiOAuth();
      setCodexAuthJSONText('');
      setXaiSSOToken('');
    }
  }, [open, resetCodexOAuth, resetClaudecodeOAuth, resetAntigravityOAuth, resetXaiOAuth]);

  useEffect(() => {
    if (!open) {
      setShowApiKey(false);
      setShowCommandCodeAuthCookie(false);
      setShowApiKeysPanel(false);
      setApiKeysSearch('');
      setSelectedKeysToRemove(new Set());
      setConfirmRemoveSelectedOpen(false);
      setConfirmRemoveKey(null);
      setConfirmDisableKey(null);
      setPatternError(null);
      setNewModel('');
      setFetchedModels([]);
      setShowFetchedModelsPanel(false);
      setShowSupportedModelsPanel(false);
      setSelectedDefaultModels([]);
      setFetchedModelsSearch('');
      setSupportedModelsSearch('');
      setSelectedFetchedModels([]);
      setShowNotAddedModelsOnly(false);
      setApplyPatternFilter(false);
      setSupportedModelsExpanded(false);
    }
  }, [open]);

  useEffect(() => {
    if (!open) return;

    const timer = setTimeout(() => {
      const target = providerRefs.current[selectedProvider];
      const container = providerListRef.current;
      if (target && container) {
        const isHorizontal =
          (window.getComputedStyle(container).overflowX === 'auto' ||
            window.getComputedStyle(container).overflowX === 'scroll') &&
          container.scrollWidth > container.clientWidth;
        if (isHorizontal) {
          const targetCenter = target.offsetLeft + target.clientWidth / 2;
          container.scrollLeft = Math.max(0, targetCenter - container.clientWidth / 2);
        } else {
          const targetCenter = target.offsetTop + target.clientHeight / 2;
          container.scrollTop = Math.max(0, targetCenter - container.clientHeight / 2);
        }
      }
    }, 100);

    return () => clearTimeout(timer);
  }, [open, isEdit, selectedProvider]);

  const setProviderListRef = useCallback(
    (el: HTMLDivElement | null) => {
      providerListRef.current = el;
      providerHorizontalScrollRef(el);
    },
    [providerHorizontalScrollRef]
  );

  // Auto-open supported models panel when showModelsPanel is true
  useEffect(() => {
    if (open && showModelsPanel && initialRow && initialRow.supportedModels.length > 0) {
      setShowSupportedModelsPanel(true);
      setShowFetchedModelsPanel(false);
      setShowApiKeysPanel(false);
    }
  }, [open, showModelsPanel, initialRow]);

  // Get available providers (excluding fake types)
  const availableProviders = useMemo(
    () =>
      Object.entries(PROVIDER_CONFIGS)
        .filter(([, config]) => {
          // Filter out providers that only have fake types
          const nonFakeTypes = config.channelTypes.filter((t) => !t.endsWith('_fake'));
          return nonFakeTypes.length > 0;
        })
        .map(([key, config]) => ({
          key,
          label: t(`channels.providers.${key}`),
          icon: config.icon,
          channelTypes: config.channelTypes.filter((t) => !t.endsWith('_fake')),
        })),
    [t]
  );

  // Get available API formats for selected provider
  const availableApiFormats = useMemo(() => {
    return getApiFormatsForProvider(selectedProvider);
  }, [selectedProvider]);

  const availableApiFormatOptions = useMemo<ApiFormatOption[]>(() => {
    if (selectedProvider !== 'openai') return availableApiFormats;

    const options: ApiFormatOption[] = [];
    for (const format of availableApiFormats) {
      options.push(format);
      if (format === OPENAI_RESPONSES) {
        options.push(OPENAI_RESPONSES_WEBSOCKET);
      }
    }
    return options;
  }, [availableApiFormats, selectedProvider]);

  const selectedApiFormatOption: ApiFormatOption =
    selectedApiFormat === OPENAI_RESPONSES && responsesTransport === 'websocket' ? OPENAI_RESPONSES_WEBSOCKET : selectedApiFormat;

  const getApiFormatLabel = useCallback(
    (format: ApiFormat) => {
      return t(`channels.dialogs.fields.apiFormat.formats.${format}`);
    },
    [t]
  );

  // Determine the actual channel type based on provider and API format
  const derivedChannelType = useMemo(() => {
    // If gemini/contents is selected and vertex checkbox is checked, use gemini_vertex
    if (selectedApiFormat === 'gemini/contents' && useGeminiVertex) {
      return 'gemini_vertex';
    }

    // If anthropic/messages is selected, check which variant is selected
    if (selectedApiFormat === 'anthropic/messages') {
      if (useAnthropicAws) return 'anthropic_aws';
      if (useKimiCoding) return 'moonshot_coding';
    }

    return getChannelTypeForApiFormat(selectedProvider, selectedApiFormat) || 'openai';
  }, [selectedProvider, selectedApiFormat, useGeminiVertex, useAnthropicAws, useKimiCoding]);

  const formSchema = isEdit ? updateChannelInputSchema : createChannelInputSchema;

  const form = useForm<z.infer<typeof formSchema>>({
    resolver: zodResolver(formSchema),
    defaultValues:
      isEdit && currentRow
        ? {
            type: currentRow.type,
            baseURL: currentRow.baseURL,
            name: currentRow.name,
            policies: currentRow.policies ?? { stream: 'unlimited' },
            supportedModels: currentRow.supportedModels,
            manualModels: currentRow.manualModels ?? [],
            autoSyncSupportedModels: currentRow.autoSyncSupportedModels,
            autoSyncModelPattern: currentRow.autoSyncModelPattern || '',
            defaultTestModel: currentRow.defaultTestModel,
            tags: currentRow.tags || [],
            remark: currentRow.remark || '',
            credentials: {
              // OAuth 类型的凭据存储在 apiKey 字段，不放入 apiKeys
              apiKey: currentRow.credentials?.apiKey || undefined,
              apiKeys: currentRow.credentials?.apiKeys || [],
              managementApiKey: currentRow.credentials?.managementApiKey || undefined,
              gcp: {
                region: currentRow.credentials?.gcp?.region || '',
                projectID: currentRow.credentials?.gcp?.projectID || '',
                jsonData: currentRow.credentials?.gcp?.jsonData || '',
              },
            },
            settings: currentRow.settings ?? undefined,
          }
        : duplicateFromRow
          ? {
              type: duplicateFromRow.type,
              baseURL: duplicateFromRow.baseURL,
              name: duplicateFromRow.name,
              policies: duplicateFromRow.policies ?? { stream: 'unlimited' },
              supportedModels: duplicateFromRow.supportedModels,
              manualModels: duplicateFromRow.manualModels ?? [],
              autoSyncSupportedModels: duplicateFromRow.autoSyncSupportedModels,
              autoSyncModelPattern: duplicateFromRow.autoSyncModelPattern || '',
              defaultTestModel: duplicateFromRow.defaultTestModel,
              tags: duplicateFromRow.tags || [],
              remark: duplicateFromRow.remark || '',
              settings: duplicateFromRow.settings ?? undefined,
              credentials: {
                // OAuth 类型的凭据存储在 apiKey 字段，不放入 apiKeys
                apiKey: duplicateFromRow.credentials?.apiKey || undefined,
                apiKeys: duplicateFromRow.credentials?.apiKeys || [],
                managementApiKey: duplicateFromRow.credentials?.managementApiKey || undefined,
                gcp: {
                  region: duplicateFromRow.credentials?.gcp?.region || '',
                  projectID: duplicateFromRow.credentials?.gcp?.projectID || '',
                  jsonData: duplicateFromRow.credentials?.gcp?.jsonData || '',
                },
              },
            }
          : {
              type: derivedChannelType,
              baseURL: getDefaultBaseURL(derivedChannelType),
              name: '',
              policies: { stream: 'unlimited' },
              credentials: {
                apiKeys: [],
                managementApiKey: undefined,
                gcp: {
                  region: '',
                  projectID: '',
                  jsonData: '',
                },
              },
              supportedModels: [],
              manualModels: [],
              defaultTestModel: '',
              tags: [],
              remark: '',
              settings: undefined,
            },
  });

  const supportedModels = form.watch('supportedModels') ?? [];
  const manualModels = form.watch('manualModels') ?? [];
  const defaultChoices = useMemo(() => modelOptions(supportedModels), [supportedModels]);
  const setModelSelection = useCallback((models: string[], manual?: string[]) => {
    const previous = form.getValues('supportedModels') ?? [];
    const current = form.getValues('defaultTestModel');
    form.setValue('supportedModels', models, { shouldDirty: true });
    if (manual) form.setValue('manualModels', manual, { shouldDirty: true });
    // Only replace a default removed by this edit. Preserve an unlisted saved ID verbatim.
    if (!current || (previous.includes(current) && !models.includes(current))) {
      form.setValue('defaultTestModel', models[0] ?? '', { shouldDirty: true });
    }
    setSelectedDefaultModels((pending) => pending.length ? pending.filter((id) => !models.includes(id)) : pending);
    setSelectedFetchedModels((pending) => pending.length ? pending.filter((id) => previous.includes(id) === models.includes(id)) : pending);
  }, [form]);

  const apiKeys = form.watch('credentials.apiKeys');
  const apiKeysCount = useMemo(() => (apiKeys || []).filter((k) => k.trim().length > 0).length, [apiKeys]);
  const singleKey = form.watch('credentials.apiKey');
  const hasNewCredential = !!initialRow && ((apiKeys ?? []).some((key) => key.trim() && !initialRow.credentials?.apiKeys?.includes(key.trim())) ||
    (!!singleKey && singleKey !== initialRow.credentials?.apiKey));
  const noBindableCredential = !apiKeysCount && !singleKey?.trim() && !(isEdit && initialRow?.credentials?.oauth);
  const ambiguousNewKey = strict && accountChoice === 'keep' && hasNewCredential;
  const strictChange = strict && (!isEdit || configChanged || egressAccountChanged || hasNewCredential || !!selectedExitURL);
  const exitBlocked = invalidDirectoryChoice || (strictChange && (noBindableCredential || ambiguousNewKey || (exitFeedback !== 'selected' && exitFeedback !== 'inherited')));
  const isSubmitting = createChannel.isPending || duplicateChannel.isPending || updateChannelSettings.isPending;

  // Only the saved, unchanged ordinary route can authorize a separate account write. In particular,
  // the single-account projection of a draft rebind is not evidence about the saved channel.
  const savedBindings = originalEgress?.bindings;
  const channelID = rowToEdit && extractNumberIDAsNumber(rowToEdit.id);
  const canMaintainExit = open && !rowToCopy && !showModelsPanel && !!currentRow && !!rowToEdit && rowToEdit.id === currentRow.id &&
    (rowToEdit.status === 'enabled' || rowToEdit.status === 'disabled') && originalEgress?.config.persona === 'none' &&
    originalConfig.isolation === 'strict' && !configChanged && !templateHeaderOperations && !egressAccountChanged &&
    originalAccounts.size === 1 && typeof originalChoice === 'number' && originalChoice > 0 && !!savedBindings?.length &&
    savedBindings.length === originalAccounts.get(originalChoice) && savedBindings.length === (currentRow.credentials?.oauth ? 1 :
      apiKeysCount + Number(!!singleKey?.trim() && !apiKeys?.includes(singleKey))) && sameEgressSnapshot(originalEgress, rowToEdit.settings?.axoEgress) &&
    !noBindableCredential && !form.formState.dirtyFields.credentials && (singleKey ?? '') === (currentRow.credentials?.apiKey ?? '') &&
    (apiKeys?.length ?? 0) === (currentRow.credentials?.apiKeys?.length ?? 0) && !apiKeys?.some((key, i) => key !== currentRow.credentials?.apiKeys?.[i]);

  const { data: disabledKeys = [], isFetching: isFetchingDisabledKeys } = useChannelDisabledAPIKeys(currentRow?.id || '', {
    enabled: isEdit && !!currentRow?.id && showApiKeysPanel,
  });

  const disabledKeySet = useMemo(() => new Set(disabledKeys.map((dk) => dk.key)), [disabledKeys]);

  // Keys that exist in the backend (used to hide disable/enable button for unsaved new keys)
  const savedAPIKeySet = useMemo(
    () => new Set((currentRow?.credentials?.apiKeys || []).filter((k) => k.trim().length > 0)),
    [currentRow?.credentials?.apiKeys]
  );

  const disableAPIKey = useDisableChannelAPIKey();
  const enableAPIKey = useEnableChannelAPIKey();

  useEffect(() => {
    if (!open || !isDuplicate || !duplicateFromRow) return;
    if (!allChannelNamesLoaded) return;
    if (hasAutoSetDuplicateNameRef.current) return;

    const currentName = form.getValues('name');
    if (currentName !== duplicateFromRow.name) {
      return;
    }

    const nextName = getNextDuplicateName(duplicateFromRow.name, new Set(allChannelNames));
    form.setValue('name', nextName);
    hasAutoSetDuplicateNameRef.current = true;
  }, [open, isDuplicate, duplicateFromRow, allChannelNamesLoaded, allChannelNames, form]);
  const selectedType = form.watch('type') as ChannelType | undefined;
  const watchedAutoSync = form.watch('autoSyncSupportedModels');
  const watchedAutoSyncPattern = form.watch('autoSyncModelPattern');

  const activeChannelType = selectedType || derivedChannelType;
  const isCodexType = activeChannelType === 'codex';
  const isAntigravityType = activeChannelType === 'antigravity';
  const isClineType = activeChannelType === 'cline';
  const isClaudeCodeType = activeChannelType === 'claudecode';
  const isCopilotType = activeChannelType === 'github_copilot';
  const isXAISubscriptionType = activeChannelType === 'xai_subscription';
  const isZenmuxType = ['zenmux', 'zenmux_responses', 'zenmux_anthropic', 'zenmux_gemini'].includes(activeChannelType);
  const isCommandCodeType = activeChannelType === 'commandcode' || activeChannelType === 'commandcode_anthropic';

  // OAuth providers cannot have their provider/API format changed during edit.
  // Derived from currentRow credentials so it stays stable across re-renders
  // and is not affected by mutable authMode state.
  const isOAuthChannel = useMemo(() => {
    if (!isEdit || !currentRow) return false;
    if (alwaysOAuthProviderKeys.includes(currentRow.type)) return true;
    if (currentRow.type === 'codex') return isOfficialCodexChannel(currentRow);
    if (currentRow.type === 'claudecode') return isOfficialClaudeCodeChannel(currentRow);
    return false;
  }, [isEdit, currentRow]);

  const initialFormat = initialRow
    ? getInitialApiFormatForChannel(initialRow.type, CHANNEL_CONFIGS[initialRow.type].apiFormat, initialRow.settings?.modelProtocols)
    : OPENAI_CHAT_COMPLETIONS;
  const effortType = isEdit ? activeChannelType : derivedChannelType;
  const effortBaseURL = form.watch('baseURL');
  // Only offer opt-in for a route the server assessed. A changed destination or credential
  // must be saved and read back before enabling recovery; never infer it from a provider name.
  const nativeTurnRecoverySupported = !!initialRow && initialRow.type === effortType && initialRow.baseURL === effortBaseURL &&
    responsesTransport === 'http' && !hasNewCredential && !noBindableCredential &&
    (effortType === 'openai_responses' || (!!initialRow.nativeTurnRecoveryAvailable && !needsAccount));
  const newRecoveryChoiceBlocked = !!egressConfig.native_turn_recovery && !nativeTurnRecoverySupported &&
    !(isEdit && originalConfig.native_turn_recovery);

  const directoryKey = singleKey || apiKeys?.find((key) => key.trim())?.trim();
  // Invalidate only transient model choices; configured supported models stay
  // intact when the provider, protocol, endpoint or edited channel changes.
  useEffect(() => {
    modelSourceVersionRef.current += 1;
    setSelectedDefaultModels([]);
    setSelectedFetchedModels([]);
    setFetchedModels([]);
    setShowFetchedModelsPanel(false);
    setFetchedModelsSearch('');
    setShowNotAddedModelsOnly(false);
    setApplyPatternFilter(false);
    return () => {
      modelSourceVersionRef.current += 1;
    };
  }, [open, initialRow?.id, selectedProvider, selectedType, selectedApiFormat, responsesTransport, effortBaseURL, directoryKey, modelDirectoryBlocked]);

  const effortCapability = useMemo(() => {
    const protocols = initialRow?.settings?.modelProtocols;
    return getReasoningEffortCapability({
      channelType: effortType,
      apiFormat: selectedApiFormat,
      supportedModels,
      autoSyncSupportedModels: watchedAutoSync,
      modelMappings: initialRow?.settings?.modelMappings,
      modelProtocols: editorProtocolPatch(initialRow, protocols, initialFormat, selectedApiFormat, supportedModels).modelProtocols ?? protocols,
      endpoints: initialRow?.endpoints,
      defaultEndpoints: initialRow?.type === effortType ? initialRow.defaultEndpoints : undefined,
      baseURL: effortBaseURL,
    });
  }, [effortType, selectedApiFormat, supportedModels, watchedAutoSync, initialRow, initialFormat, effortBaseURL]);
  const effortSetting = useMemo(() => inspectReasoningEffort(initialRow?.settings, effortCapability), [initialRow, effortCapability]);
  // Drop an incompatible pending choice instead of translating it onto a new wire path.
  const previousLevel = effortSetting.kind === 'fixed' ? effortSetting.level : null;
  const effortChange = effortDraft && (effortSetting.kind === 'fixed' || effortSetting.kind === 'inherit') &&
    effortDraft.path === effortCapability.path && effortDraft.previous === previousLevel &&
    (effortDraft.next === null || effortCapability.levels.includes(effortDraft.next)) ? effortDraft : undefined;
  useEffect(() => {
    if (effortDraft && !effortChange) setEffortDraft(undefined);
  }, [effortDraft, effortChange]);
  const chooseEffort = (next: string | null) => {
    if (!effortCapability.path || (effortSetting.kind !== 'inherit' && effortSetting.kind !== 'fixed')) return;
    setEffortDraft(next === previousLevel ? undefined : { path: effortCapability.path, previous: previousLevel, next });
  };
  const adaptiveSetting = useMemo(() => inspectAdaptiveThinking(initialRow?.settings, effortCapability), [initialRow, effortCapability]);
  const adaptiveChange = adaptiveDraft && (adaptiveSetting.kind === 'on' || adaptiveSetting.kind === 'off') &&
    adaptiveDraft.previous === (adaptiveSetting.kind === 'on') ? adaptiveDraft : undefined;
  useEffect(() => {
    if (adaptiveDraft && !adaptiveChange) setAdaptiveDraft(undefined);
  }, [adaptiveDraft, adaptiveChange]);
  const chooseAdaptive = (next: boolean) => {
    if (adaptiveSetting.kind !== 'on' && adaptiveSetting.kind !== 'off') return;
    const previous = adaptiveSetting.kind === 'on';
    setAdaptiveDraft(next === previous ? undefined : { previous, next });
  };

  const wrapUnsupported = useCallback(
    (enabled: boolean, children: React.ReactNode, wrapperClassName: string) => {
      if (!enabled) return children;
      return (
        <Tooltip>
          <TooltipTrigger asChild>
            <span className={wrapperClassName}>{children}</span>
          </TooltipTrigger>
          <TooltipContent>
            <p>{t('channels.dialogs.fields.unsupported')}</p>
          </TooltipContent>
        </Tooltip>
      );
    },
    [t]
  );

  const baseURLPlaceholder = useMemo(() => {
    const currentType = selectedType || derivedChannelType;
    if (selectedApiFormat === OPENAI_RESPONSES && responsesTransport === 'websocket') {
      const websocketBaseURL = getResponsesWebSocketBaseURL(currentType);
      if (websocketBaseURL) {
        return websocketBaseURL;
      }
    }
    const defaultURL = getDefaultBaseURL(currentType);
    if (defaultURL) {
      return defaultURL;
    }
    return t('channels.dialogs.fields.baseURL.placeholder');
  }, [selectedType, derivedChannelType, selectedApiFormat, responsesTransport, t]);

  // Sync form type when provider or API format changes
  const handleProviderChange = useCallback(
    (provider: string) => {
      if (isOAuthChannel) return;
      if (isEdit && alwaysOAuthProviderKeys.includes(provider)) return;
      setSelectedProvider(provider);
      setAuthMode(isEdit && ['codex', 'claudecode'].includes(provider) ? 'third-party' : 'official');

      if (provider !== 'gemini') {
        setUseGeminiVertex(false);
      }
      if (provider !== 'anthropic') {
        setUseAnthropicAws(false);
      }
      if (provider !== 'moonshot') {
        setUseKimiCoding(false);
      }

      if (provider === 'codex') {
        setSelectedApiFormat(OPENAI_RESPONSES);
        form.setValue('type', 'codex');
        if (!isEdit) {
          const baseURL = responsesTransport === 'websocket' ? getResponsesWebSocketBaseURL('codex') : getDefaultBaseURL('codex');
          if (baseURL) {
            form.setValue('baseURL', baseURL, { shouldDirty: true });
          }
        }
        return;
      }

      if (provider === 'xai_subscription') {
        setSelectedApiFormat(OPENAI_RESPONSES);
        setResponsesTransport('http');
        form.setValue('type', 'xai_subscription');
        if (!isEdit) {
          const baseURL = getDefaultBaseURL('xai_subscription');
          if (baseURL) {
            form.setValue('baseURL', baseURL, { shouldDirty: true });
          }
        }
        return;
      }

      if (provider === 'antigravity') {
        setSelectedApiFormat(GEMINI_CONTENTS);
        form.setValue('type', 'antigravity');
        if (!isEdit) {
          // Set default Base URL only if empty
          const baseURL = getDefaultBaseURL('antigravity');
          const currentURL = form.getValues('baseURL');
          if (baseURL && !isDuplicate && (!currentURL || currentURL === '')) {
            form.setValue('baseURL', baseURL);
          }
        }
        return;
      }

      const formats = getApiFormatsForProvider(provider);
      const currentFormat = selectedApiFormat;
      let newFormat = currentFormat;

      if (!formats.includes(currentFormat)) {
        newFormat = formats[0] || 'openai/chat_completions';
      }

      setSelectedApiFormat(newFormat);
      const newChannelType =
        provider === 'gemini' && newFormat === 'gemini/contents' && useGeminiVertex
          ? 'gemini_vertex'
          : provider === 'anthropic' && newFormat === 'anthropic/messages' && useAnthropicAws
            ? 'anthropic_aws'
            : provider === 'moonshot' && newFormat === 'anthropic/messages' && useKimiCoding
              ? 'moonshot_coding'
              : getChannelTypeForApiFormat(provider, newFormat);
      if (newChannelType) {
        form.setValue('type', newChannelType);
        if (!isEdit && !isDuplicate && !form.getFieldState('baseURL').isDirty) {
          const baseURL = getDefaultBaseURL(newChannelType);
          if (baseURL) form.resetField('baseURL', { defaultValue: baseURL });
        }
      }
    },
    [form, useGeminiVertex, useAnthropicAws, useKimiCoding, isDuplicate, isEdit, selectedApiFormat, isOAuthChannel, responsesTransport]
  );

  const handleApiFormatChange = useCallback(
    (formatOption: ApiFormatOption) => {
      if (isOAuthChannel || !formatOption) return;
      if (selectedProvider === 'codex' || selectedProvider === 'antigravity') return;

      const format = formatOption === OPENAI_RESPONSES_WEBSOCKET ? OPENAI_RESPONSES : formatOption;
      const nextResponsesTransport = formatOption === OPENAI_RESPONSES_WEBSOCKET ? 'websocket' : 'http';

      setSelectedApiFormat(format);
      setResponsesTransport(nextResponsesTransport);

      // Reset vertex checkbox if not gemini/contents
      if (format !== 'gemini/contents') {
        setUseGeminiVertex(false);
      }
      // Reset anthropic/kimi checkboxes if not anthropic/messages
      if (format !== 'anthropic/messages') {
        setUseAnthropicAws(false);
        setUseKimiCoding(false);
      }

      const channelTypeFromFormat = getChannelTypeForApiFormat(selectedProvider, format);
      const newChannelType =
        format === 'gemini/contents' && useGeminiVertex
          ? 'gemini_vertex'
          : format === 'anthropic/messages' && useAnthropicAws
            ? 'anthropic_aws'
            : format === 'anthropic/messages' && useKimiCoding
              ? 'moonshot_coding'
              : channelTypeFromFormat;
      if (newChannelType) {
        form.setValue('type', newChannelType);

        if (!isEdit) {
          const baseURLFieldState = form.getFieldState('baseURL', form.formState);
          if (nextResponsesTransport === 'websocket' && !baseURLFieldState.isDirty && !isDuplicate) {
            const baseURL = getResponsesWebSocketBaseURL(newChannelType);
            if (baseURL) {
              form.resetField('baseURL', { defaultValue: baseURL });
            }
          } else if (!baseURLFieldState.isDirty && !isDuplicate) {
            const baseURL = getDefaultBaseURL(newChannelType);
            if (baseURL) {
              form.resetField('baseURL', { defaultValue: baseURL });
            }
          }
        }
      }
    },
    [selectedProvider, form, useGeminiVertex, useAnthropicAws, useKimiCoding, isDuplicate, isEdit, isOAuthChannel]
  );

  const handleResponsesTransportChange = useCallback(
    (transport: ResponsesTransport) => {
      if (isOAuthChannel && selectedProvider !== 'codex') return;
      setResponsesTransport(transport);

      const channelType = selectedProvider === 'codex' ? 'codex' : selectedType || derivedChannelType;
      // Third-party Codex channels use custom endpoints — don't overwrite them on transport switch
      if (isCodexType && authMode === 'third-party') return;
      const baseURL = transport === 'websocket' ? getResponsesWebSocketBaseURL(channelType) : getDefaultBaseURL(channelType);
      if (baseURL) {
        form.setValue('baseURL', baseURL, { shouldDirty: true });
      }
    },
    [authMode, derivedChannelType, form, isCodexType, isOAuthChannel, selectedProvider, selectedType]
  );

  const handleGeminiVertexChange = useCallback(
    (checked: boolean) => {
      if (isOAuthChannel) return;
      setUseGeminiVertex(checked);

      if (selectedApiFormat === 'gemini/contents') {
        const newChannelType = checked ? 'gemini_vertex' : 'gemini';
        form.setValue('type', newChannelType);

        if (!isEdit) {
          const baseURLFieldState = form.getFieldState('baseURL', form.formState);
          if (!baseURLFieldState.isDirty && !isDuplicate) {
            const baseURL = getDefaultBaseURL(newChannelType);
            if (baseURL) {
              form.resetField('baseURL', { defaultValue: baseURL });
            }
          }
        }
      }
    },
    [selectedApiFormat, form, isDuplicate, isEdit, isOAuthChannel]
  );

  const handleAnthropicAwsChange = useCallback(
    (checked: boolean) => {
      if (isOAuthChannel) return;
      setUseAnthropicAws(checked);

      if (selectedApiFormat === 'anthropic/messages') {
        const newChannelType = checked ? 'anthropic_aws' : 'anthropic';
        form.setValue('type', newChannelType);

        if (!isEdit) {
          const baseURLFieldState = form.getFieldState('baseURL', form.formState);
          if (!baseURLFieldState.isDirty && !isDuplicate) {
            const baseURL = getDefaultBaseURL(newChannelType);
            if (baseURL) {
              form.resetField('baseURL', { defaultValue: baseURL });
            }
          }
        }
      }
    },
    [selectedApiFormat, form, isDuplicate, isEdit, isOAuthChannel]
  );

  const handleKimiCodingChange = useCallback(
    (checked: boolean) => {
      if (isOAuthChannel) return;
      setUseKimiCoding(checked);

      if (selectedApiFormat === 'anthropic/messages') {
        const newChannelType = checked ? 'moonshot_coding' : 'moonshot_anthropic';
        form.setValue('type', newChannelType);

        if (!isEdit) {
          const baseURLFieldState = form.getFieldState('baseURL', form.formState);
          if (!baseURLFieldState.isDirty && !isDuplicate) {
            const baseURL = getDefaultBaseURL(newChannelType);
            if (baseURL) {
              form.resetField('baseURL', { defaultValue: baseURL });
            }
          }
        }
      }
    },
    [selectedApiFormat, form, isDuplicate, isEdit, isOAuthChannel]
  );

  // The Command Code quota cookie only exists on Command Code channel types.
  // Reset the reveal state as soon as the active type leaves the two types.
  useEffect(() => {
    if (!isCommandCodeType) {
      setShowCommandCodeAuthCookie(false);
    }
  }, [isCommandCodeType]);

  useEffect(() => {
    if (isEdit || isDuplicate) return;

    if (!isCodexType) {
      resetCodexOAuth();
    }
    if (selectedProvider !== 'claudecode') {
      resetClaudecodeOAuth();
    }
    if (selectedProvider !== 'antigravity') {
      resetAntigravityOAuth();
    }
    if (selectedProvider !== 'xai_subscription') {
      resetXaiOAuth();
      setXaiSSOToken('');
    }

    const providerToChannelType: Partial<Record<string, ChannelType>> = {
      claudecode: authMode === 'official' ? 'claudecode' : undefined,
      codex: authMode === 'official' || authMode === 'auth-json' ? 'codex' : undefined,
      antigravity: 'antigravity',
      xai_subscription: 'xai_subscription',
    };

    const channelTypeForURL: ChannelType | undefined = providerToChannelType[selectedProvider];

    if (channelTypeForURL) {
      const baseURL =
        channelTypeForURL === 'codex' && responsesTransport === 'websocket'
          ? getResponsesWebSocketBaseURL(channelTypeForURL)
          : getDefaultBaseURL(channelTypeForURL);
      if (baseURL) {
        // Use setValue instead of resetField to avoid infinite loop
        const currentURL = form.getValues('baseURL');
        if (!currentURL || currentURL !== baseURL) {
          form.setValue('baseURL', baseURL);
        }
      }
    }
  }, [
    isEdit,
    isDuplicate,
    isCodexType,
    selectedProvider,
    authMode,
    form,
    resetCodexOAuth,
    resetClaudecodeOAuth,
    resetAntigravityOAuth,
    resetXaiOAuth,
    responsesTransport,
  ]);


  const renderOAuthSection = useCallback(
    (oauth: ReturnType<typeof useOAuthFlow>, description: string) => (
      <div className='mt-3 space-y-2'>
        <div className='rounded-md border p-3'>
          <div className='flex flex-wrap items-center gap-2'>
            <Button type='button' variant='secondary' onClick={oauth.start} disabled={oauth.isStarting}>
              {oauth.isStarting ? t('channels.dialogs.oauth.buttons.starting') : t('channels.dialogs.oauth.buttons.startOAuth')}
            </Button>
            {oauth.authUrl && (
              <Button type='button' variant='ghost' onClick={() => window.open(oauth.authUrl || '', '_blank', 'noopener,noreferrer')}>
                {t('channels.dialogs.oauth.buttons.openOAuthLink')}
              </Button>
            )}
          </div>

          {oauth.authUrl && (
            <div className='mt-3 space-y-2'>
              <FormLabel className='text-sm font-medium'>{t('channels.dialogs.oauth.labels.authorizationUrl')}</FormLabel>
              <Textarea
                value={oauth.authUrl}
                readOnly
                className='min-h-[60px] resize-none font-mono text-xs'
                placeholder={t('channels.dialogs.oauth.placeholders.authorizationUrl')}
              />
            </div>
          )}

          <div className='mt-3 space-y-2'>
            <FormLabel className='text-sm font-medium'>{t('channels.dialogs.oauth.labels.callbackUrl')}</FormLabel>
            <Textarea
              value={oauth.callbackUrl}
              onChange={(e) => oauth.setCallbackUrl(e.target.value)}
              placeholder={t('channels.dialogs.oauth.placeholders.callbackUrl')}
              className='min-h-[80px] resize-y font-mono text-xs'
            />
            <Button type='button' onClick={oauth.exchange} disabled={oauth.isExchanging || !oauth.sessionId}>
              {oauth.isExchanging
                ? t('channels.dialogs.oauth.buttons.exchanging')
                : t('channels.dialogs.oauth.buttons.exchangeAndFillApiKey')}
            </Button>
          </div>

          <p className='mt-2 text-xs text-amber-600 dark:text-amber-400'>{t('channels.dialogs.proxy.oauthHint')}</p>
          <p className='text-muted-foreground mt-2 text-xs'>{description}</p>
        </div>
      </div>
    ),
    [t]
  );

  const applyXAISSO = useCallback(async () => {
    const token = xaiSSOToken.trim();
    if (!token) {
      toast.error(t('channels.dialogs.xaiSso.errors.required'));
      return;
    }

    setIsImportingXAISSO(true);
    try {
      const result = await xaiDecodeSSO({
        sso_token: token,
        ...(proxyConfig ? { proxy: proxyConfig } : {}),
      });
      form.setValue('credentials.apiKey', result.credentials, {
        shouldDirty: true,
        shouldTouch: true,
        shouldValidate: true,
      });
      setXaiSSOToken('');
      toast.success(t('channels.dialogs.xaiSso.messages.imported'));
    } catch (error) {
      toast.error(error instanceof Error ? error.message : String(error));
    } finally {
      setIsImportingXAISSO(false);
    }
  }, [form, proxyConfig, t, xaiSSOToken]);

  const applyCodexAuthJSON = useCallback(async () => {
    try {
      const result = await codexDecodeAuthJSON({ auth_json: codexAuthJSONText });
      form.setValue('credentials.apiKey', result.credentials, {
        shouldDirty: true,
        shouldTouch: true,
        shouldValidate: true,
      });
      toast.success(t('channels.dialogs.codexAuthJson.messages.applied'));
    } catch {
      toast.error(t('channels.dialogs.codexAuthJson.messages.invalid'));
    }
  }, [codexAuthJSONText, form, t]);

  const onSubmit = async (values: z.infer<typeof formSchema>) => {
    if (!supportedModels.length) {
      toast.error(t('channels.messages.addAtLeastOneModel'));
      return;
    }
    if (newModel.trim()) {
      toast.warning(`${t('channels.dialogs.fields.supportedModels.label')} · ${t('channels.dialogs.buttons.add')}`);
      return;
    }
    if (selectedDefaultModels.length) {
      toast.warning(t('channels.dialogs.buttons.addSelected'));
      return;
    }
    if (selectedFetchedModels.length) {
      setShowFetchedModelsPanel(true);
      setShowSupportedModelsPanel(false);
      setShowApiKeysPanel(false);
      toast.error(t('channels.messages.modelsNotConfirmed'));
      return;
    }

    if (exitBlocked) {
      toast.error(t(`channels.fixedExit.${invalidDirectoryChoice ? 'removedOption' : noBindableCredential ? 'noCredential' : ambiguousNewKey ? 'chooseAccountForKeys' : exitFeedback}`));
      return;
    }
    if (newRecoveryChoiceBlocked) {
      toast.error(t('axoEgress.channel.nativeTurnRecoveryInactive'));
      return;
    }

    setExitSaveRejected(false);
    try {
      if (values.credentials?.apiKeys) {
        values.credentials.apiKeys = [
          ...new Set(values.credentials.apiKeys.map((key) => key.trim()).filter((key) => key.length > 0)),
        ];
      }

      const retryableStatusCodes = parseRetryableStatusCodesInput(retryableStatusCodesText);
      if (retryableStatusCodes === null) {
        toast.error(t('channels.dialogs.retryableStatusCodes.validation'));
        return;
      }

      const retryableErrorPatterns = parseRetryableErrorPatternsInput(retryableErrorPatternsText);
      if (retryableErrorPatterns === null) {
        toast.error(t('channels.dialogs.retryableErrorPatterns.validation'));
        return;
      }

      const dataWithModels = { ...values, type: isEdit ? values.type : derivedChannelType };
      // The Command Code quota cookie is a browser-session credential that only
      // belongs on Command Code channels. Never let a duplicate/type-switch
      // flow attach it to an unrelated channel type. Clearing it explicitly
      // sends providerQuota: null so the backend removes the stored cookie.
      const isCommandCodeSubmit =
        dataWithModels.type === 'commandcode' || dataWithModels.type === 'commandcode_anthropic';
      const commandCodeAuthCookie = isCommandCodeSubmit
        ? values.settings?.providerQuota?.commandCode?.authCookie?.trim()
        : undefined;
      // The only `settings` field edited through RHF is the quota cookie. Copy
      // opaque operations from the full source snapshot, not a parsed form value.
      const sourceSettings = initialRow?.settings ?? values.settings;
      const settingsForSubmit = sourceSettings
        ? { ...sourceSettings, providerQuota: isCommandCodeSubmit && commandCodeAuthCookie ? values.settings?.providerQuota : null }
        : undefined;

      const shouldUseProtocolDefaultBaseURL =
        (isCodexType && (authMode === 'official' || authMode === 'auth-json')) ||
        (isClaudeCodeType && authMode === 'official' && !isDuplicate) ||
        isXAISubscriptionType;
      if (shouldUseProtocolDefaultBaseURL) {
        const currentType = selectedType || derivedChannelType;
        const baseURL =
          isCodexType && responsesTransport === 'websocket' ? getResponsesWebSocketBaseURL('codex') : getDefaultBaseURL(currentType);
        if (baseURL) {
          dataWithModels.baseURL = baseURL;
        }
      }

      if (selectedApiFormat === OPENAI_RESPONSES && !baseURLMatchesResponsesTransport(dataWithModels.baseURL, responsesTransport)) {
        form.setError('baseURL', {
          type: 'manual',
          message: t(getResponsesTransportBaseURLError(responsesTransport)),
        });
        return;
      }

      if (egressConfig.persona === 'headers' && !egressConfig.header_template_id) {
        toast.error(t('channels.dialogs.egress.templateRequired'));
        return;
      }
      // A chosen header template contributes only its header operations. The
      // snapshot is merged with stored headers; body and all other settings are
      // untouched. Not choosing a template keeps the existing header snapshot.
      if (isEdit && currentRow) {
        const before = currentRow.settings;

        const updateInput = {
          ...dataWithModels,
          ...(isOAuthChannel ? { type: currentRow.type } : {}),
        } as z.infer<typeof updateChannelInputSchema>;
        delete updateInput.settings;

        const finalChannelType = updateInput.type || currentRow.type;
        const keepsManagementApiKey = [
          'zenmux',
          'zenmux_responses',
          'zenmux_anthropic',
          'zenmux_gemini',
        ].includes(finalChannelType);
        if (!keepsManagementApiKey && updateInput.credentials) {
          delete updateInput.credentials.managementApiKey;
        }


        const apiKey = values.credentials?.apiKey || '';
        const hasApiKey = apiKey.trim().length > 0;
        const apiKeys = values.credentials?.apiKeys || [];
        const hasApiKeys = apiKeys.length > 0 && apiKeys.some((k) => k.trim() !== '');
        const hasManagementApiKey = (values.credentials?.managementApiKey || '').trim().length > 0;
        const hasGcpCredentials =
          values.credentials?.gcp?.region &&
          values.credentials.gcp.region.trim() !== '' &&
          values.credentials?.gcp?.projectID &&
          values.credentials.gcp.projectID.trim() !== '' &&
          values.credentials?.gcp?.jsonData &&
          values.credentials.gcp.jsonData.trim() !== '';

        if (!hasApiKey && !hasApiKeys && !hasManagementApiKey && !hasGcpCredentials) {
          delete updateInput.credentials;
        }

        const credentialsChanged = Boolean(updateInput.credentials) && (
          (updateInput.credentials?.apiKey ?? '') !== (currentRow.credentials?.apiKey ?? '') ||
          JSON.stringify(updateInput.credentials?.apiKeys ?? []) !== JSON.stringify(currentRow.credentials?.apiKeys ?? [])
        );
        if (!credentialsChanged && finalChannelType === currentRow.type &&
          (updateInput.credentials?.managementApiKey ?? '') === (currentRow.credentials?.managementApiKey ?? '') &&
          (updateInput.credentials?.gcp?.region ?? '') === (currentRow.credentials?.gcp?.region ?? '') &&
          (updateInput.credentials?.gcp?.projectID ?? '') === (currentRow.credentials?.gcp?.projectID ?? '') &&
          (updateInput.credentials?.gcp?.jsonData ?? '') === (currentRow.credentials?.gcp?.jsonData ?? '')) {
          // In particular, don't replay an OAuth credential after it may have refreshed.
          delete updateInput.credentials;
        }
        // Sending unchanged model/type fields triggers backend protocol cleanup even on
        // a name-only edit. Let the server retain them (and its raw settings) instead.
        if (updateInput.type === currentRow.type) delete updateInput.type;
        if (updateInput.baseURL === currentRow.baseURL) delete updateInput.baseURL;
        if (supportedModels.length === syncedModels.current.length && supportedModels.every((m, i) => m === syncedModels.current[i])) {
          delete updateInput.supportedModels;
        }
        // Saving an exit or a name must not replay unrelated fields over a newer edit.
        const originalFields = {
          name: currentRow.name, policies: currentRow.policies ?? { stream: 'unlimited' },
          autoSyncSupportedModels: currentRow.autoSyncSupportedModels, autoSyncModelPattern: currentRow.autoSyncModelPattern ?? '',
          manualModels: currentRow.manualModels ?? [], tags: currentRow.tags ?? [], defaultTestModel: currentRow.defaultTestModel,
          remark: currentRow.remark ?? '',
        };
        for (const key of Object.keys(originalFields) as Array<keyof typeof originalFields>) {
          if (JSON.stringify(updateInput[key]) === JSON.stringify(originalFields[key])) delete updateInput[key];
        }
        const egressChanged = configChanged || egressAccountChanged || (credentialsChanged && egressAccountID > 0) || !!selectedExitURL;
        await updateChannelSettings.mutateAsync({
          id: currentRow.id,
          input: updateInput,
          patch: (latest) => {
            if (updateInput.credentials && JSON.stringify(currentRow.credentials) !== JSON.stringify(latest.credentials)) {
              throw new Error(t('channels.dialogs.egress.conflict'));
            }
            if (egressConfig.native_turn_recovery && !originalConfig.native_turn_recovery &&
              ((!latest.nativeTurnRecoveryAvailable && latest.type !== 'openai_responses') || latest.type !== currentRow.type || latest.baseURL !== currentRow.baseURL ||
                JSON.stringify(latest.endpoints) !== JSON.stringify(currentRow.endpoints) ||
                JSON.stringify(latest.credentials) !== JSON.stringify(currentRow.credentials))) {
              throw new Error(t('channels.dialogs.egress.conflict'));
            }
            const patch = channelEditorSettingsPatch(currentRow, latest, initialFormat, {
              apiFormat: selectedApiFormat, type: finalChannelType, baseURL: dataWithModels.baseURL ?? latest.baseURL,
              supportedModels, autoSyncSupportedModels: values.autoSyncSupportedModels ?? latest.autoSyncSupportedModels,
              passThroughUserAgent, passThroughBody, effort: effortChange, adaptive: adaptiveChange,
              retryableStatusCodes: retryableStatusCodesText !== formatRetryableStatusCodes(before?.retryableStatusCodes) ? retryableStatusCodes : undefined,
              retryableErrorPatterns: retryableErrorPatternsText !== formatRetryableErrorPatterns(before?.retryableErrorPatterns) ? retryableErrorPatterns : undefined,
              providerQuota: JSON.stringify(settingsForSubmit?.providerQuota ?? null) !== JSON.stringify(before?.providerQuota ?? null)
                ? settingsForSubmit?.providerQuota : undefined,
            });
            if (patch === null) throw new Error(t('channels.dialogs.effort.conflict'));
            return patch;
          },
          egress: egressChanged ? {
            before: originalEgress,
            input: channelEgressForSave(egressConfig, egressAccountChanged || credentialsChanged ? egressAccountID : 0,
              egressAccountChanged, true, selectedExitURL),
          } : undefined,
          templateHeaderOperations,
        });
        toast.success(t('channels.messages.updateSuccess'));
      } else {
        const proxyConfig = {
          type: proxyType as 'disabled' | 'environment' | 'url',
          ...(sourceSettings?.proxy?.disableConnectionReuse !== undefined && { disableConnectionReuse: sourceSettings.proxy.disableConnectionReuse }),
          ...(proxyType === ProxyType.URL && {
            url: proxyUrl,
            username: proxyUsername || undefined,
            password: proxyPassword || undefined,
          }),
        };
        const mergedHeaderOperations = templateHeaderOperations
          ? mergeOverrideHeaders(settingsForSubmit?.headerOverrideOperations ?? [], templateHeaderOperations)
          : undefined;
        // A default ordinary channel does not request any owner-only egress operation.
        const ordinaryDefaults = JSON.stringify(egressConfig) === JSON.stringify(channelConfigFromGraphQL()) && !originalAccounts.size;
        const egressForSave = ordinaryDefaults ? undefined : channelEgressForSave(
          egressConfig, egressAccountID, egressAccountChanged, isDuplicate, selectedExitURL
        );

        if (hasUnresolvedLegacyBody(initialRow?.settings)) {
          toast.error(t('channels.dialogs.effort.detailsFailed'));
          return;
        }
        const effortPatch = reasoningEffortPatch(initialRow?.settings, effortCapability, effortChange, adaptiveChange);
        if (effortPatch === null) {
          toast.error(t('channels.dialogs.effort.conflict'));
          return;
        }
        const nextSettings = mergeChannelSettingsForUpdate(settingsForSubmit, {
          ...effortPatch,
          proxy: proxyConfig,
          axoEgress: egressForSave,
          ...(mergedHeaderOperations === undefined ? {} : { headerOverrideOperations: mergedHeaderOperations }),
          passThroughUserAgent,
          passThroughBody,
          retryableStatusCodes,
          retryableErrorPatterns,
          ...editorProtocolPatch(initialRow, settingsForSubmit?.modelProtocols, initialFormat, selectedApiFormat, supportedModels),
        });
        if (!egressForSave) delete nextSettings.axoEgress;

        const createInput = {
          ...(dataWithModels as z.infer<typeof createChannelInputSchema>),
          settings: nextSettings,
        } as z.infer<typeof createChannelInputSchema>;

        if (isDuplicate && duplicateFromRow) {
          await duplicateChannel.mutateAsync({
            sourceID: duplicateFromRow.id,
            input: createInput,
          });
        } else {
          await createChannel.mutateAsync(createInput);
        }
      }

      form.reset();
      setProxyType((initialRow?.settings?.proxy?.type as ProxyType) ?? ProxyType.ENVIRONMENT);
      setProxyUrl(initialRow?.settings?.proxy?.url ?? '');
      setProxyUsername(initialRow?.settings?.proxy?.username ?? '');
      setProxyPassword(initialRow?.settings?.proxy?.password ?? '');
      setEgressConfig(originalConfig);
      setStandardAccount(originalChoice);
      setStrictAccount(undefined);
      setExitDraft('');
      setProxyPickerOpened(false);
      setTemplateHeaderOperations(undefined);
      onOpenChange(false);
    } catch {
      if (strict) setExitSaveRejected(true);
    }
  };

  const addManualModels = (batch: boolean) => {
    const ids = modelOptions(batch ? newModel.split(/[,，]+/) : [newModel]);
    const added = ids.filter((id) => !supportedModels.includes(id));
    if (added.length) setModelSelection([...supportedModels, ...added], [...manualModels, ...added]);
    setNewModel('');
  };

  const removeModel = (model: string) => {
    setModelSelection(supportedModels.filter((m) => m !== model), manualModels.filter((m) => m !== model));
  };

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === 'Enter' && !e.nativeEvent?.isComposing) {
      e.preventDefault();
      addManualModels(true);
    }
  };

  const toggleDefaultModel = (model: string) => {
    setSelectedDefaultModels((prev) => (prev.includes(model) ? prev.filter((m) => m !== model) : [...prev, model]));
  };

  const addSelectedDefaultModels = () => {
    const added = selectedDefaultModels.filter((model) => quickModels.includes(model) && !supportedModels.includes(model));
    if (added.length) setModelSelection([...supportedModels, ...added]);
    setSelectedDefaultModels([]);
  };

  const handleClearAllSupportedModels = () => {
    setModelSelection([], []);
    setShowClearAllPopover(false);
  };
  // Helper function to parse OAuth token from JSON string
  const parseOauthToken = (oauthApiKey: string): string => {
    if (!oauthApiKey) return '';
    try {
      const parsed = JSON.parse(oauthApiKey);
      if (parsed.access_token) {
        return parsed.access_token;
      }
      if (parsed.tokens?.access_token) {
        return parsed.tokens.access_token;
      }
    } catch {
      // Not JSON, use as-is
    }
    return oauthApiKey;
  };

  const handleFetchModels = useCallback(async () => {
    if (modelDirectoryBlocked) return;
    const channelType = form.getValues('type');
    const baseURL = form.getValues('baseURL');
    const apiKeys = form.getValues('credentials.apiKeys');
    const oauthApiKey = form.getValues('credentials.apiKey');
    const requestSourceVersion = modelSourceVersionRef.current;

    if (!channelType || !baseURL) {
      return;
    }

    try {
      // For OAuth-based providers (like Copilot), prefer oauthApiKey first
      let firstApiKey = '';
      if (oauthApiKey) {
        // If it's OAuth JSON, send full JSON so backend detects isOAuthJSON
        if (oauthApiKey.trimStart().startsWith('{')) {
          firstApiKey = oauthApiKey;
        } else {
          const parsed = parseOauthToken(oauthApiKey || '');
          if (parsed) {
            firstApiKey = parsed;
          }
        }
      }

      // Fall back to apiKeys array if no OAuth token
      if (!firstApiKey && apiKeys?.length) {
        firstApiKey = apiKeys.find((key) => key.trim().length > 0)?.trim() || '';
      }

      setFetchedModels([]);
      setSelectedFetchedModels([]);
      setShowFetchedModelsPanel(false);
      const result = await fetchModels.mutateAsync({
        channelType,
        baseURL,
        apiKey: firstApiKey || undefined,
        channelID: isEdit ? currentRow?.id : undefined,
      });

      if (
        requestSourceVersion !== modelSourceVersionRef.current ||
        channelType !== form.getValues('type') ||
        baseURL !== form.getValues('baseURL')
      ) {
        return;
      }

      if (result.error) {
        toast.error(result.error);
        return;
      }

      const models = modelOptions(result.models.map((m) => m.id));
      if (models.length) {
        setFetchedModels(models);
        setShowFetchedModelsPanel(true);
        setShowSupportedModelsPanel(false);
        setShowApiKeysPanel(false);
        setSelectedFetchedModels([]);
        setFetchedModelsSearch('');
        setShowNotAddedModelsOnly(false);
        setApplyPatternFilter(false);
      }
    } catch {
      // Error is already handled by the mutation
    }
  }, [fetchModels, form, isEdit, currentRow, modelDirectoryBlocked]);

  const handleSyncNow = useCallback(async () => {
    if (modelDirectoryBlocked || !currentRow) return [];
    if (patternError) {
      toast.error(patternError);
      return [];
    }

    const channelId = currentRow.id;
    const requestSourceVersion = modelSourceVersionRef.current;
    const formPattern = form.getValues('autoSyncModelPattern') || '';
    const result = await syncChannelModels.mutateAsync({
      channelID: channelId,
      pattern: formPattern.trim() ? formPattern : undefined,
    });

    if (requestSourceVersion !== modelSourceVersionRef.current) return [];
    // Sync writes the server list, but it cannot know about pending local additions/removals.
    const local = new Set(form.getValues('supportedModels'));
    const manual = new Set(form.getValues('manualModels') ?? []);
    const previous = new Set(syncedModels.current);
    const merged = new Set(result.supportedModels.filter((id) => !previous.has(id) || local.has(id)));
    for (const id of local) if (manual.has(id) || !previous.has(id)) merged.add(id);
    syncedModels.current = result.supportedModels;
    setModelSelection([...merged]);
    return result.supportedModels;
  }, [currentRow, form, patternError, syncChannelModels, modelDirectoryBlocked, setModelSelection]);

  const canFetchModels = !modelDirectoryBlocked && activeChannelType !== 'volcengine' && !!effortBaseURL?.trim() && (
    isCodexType || isAntigravityType || isClineType || isXAISubscriptionType ||
    (isCopilotType ? !!parseOauthToken(singleKey || '') : apiKeysCount > 0 || !!singleKey?.trim() ||
      (isEdit && activeChannelType === currentRow?.type && effortBaseURL.replace(/\/+$/, '') === currentRow.baseURL.replace(/\/+$/, '')))
  );
  const providersCatalog = useProvidersData();
  // Platform-specific Claude IDs must not borrow the bare Anthropic catalog.
  const channelProvider = activeChannelType === 'anthropic_aws' || activeChannelType === 'anthropic_gcp'
    ? activeChannelType : getProvider(activeChannelType);
  const catalogProvider = getQuickModelCatalogProvider(channelProvider, providersCatalog.data.providers);
  const quickModels = useMemo(
    () => getQuickModelSuggestions(activeChannelType, catalogProvider?.models),
    [activeChannelType, catalogProvider]
  );

  // Filtered fetched models based on search and filter
  const filteredFetchedModels = useMemo(() => {
    let models = fetchedModels;
    if (showNotAddedModelsOnly) {
      models = models.filter((model) => !supportedModels.includes(model));
    }
    if (applyPatternFilter && watchedAutoSyncPattern && !patternError) {
      models = models.filter((model) => matchesModelPattern(model, watchedAutoSyncPattern));
    }
    if (debouncedFetchedModelsSearch.trim()) {
      const search = debouncedFetchedModelsSearch.toLowerCase();
      models = models.filter((model) => model.toLowerCase().includes(search));
    }
    return models;
  }, [
    fetchedModels,
    debouncedFetchedModelsSearch,
    showNotAddedModelsOnly,
    supportedModels,
    applyPatternFilter,
    watchedAutoSyncPattern,
    patternError,
  ]);

  // Toggle selection for fetched model
  const toggleFetchedModelSelection = useCallback((model: string) => {
    setSelectedFetchedModels((prev) => (prev.includes(model) ? prev.filter((m) => m !== model) : [...prev, model]));
  }, []);

  // Select all filtered models
  const selectAllFilteredModels = useCallback(() => {
    setSelectedFetchedModels(filteredFetchedModels);
  }, [filteredFetchedModels]);

  // Deselect all
  const deselectAllFetchedModels = useCallback(() => {
    setSelectedFetchedModels([]);
  }, []);

  // Decide both lists before scheduling an update. React may defer or repeat a state updater.
  const addSelectedFetchedModels = () => {
    const selected = new Set(selectedFetchedModels);
    const added = selectedFetchedModels.filter((id) => !supportedModels.includes(id));
    setModelSelection([...supportedModels.filter((id) => !selected.has(id)), ...added], manualModels.filter((id) => !selected.has(id)));
    setSelectedFetchedModels([]);
  };

  // Close panel handler
  const closeFetchedModelsPanel = useCallback(() => {
    setShowFetchedModelsPanel(false);
    setSelectedFetchedModels([]);
    setFetchedModelsSearch('');
    setShowNotAddedModelsOnly(false);
    setApplyPatternFilter(false);
  }, []);

  // Close supported models panel handler
  const closeSupportedModelsPanel = useCallback(() => {
    setShowSupportedModelsPanel(false);
  }, []);

  const closeApiKeysPanel = useCallback(() => {
    setShowApiKeysPanel(false);
    setApiKeysSearch('');
    setSelectedKeysToRemove(new Set());
    setConfirmRemoveSelectedOpen(false);
    setConfirmRemoveKey(null);
    setConfirmDisableKey(null);
  }, []);

  const removeApiKeys = useCallback(
    (keysToRemove: string[]) => {
      const currentKeys = form.getValues('credentials.apiKeys') || [];
      const keysToRemoveSet = new Set(keysToRemove.map((key) => key.trim()));
      const validNextKeys = currentKeys
        .map((key) => key.trim())
        .filter((key) => key.length > 0 && !keysToRemoveSet.has(key));
      if (validNextKeys.length === 0) {
        toast.error(t('channels.dialogs.fields.apiKey.mustKeepOne'));
        setConfirmRemoveSelectedOpen(false);
        setConfirmRemoveKey(null);
        return;
      }
      form.setValue('credentials.apiKeys', validNextKeys, { shouldDirty: true, shouldTouch: true });
      setSelectedKeysToRemove(new Set());
      setConfirmRemoveSelectedOpen(false);
      setConfirmRemoveKey(null);
    },
    [form, t]
  );

  const removeDeprecatedModels = () => {
    const keep = new Set([...fetchedModels, ...manualModels]);
    setModelSelection(supportedModels.filter((id) => keep.has(id)));
  };

  // Count of deprecated models
  const deprecatedModelsCount = useMemo(() => {
    const fetchedModelsSet = new Set(fetchedModels);
    const manualModelsSet = new Set(manualModels);
    // Count only models that are neither fetched nor manual
    return supportedModels.filter((model) => !fetchedModelsSet.has(model) && !manualModelsSet.has(model)).length;
  }, [supportedModels, fetchedModels, manualModels]);

  // Models to display (limited to MAX_MODELS_DISPLAY unless expanded)
  const displayedSupportedModels = useMemo(() => {
    if (supportedModels.length <= MAX_MODELS_DISPLAY) {
      return supportedModels;
    }
    return supportedModels.slice(0, MAX_MODELS_DISPLAY);
  }, [supportedModels]);

  // Filtered supported models based on search
  const filteredSupportedModels = useMemo(() => {
    if (!debouncedSupportedModelsSearch.trim()) {
      return supportedModels;
    }
    const search = debouncedSupportedModelsSearch.toLowerCase();
    return supportedModels.filter((model) => model.toLowerCase().includes(search));
  }, [supportedModels, debouncedSupportedModelsSearch]);

  // Virtual scrolling for fetched models
  const fetchedModelsVirtualizer = useVirtualizer({
    count: filteredFetchedModels.length,
    getScrollElement: () => fetchedModelsParentRef.current,
    estimateSize: () => 40,
    overscan: 5,
  });

  // Virtual scrolling for supported models
  const supportedModelsVirtualizer = useVirtualizer({
    count: filteredSupportedModels.length,
    getScrollElement: () => supportedModelsParentRef.current,
    estimateSize: () => 40,
    overscan: 5,
  });

  return (
    <>
      <Dialog
        open={open}
        onOpenChange={(state) => {
          if (!state) {
            form.reset();
            syncedModels.current = initialRow?.supportedModels ?? [];
            setSelectedDefaultModels([]);
            setFetchedModels([]);
            // Reset expandable panel states
            setShowFetchedModelsPanel(false);
            setShowSupportedModelsPanel(false);
            setShowApiKeysPanel(false);
            setFetchedModelsSearch('');
            setSupportedModelsSearch('');
            setSelectedFetchedModels([]);
            setShowNotAddedModelsOnly(false);
            setApplyPatternFilter(false);
            setSupportedModelsExpanded(false);
            setApiKeysSearch('');
            setSelectedKeysToRemove(new Set());
            setConfirmRemoveSelectedOpen(false);
            setConfirmRemoveKey(null);
            setConfirmDisableKey(null);
            setShowApiKey(false);
            // Reset proxy state
            if (initialRow?.settings?.proxy?.type) {
              setProxyType(initialRow.settings.proxy.type as ProxyType);
            } else {
              setProxyType(ProxyType.ENVIRONMENT);
            }
            setProxyUrl(initialRow?.settings?.proxy?.url || '');
            setProxyUsername(initialRow?.settings?.proxy?.username || '');
            setProxyPassword(initialRow?.settings?.proxy?.password || '');
            setPassThroughUserAgent(initialRow?.settings?.passThroughUserAgent ?? null);
            setEgressConfig(originalConfig);
            setStandardAccount(originalChoice);
            setStrictAccount(undefined);
            setExitDraft('');
            setExitSaveRejected(false);
            setProxyPickerOpened(false);
            setPassThroughBody(savedPassThroughBody);
            setEffortDraft(undefined);
            setAdaptiveDraft(undefined);
            setTemplateHeaderOperations(undefined);
            setRetryableStatusCodesText(formatRetryableStatusCodes(initialRow?.settings?.retryableStatusCodes));
            setRetryableErrorPatternsText(formatRetryableErrorPatterns(initialRow?.settings?.retryableErrorPatterns));
            // Reset provider and API format state
            if (initialRow) {
              setSelectedProvider(getProviderFromChannelType(initialRow.type) || 'openai');
              setSelectedApiFormat(
                getInitialApiFormatForChannel(
                  initialRow.type,
                  CHANNEL_CONFIGS[initialRow.type as ChannelType]?.apiFormat || OPENAI_CHAT_COMPLETIONS,
                  initialRow.settings?.modelProtocols
                )
              );
              setResponsesTransport(getResponsesTransportFromChannel(initialRow));
              setUseGeminiVertex(initialRow.type === 'gemini_vertex');
              setUseAnthropicAws(initialRow.type === 'anthropic_aws');
              setUseKimiCoding(initialRow.type === 'moonshot_coding');
            } else {
              setSelectedProvider('openai');
              setSelectedApiFormat(OPENAI_CHAT_COMPLETIONS);
              setResponsesTransport('http');
              setUseGeminiVertex(false);
              setUseAnthropicAws(false);
              setUseKimiCoding(false);
            }
          }
          onOpenChange(state);
        }}
      >
        <DialogContent
          className={`flex max-h-[90vh] flex-col overflow-clip transition-all duration-300 ${showFetchedModelsPanel || showSupportedModelsPanel || showApiKeysPanel ? 'sm:max-w-6xl' : 'sm:max-w-4xl'}`}
        >
          <DialogHeader className='flex-shrink-0 text-left'>
            <DialogTitle>{isEdit ? t('channels.dialogs.edit.title') : t('channels.dialogs.create.title')}</DialogTitle>
            <DialogDescription>
              {isEdit ? t('channels.dialogs.edit.description') : t('channels.dialogs.create.description')}
            </DialogDescription>
          </DialogHeader>
          <div className='flex min-h-0 flex-1 overflow-hidden md:gap-4'>
            {/* Main Form Section */}
            <div
              className={`flex min-h-0 flex-1 flex-col overflow-hidden py-1 transition-all duration-300 ${showFetchedModelsPanel || showSupportedModelsPanel || showApiKeysPanel ? 'pr-2' : 'pr-0'}`}
            >
              <Form {...form}>
                <form id='channel-form' onSubmit={form.handleSubmit(onSubmit)} className='flex min-h-0 flex-1 flex-col space-y-6 p-0.5'>
                  {/* Provider Selection - Left Side */}
                  <div className='flex min-h-0 flex-1 flex-col gap-4 overflow-hidden md:flex-row md:gap-6'>
                    <div className='flex max-h-48 min-h-0 w-full flex-shrink-0 flex-col md:max-h-none md:w-60'>
                      <FormItem className='flex min-h-0 flex-1 flex-col space-y-2'>
                        <FormLabel className='text-base font-semibold'>{t('channels.dialogs.fields.provider.label')}</FormLabel>
                        <div
                          ref={setProviderListRef}
                          className={`relative flex-1 overflow-x-auto overflow-y-hidden pb-2 md:overflow-x-hidden md:overflow-y-auto md:pb-0 md:pr-2 ${isOAuthChannel ? 'cursor-not-allowed opacity-60' : ''}`}
                        >
                          <RadioGroup
                            value={selectedProvider}
                            onValueChange={handleProviderChange}
                            disabled={!!isOAuthChannel}
                            className='flex flex-row gap-2 md:flex-col md:space-y-2'
                          >
                            {availableProviders.map((provider) => {
                              const Icon = provider.icon;
                              const isSelected = provider.key === selectedProvider;
                              const isProviderDisabled =
                                isOAuthChannel || (isEdit && !isOAuthChannel && alwaysOAuthProviderKeys.includes(provider.key));
                              return (
                                <div
                                  key={provider.key}
                                  ref={(el) => {
                                    providerRefs.current[provider.key] = el;
                                  }}
                                  className={`flex items-center space-x-3 rounded-lg border p-3 transition-colors shrink-0 md:w-full ${
                                    isProviderDisabled
                                      ? isSelected
                                        ? 'border-primary bg-muted/80 cursor-not-allowed shadow-sm'
                                        : 'cursor-not-allowed opacity-60'
                                      : (isSelected ? 'border-primary bg-accent/40 shadow-sm' : '') + ' hover:bg-accent/50'
                                  }`}
                                >
                                  <RadioGroupItem
                                    value={provider.key}
                                    id={`provider-${provider.key}`}
                                    disabled={!!isProviderDisabled}
                                    data-testid={`provider-${provider.key}`}
                                  />
                                  {Icon && <Icon size={20} className='flex-shrink-0' />}
                                  <FormLabel htmlFor={`provider-${provider.key}`} className='flex-1 cursor-pointer whitespace-nowrap font-normal'>
                                    {provider.label}
                                  </FormLabel>
                                </div>
                              );
                            })}
                          </RadioGroup>
                        </div>
                      </FormItem>
                      {/* Hidden field to keep form type in sync */}
                      <FormField control={form.control} name='type' render={() => <input type='hidden' />} />
                    </div>

                    {/* Right Side - Form Fields */}
                    <div className='relative min-w-0 flex-1 space-y-6 overflow-y-auto md:pr-4'>
                      {selectedProvider !== 'jina' && selectedProvider !== 'codex' && selectedProvider !== 'claudecode' && (
                        <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                          <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                            {t('channels.dialogs.fields.apiFormat.label')}
                          </FormLabel>
                          <div className='max-w-64 space-y-1 md:col-span-6 md:max-w-none'>
                            <SelectDropdown
                              key={selectedProvider}
                              defaultValue={selectedApiFormatOption}
                              onValueChange={(value) => handleApiFormatChange(value as ApiFormatOption)}
                              disabled={!!isOAuthChannel}
                              placeholder={t('channels.dialogs.fields.apiFormat.placeholder')}
                              data-testid='api-format-select'
                              isControlled={true}
                              items={availableApiFormatOptions.map((format) => ({
                                value: format,
                                label: getApiFormatLabel(format),
                              }))}
                            />
                            {selectedApiFormat === 'gemini/contents' && (
                              <div className='mt-3'>
                                <label
                                  className={`flex items-center gap-2 text-sm ${isOAuthChannel ? 'cursor-not-allowed opacity-60' : 'cursor-pointer'}`}
                                >
                                  <Checkbox
                                    checked={useGeminiVertex}
                                    onCheckedChange={(checked) => handleGeminiVertexChange(checked === true)}
                                    disabled={!!isOAuthChannel}
                                  />
                                  <span>{t('channels.dialogs.fields.apiFormat.geminiVertex.label')}</span>
                                </label>
                              </div>
                            )}
                            {selectedApiFormat === 'anthropic/messages' && selectedProvider === 'anthropic' && (
                              <div className='mt-3 space-y-2'>
                                <label
                                  className={`flex items-center gap-2 text-sm ${isOAuthChannel ? 'cursor-not-allowed opacity-60' : 'cursor-pointer'}`}
                                >
                                  <Checkbox
                                    checked={useAnthropicAws}
                                    onCheckedChange={(checked) => handleAnthropicAwsChange(checked === true)}
                                    disabled={!!isOAuthChannel}
                                  />
                                  <span>{t('channels.dialogs.fields.apiFormat.anthropicAWS.label')}</span>
                                </label>
                              </div>
                            )}
                            {selectedApiFormat === 'anthropic/messages' && selectedProvider === 'moonshot' && (
                              <div className='mt-3 space-y-2'>
                                <label
                                  className={`flex items-center gap-2 text-sm ${isOAuthChannel ? 'cursor-not-allowed opacity-60' : 'cursor-pointer'}`}
                                >
                                  <Checkbox
                                    checked={useKimiCoding}
                                    onCheckedChange={(checked) => handleKimiCodingChange(checked === true)}
                                    disabled={!!isOAuthChannel}
                                  />
                                  <span>{t('channels.dialogs.fields.apiFormat.kimiCoding.label')}</span>
                                </label>
                              </div>
                            )}
                          </div>
                        </FormItem>
                      )}
                      {selectedProvider === 'codex' && (
                        <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                          <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                            {t('channels.dialogs.fields.apiFormat.label')}
                          </FormLabel>
                          <div className='max-w-64 space-y-1 md:col-span-6 md:max-w-none'>
                            <SelectDropdown
                              defaultValue={responsesTransport === 'websocket' ? OPENAI_RESPONSES_WEBSOCKET : OPENAI_RESPONSES}
                              onValueChange={(value) =>
                                handleResponsesTransportChange(value === OPENAI_RESPONSES_WEBSOCKET ? 'websocket' : 'http')
                              }
                              placeholder={t('channels.dialogs.fields.apiFormat.placeholder')}
                              data-testid='api-format-select'
                              isControlled={true}
                              items={[
                                { value: OPENAI_RESPONSES, label: getApiFormatLabel(OPENAI_RESPONSES) },
                                { value: OPENAI_RESPONSES_WEBSOCKET, label: getApiFormatLabel(OPENAI_RESPONSES_WEBSOCKET) },
                              ]}
                            />
                          </div>
                        </FormItem>
                      )}

                      {selectedProvider === 'claudecode' && (
                        <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                          <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                            {t('channels.dialogs.fields.apiFormat.label')}
                          </FormLabel>
                          <div className='space-y-1 md:col-span-6'>
                            <div className='text-sm'>{getApiFormatLabel(ANTHROPIC_MESSAGES)}</div>
                            <p className='text-muted-foreground mt-1 text-xs'>{t('channels.dialogs.fields.apiFormat.editDisabled')}</p>
                          </div>
                        </FormItem>
                      )}

                      {selectedProvider === 'antigravity' && (
                        <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                          <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                            {t('channels.dialogs.fields.apiFormat.label')}
                          </FormLabel>
                          <div className='space-y-1 md:col-span-6'>
                            <div className='text-sm'>{getApiFormatLabel(GEMINI_CONTENTS)}</div>
                            <p className='text-muted-foreground mt-1 text-xs'>{t('channels.dialogs.fields.apiFormat.editDisabled')}</p>

                            <div className='mt-3 space-y-2'>
                              <div className='rounded-md border p-3'>
                                <div className='flex flex-wrap items-center gap-2'>
                                  <Button
                                    type='button'
                                    variant='secondary'
                                    onClick={() => antigravityOAuth.start()}
                                    disabled={antigravityOAuth.isStarting}
                                  >
                                    {antigravityOAuth.isStarting
                                      ? t('channels.dialogs.antigravity.buttons.starting')
                                      : t('channels.dialogs.antigravity.buttons.startOAuth')}
                                  </Button>
                                  {antigravityOAuth.authUrl && (
                                    <Button
                                      type='button'
                                      variant='ghost'
                                      onClick={() => window.open(antigravityOAuth.authUrl || '', '_blank', 'noopener,noreferrer')}
                                    >
                                      {t('channels.dialogs.antigravity.buttons.openOAuthLink')}
                                    </Button>
                                  )}
                                </div>

                                {antigravityOAuth.authUrl && (
                                  <div className='mt-3 space-y-2'>
                                    <FormLabel className='text-sm font-medium'>
                                      {t('channels.dialogs.antigravity.labels.authorizationUrl')}
                                    </FormLabel>
                                    <Textarea
                                      value={antigravityOAuth.authUrl}
                                      readOnly
                                      className='min-h-[60px] resize-none font-mono text-xs'
                                      placeholder={t('channels.dialogs.antigravity.placeholders.authorizationUrl')}
                                    />
                                  </div>
                                )}

                                <div className='mt-3 space-y-2'>
                                  <FormLabel className='text-sm font-medium'>
                                    {t('channels.dialogs.antigravity.labels.callbackUrl')}
                                  </FormLabel>
                                  <Textarea
                                    value={antigravityOAuth.callbackUrl}
                                    onChange={(e) => antigravityOAuth.setCallbackUrl(e.target.value)}
                                    placeholder={t('channels.dialogs.antigravity.placeholders.callbackUrl')}
                                    className='min-h-[80px] resize-y font-mono text-xs'
                                  />
                                  <Button
                                    type='button'
                                    onClick={() => antigravityOAuth.exchange()}
                                    disabled={antigravityOAuth.isExchanging || !antigravityOAuth.sessionId}
                                  >
                                    {antigravityOAuth.isExchanging
                                      ? t('channels.dialogs.antigravity.buttons.exchanging')
                                      : t('channels.dialogs.antigravity.buttons.exchangeAndFillApiKey')}
                                  </Button>
                                </div>

                                <p className='mt-2 text-xs text-amber-600 dark:text-amber-400'>{t('channels.dialogs.proxy.oauthHint')}</p>
                                <p className='text-muted-foreground mt-2 text-xs'>
                                  {t('channels.dialogs.fields.apiFormat.antigravity.description')}
                                </p>
                              </div>
                            </div>
                          </div>
                        </FormItem>
                      )}

                      <div className={fieldRow}>
                        <span id={`${bodyCompatibilityId}-label`} className='text-sm leading-none font-medium md:col-span-2 md:pt-2'>
                          {t('channels.dialogs.bodyPassThrough.label')}
                        </span>
                        <div className='space-y-2 md:col-span-6'>
                          <RadioGroup
                            aria-labelledby={`${bodyCompatibilityId}-label`}
                            aria-describedby={`${bodyCompatibilityId}-help`}
                            data-testid='channel-native-request-compatibility'
                            className='flex flex-wrap gap-2'
                            value={passThroughBody === null ? 'inherit' : passThroughBody ? 'enabled' : 'disabled'}
                            onValueChange={(value) => setPassThroughBody(value === 'inherit' ? null : value === 'enabled')}
                            disabled={isSubmitting}
                          >
                            {(['inherit', 'enabled', 'disabled'] as const).map((choice) => (
                              <Label key={choice} htmlFor={`${bodyCompatibilityId}-${choice}`} className='cursor-pointer rounded-md border px-2.5 py-2'>
                                <RadioGroupItem id={`${bodyCompatibilityId}-${choice}`} value={choice} />
                                {t(`channels.dialogs.bodyPassThrough.${choice}`)}
                              </Label>
                            ))}
                          </RadioGroup>
                          <div id={`${bodyCompatibilityId}-help`} className='text-muted-foreground space-y-1 text-xs leading-relaxed'>
                            <p>{t('channels.dialogs.bodyPassThrough.description')}</p>
                            <p>{t('channels.dialogs.bodyPassThrough.clients', {
                              responses: getApiFormatLabel(OPENAI_RESPONSES), messages: getApiFormatLabel(ANTHROPIC_MESSAGES),
                            })}</p>
                            <p>{t('channels.dialogs.bodyPassThrough.credentials')}</p>
                            {passThroughBody !== false && (
                              <p className='text-amber-700 dark:text-amber-400'>{t('channels.dialogs.bodyPassThrough.warning')}</p>
                            )}
                          </div>
                        </div>
                      </div>

                      <ChannelReasoningEffortField
                        capability={effortCapability} setting={effortSetting} change={effortChange}
                        onChange={chooseEffort} adaptive={adaptiveSetting} adaptiveChange={adaptiveChange}
                        onAdaptiveChange={chooseAdaptive} disabled={isSubmitting}
                      />

                      {isCopilotType && (
                        <div className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                          <div className='col-span-2' />
                          <div className='space-y-4 md:col-span-6'>
                            <CopilotDeviceFlow
                              existingCredentials={form.watch('credentials.apiKey')}
                              onSuccess={(token) => {
                                // Store as OAuth JSON format expected by backend
                                const oauthCredentials = JSON.stringify({
                                  access_token: token,
                                  token_type: 'bearer',
                                });
                                form.setValue('credentials.apiKey', oauthCredentials, { shouldDirty: true, shouldValidate: true });
                              }}
                              onError={(error) => {
                                toast.error(error);
                              }}
                            />
                          </div>
                        </div>
                      )}
                      <FormField
                        control={form.control}
                        name='name'
                        render={({ field, fieldState }) => (
                          <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                            <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                              {t('channels.dialogs.fields.name.label')}
                            </FormLabel>
                            <div className='space-y-1 md:col-span-6'>
                              <Input
                                placeholder={t('channels.dialogs.fields.name.placeholder')}
                                autoComplete='off'
                                aria-invalid={!!fieldState.error}
                                data-testid='channel-name-input'
                                {...field}
                              />
                              <FormMessage />
                            </div>
                          </FormItem>
                        )}
                      />

                      {!isEdit && (
                        <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                          <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                            {t('channels.dialogs.proxy.fields.type.label')}
                          </FormLabel>
                          <div className='space-y-3 md:col-span-6'>
                            <Select value={proxyType} onValueChange={(value) => { if (value) setProxyType(value as ProxyType); }}>
                              <FormControl>
                                <SelectTrigger>
                                  <SelectValue placeholder={t('channels.dialogs.proxy.fields.type.placeholder')} />
                                </SelectTrigger>
                              </FormControl>
                              <SelectContent>
                                <SelectItem value={ProxyType.DISABLED}>{t('axoEgress.source.direct')}</SelectItem>
                                <SelectItem value={ProxyType.ENVIRONMENT}>{t('channels.dialogs.proxy.types.environment')}</SelectItem>
                                <SelectItem value={ProxyType.URL}>{t('channels.dialogs.proxy.types.url')}</SelectItem>
                              </SelectContent>
                            </Select>

                            {proxyType === ProxyType.URL && proxyDirectory.canRead && (
                              <div className='space-y-1'>
                                <FormLabel className='text-sm'>{t('channels.dialogs.proxy.presets.label')}</FormLabel>
                                <Select value={selectedProxyPreset} onOpenChange={(show) => { if (show) setProxyPickerOpened(true); }} onValueChange={handleProxyPresetSelect}>
                                  <FormControl>
                                    <SelectTrigger data-testid='channel-proxy-preset'>
                                      <SelectValue placeholder={t('channels.dialogs.proxy.presets.placeholder')} />
                                    </SelectTrigger>
                                  </FormControl>
                                  <SelectContent>
                                    {!proxyPresets.length && <SelectItem disabled value='__no_presets__'>
                                      {t(proxyDirectory.isFetching ? 'common.loading' : 'channels.dialogs.proxy.noPresets')}
                                    </SelectItem>}
                                    {proxyPresets.map((preset) => (
                                      <SelectItem key={preset.url} value={preset.url}>
                                        {preset.name || preset.url}
                                      </SelectItem>
                                    ))}
                                  </SelectContent>
                                </Select>
                              </div>
                            )}

                            {proxyType === ProxyType.URL && (
                              <>
                                <div className='space-y-1'>
                                  <FormLabel className='text-sm'>{t('channels.dialogs.proxy.fields.url.label')}</FormLabel>
                                  <Input
                                    placeholder={t('channels.dialogs.proxy.fields.url.placeholder')}
                                    value={proxyUrl}
                                    onChange={(e) => {
                                      if (selectedProxyPreset && selectedProxyPreset !== e.target.value) {
                                        setProxyUsername('');
                                        setProxyPassword('');
                                      }
                                      setProxyUrl(e.target.value);
                                    }}
                                  />
                                </div>

                                <div className='space-y-1'>
                                  <FormLabel className='text-sm'>{t('channels.dialogs.proxy.fields.username.label')}</FormLabel>
                                  <Input
                                    placeholder={t('channels.dialogs.proxy.fields.username.placeholder')}
                                    value={proxyUsername}
                                    onChange={(e) => setProxyUsername(e.target.value)}
                                  />
                                </div>

                                <div className='space-y-1'>
                                  <FormLabel className='text-sm'>{t('channels.dialogs.proxy.fields.password.label')}</FormLabel>
                                  <Input
                                    type='password'
                                    placeholder={t('channels.dialogs.proxy.fields.password.placeholder')}
                                    value={proxyPassword}
                                    onChange={(e) => setProxyPassword(e.target.value)}
                                  />
                                </div>
                              </>
                            )}
                          </div>
                        </FormItem>
                      )}

                      {(isCodexType || isClaudeCodeType) && (
                        <div className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                          <div className='col-span-2' />
                          <div className='space-y-4 md:col-span-6'>
                            <div className='space-y-3'>
                              <Tabs
                                value={authMode}
                                onValueChange={(value) => {
                                  const mode = value as 'official' | 'auth-json' | 'third-party';
                                  setAuthMode(mode);
                                  if (mode !== 'third-party') {
                                    const currentType = selectedType || derivedChannelType;
                                    const defaultURL =
                                      isCodexType && responsesTransport === 'websocket'
                                        ? getResponsesWebSocketBaseURL('codex')
                                        : getDefaultBaseURL(currentType);
                                    if (defaultURL) {
                                      form.setValue('baseURL', defaultURL);
                                    }
                                  }
                                }}
                              >
                                <TabsList className={`grid w-full ${isCodexType ? 'grid-cols-3' : 'grid-cols-2'}`}>
                                  <TabsTrigger value='official'>{t('channels.dialogs.authMode.official')}</TabsTrigger>
                                  {isCodexType && <TabsTrigger value='auth-json'>{t('channels.dialogs.authMode.authJson')}</TabsTrigger>}
                                  <TabsTrigger value='third-party'>{t('channels.dialogs.authMode.thirdParty')}</TabsTrigger>
                                </TabsList>
                              </Tabs>

                              {isCodexType && authMode === 'auth-json' && (
                                <div className='rounded-md border p-3'>
                                  <div className='space-y-2'>
                                    <FormLabel className='text-sm font-medium'>{t('channels.dialogs.codexAuthJson.label')}</FormLabel>
                                    <Textarea
                                      value={codexAuthJSONText}
                                      onChange={(e) => setCodexAuthJSONText(e.target.value)}
                                      placeholder={t('channels.dialogs.codexAuthJson.placeholder')}
                                      className='min-h-[160px] resize-y font-mono text-xs'
                                    />
                                    <Button type='button' variant='secondary' onClick={applyCodexAuthJSON}>
                                      {t('channels.dialogs.codexAuthJson.applyButton')}
                                    </Button>
                                    <p className='text-muted-foreground text-xs'>{t('channels.dialogs.codexAuthJson.description')}</p>
                                  </div>
                                </div>
                              )}
                            </div>

                            {isCodexType && (
                              <div className='space-y-2'>
                                {authMode === 'official' &&
                                  renderOAuthSection(codexOAuth, t('channels.dialogs.fields.apiFormat.codex.description'))}
                              </div>
                            )}

                            {isClaudeCodeType && (
                              <div className='space-y-2'>
                                {authMode === 'official' &&
                                  renderOAuthSection(claudecodeOAuth, t('channels.dialogs.fields.apiFormat.claudecode.description'))}
                              </div>
                            )}
                          </div>
                        </div>
                      )}

                      {isXAISubscriptionType && (
                        <div className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                          <div className='col-span-2' />
                          <div className='space-y-4 md:col-span-6'>
                            {renderOAuthSection(xaiOAuth, t('channels.dialogs.fields.apiFormat.xaiSubscription.description'))}
                            <div className='rounded-md border p-3'>
                              <div className='space-y-2'>
                                <FormLabel htmlFor='xai-sso-token' className='text-sm font-medium'>
                                  {t('channels.dialogs.xaiSso.label')}
                                </FormLabel>
                                <Textarea
                                  id='xai-sso-token'
                                  value={xaiSSOToken}
                                  onChange={(event) => setXaiSSOToken(event.target.value)}
                                  spellCheck={false}
                                  autoComplete='off'
                                  placeholder={t('channels.dialogs.xaiSso.placeholder')}
                                  className='min-h-[96px] resize-y font-mono text-xs'
                                />
                                <Button
                                  type='button'
                                  variant='secondary'
                                  onClick={applyXAISSO}
                                  disabled={isImportingXAISSO || !xaiSSOToken.trim()}
                                >
                                  {isImportingXAISSO
                                    ? t('channels.dialogs.xaiSso.buttons.importing')
                                    : t('channels.dialogs.xaiSso.buttons.import')}
                                </Button>
                                <p className='text-muted-foreground text-xs'>{t('channels.dialogs.xaiSso.description')}</p>
                              </div>
                            </div>
                          </div>
                        </div>
                      )}

                      <FormField
                        control={form.control}
                        name='baseURL'
                        render={({ field, fieldState }) => (
                          <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                            <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                              {t('channels.dialogs.fields.baseURL.label')}
                            </FormLabel>
                            <div className='space-y-1 md:col-span-6'>
                              <Input
                                placeholder={baseURLPlaceholder}
                                autoComplete='new-password'
                                data-form-type='other'
                                aria-invalid={!!fieldState.error}
                                data-testid='channel-base-url-input'
                                disabled={
                                  (isCodexType && authMode !== 'third-party') ||
                                  (isClaudeCodeType && authMode === 'official') ||
                                  isXAISubscriptionType ||
                                  selectedProvider === 'antigravity'
                                }
                                {...field}
                              />
                              <FormMessage />
                            </div>
                          </FormItem>
                        )}
                      />

                      {(!(isCodexType || isClaudeCodeType || isCopilotType || isXAISubscriptionType) || authMode === 'third-party') &&
                        selectedProvider !== 'antigravity' &&
                        selectedType !== 'anthropic_gcp' && (
                          <FormField
                            control={form.control}
                            name='credentials.apiKeys'
                            render={({ field, fieldState }) => (
                              <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                                <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                                  {t('channels.dialogs.fields.apiKey.label')}
                                </FormLabel>
                                <div className='space-y-1 md:col-span-6'>
                                  {isEdit ? (
                                    <div className='relative'>
                                      <Tooltip open={!showApiKey ? undefined : false}>
                                        <TooltipTrigger asChild>
                                          <Textarea
                                            value={
                                              showApiKey
                                                ? field.value?.join('\n') || ''
                                                : (field.value || [])
                                                    .map((k) => (k.length > 8 ? k.slice(0, 4) + '****' + k.slice(-4) : '****'))
                                                    .join('\n')
                                            }
                                            onChange={(e) => {
                                              if (!showApiKey) return;
                                              const keys = e.target.value.split('\n');
                                              field.onChange(keys);
                                            }}
                                            onBlur={() => {
                                              if (!showApiKey) return;
                                              field.onBlur();
                                            }}
                                            readOnly={!showApiKey}
                                            placeholder={t('channels.dialogs.fields.apiKey.editPlaceholder')}
                                            className='min-h-[80px] resize-y pr-10 font-mono text-sm md:col-span-6'
                                            autoComplete='new-password'
                                            data-form-type='other'
                                            spellCheck={false}
                                            aria-invalid={!!fieldState.error}
                                            data-testid='channel-api-key-input'
                                          />
                                        </TooltipTrigger>
                                        <TooltipContent>
                                          <p>{t('channels.dialogs.fields.apiKey.revealToEditHint')}</p>
                                        </TooltipContent>
                                      </Tooltip>
                                      <div className='absolute top-2 right-2 flex flex-col gap-1'>
                                        <Button
                                          type='button'
                                          variant='ghost'
                                          size='sm'
                                          className='h-7 w-7 p-0'
                                          onClick={() => {
                                            const next = !showApiKey;
                                            setShowApiKey(next);

                                            if (!next) {
                                              setShowApiKeysPanel(false);
                                              return;
                                            }

                                            if (next) {
                                              setShowApiKeysPanel(true);
                                              setShowFetchedModelsPanel(false);
                                              setShowSupportedModelsPanel(false);
                                            }
                                          }}
                                        >
                                          {showApiKey ? <EyeOff className='h-4 w-4' /> : <Eye className='h-4 w-4' />}
                                        </Button>
                                        <Button
                                          type='button'
                                          variant='ghost'
                                          size='sm'
                                          className='h-7 w-7 p-0'
                                          onClick={async () => {
                                            const keys = field.value || [];
                                            if (keys.length > 0) {
                                              try {
                                                await copyTextToClipboard(keys.join('\n'));
                                                toast.success(t('channels.messages.credentialsCopied'));
                                              } catch {
                                                toast.error(t('common.errors.copyFailed'));
                                              }
                                            }
                                          }}
                                        >
                                          <Copy className='h-4 w-4' />
                                        </Button>
                                      </div>
                                      <p className='text-muted-foreground mt-1 text-xs'>
                                        {t('channels.dialogs.fields.apiKey.multiLineHint')}
                                      </p>
                                    </div>
                                  ) : (
                                    <>
                                      <Textarea
                                        value={field.value?.join('\n') || ''}
                                        onChange={(e) => {
                                          const keys = e.target.value.split('\n');
                                          field.onChange(keys);
                                        }}
                                        onBlur={() => field.onBlur()}
                                        placeholder={t('channels.dialogs.fields.apiKey.placeholder')}
                                        className='min-h-[80px] resize-y font-mono text-sm md:col-span-6'
                                        autoComplete='new-password'
                                        data-form-type='other'
                                        spellCheck={false}
                                        aria-invalid={!!fieldState.error}
                                        data-testid='channel-api-key-input'
                                      />
                                      <p className='text-muted-foreground text-xs'>{t('channels.dialogs.fields.apiKey.multiLineHint')}</p>
                                    </>
                                  )}
                                  <FormMessage />
                                </div>
                              </FormItem>
                            )}
                          />
                        )}

                      {isZenmuxType && (
                        <FormField
                          control={form.control}
                          name='credentials.managementApiKey'
                          render={({ field }) => (
                            <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                              <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                                {t('channels.dialogs.fields.managementApiKey.label')}
                              </FormLabel>
                              <div className='space-y-1 md:col-span-6'>
                                <Input
                                  type='password'
                                  placeholder={t('channels.dialogs.fields.managementApiKey.placeholder')}
                                  autoComplete='new-password'
                                  data-form-type='other'
                                  spellCheck={false}
                                  {...field}
                                  value={field.value ?? ''}
                                />
                                <p className='text-muted-foreground text-xs'>
                                  {t('channels.dialogs.fields.managementApiKey.hint')}
                                </p>
                              </div>
                            </FormItem>
                          )}
                        />
                      )}

                      {isCommandCodeType && (
                        <FormField
                          control={form.control}
                          name='settings.providerQuota.commandCode.authCookie'
                          render={({ field, fieldState }) => (
                            <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                              <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                                {t('channels.dialogs.fields.commandCodeQuota.authCookie.label')}
                              </FormLabel>
                              <div className='space-y-1 md:col-span-6'>
                                <div className='relative'>
                                  <Input
                                    type={showCommandCodeAuthCookie ? 'text' : 'password'}
                                    value={field.value ?? ''}
                                    onChange={field.onChange}
                                    onBlur={field.onBlur}
                                    placeholder={t('channels.dialogs.fields.commandCodeQuota.authCookie.placeholder')}
                                    autoComplete='new-password'
                                    data-form-type='other'
                                    spellCheck={false}
                                    aria-invalid={!!fieldState.error}
                                    data-testid='channel-commandcode-auth-cookie-input'
                                    className='pr-10 font-mono text-xs'
                                  />
                                  <Button
                                    type='button'
                                    variant='ghost'
                                    size='sm'
                                    className='absolute top-0 right-0 h-full px-3'
                                    onClick={() => setShowCommandCodeAuthCookie((visible) => !visible)}
                                  >
                                    {showCommandCodeAuthCookie ? <EyeOff className='h-4 w-4' /> : <Eye className='h-4 w-4' />}
                                  </Button>
                                </div>
                                <FormDescription className='text-xs'>
                                  {t('channels.dialogs.fields.commandCodeQuota.authCookie.description')}
                                </FormDescription>
                                <FormMessage />
                              </div>
                            </FormItem>
                          )}
                        />
                      )}


                      <FormField
                        control={form.control}
                        name='policies.stream'
                        render={({ field }) => (
                          <FormItem className={fieldRow}>
                            <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                              {t('channels.dialogs.fields.streamPolicy.label')}
                            </FormLabel>
                            <div className='space-y-1 md:col-span-6'>
                              <SelectDropdown
                                defaultValue={(field.value as string) || 'unlimited'}
                                onValueChange={(value) => field.onChange(value)}
                                placeholder={t('channels.dialogs.fields.streamPolicy.placeholder')}
                                data-testid='channel-stream-policy-select'
                                isControlled={true}
                                items={[
                                  { value: 'unlimited', label: t('channels.dialogs.fields.streamPolicy.options.unlimited') },
                                  { value: 'require', label: t('channels.dialogs.fields.streamPolicy.options.require') },
                                  { value: 'forbid', label: t('channels.dialogs.fields.streamPolicy.options.forbid') },
                                ]}
                              />
                              <FormMessage />
                            </div>
                          </FormItem>
                        )}
                      />

                      <div className={fieldRow}>
                        <div className='flex flex-wrap items-center gap-x-2 gap-y-1 md:col-span-2 md:flex-col md:items-start md:pt-2'>
                          <FormLabel className='font-medium'>{t('channels.dialogs.fields.supportedModels.label')}</FormLabel>
                          {canFetchModels && (
                            <Button type='button' variant='ghost' size='sm' className='h-7 px-2'
                              onClick={handleFetchModels} disabled={fetchModels.isPending} data-testid='channel-fetch-models'>
                              <RefreshCw className={`h-3.5 w-3.5 ${fetchModels.isPending ? 'animate-spin' : ''}`} />
                              {t('channels.dialogs.buttons.fetchModels')}
                            </Button>
                          )}
                        </div>
                        <div className='min-w-0 space-y-2 md:col-span-6'>
                          <div className='grid grid-cols-[minmax(0,1fr)_auto_auto] items-center gap-2'>
                            <Input
                              placeholder={t('channels.dialogs.fields.supportedModels.description')}
                              value={newModel}
                              list={!modelDirectoryBlocked && fetchedModels.length ? modelListID : undefined}
                              onChange={(e) => setNewModel(e.target.value)}
                              onKeyDown={handleKeyDown}
                              data-testid='channel-model-input'
                            />
                            {!modelDirectoryBlocked && fetchedModels.length > 0 && (
                              <datalist id={modelListID}>{fetchedModels.map((id) => <option key={id} value={id} />)}</datalist>
                            )}
                            <Button type='button' onClick={() => addManualModels(false)} size='sm' className='h-9'>
                              {t('channels.dialogs.buttons.add')}
                            </Button>
                            <Tooltip>
                              <TooltipTrigger asChild>
                                <Button type='button' onClick={() => addManualModels(true)} size='sm' variant='outline' className='h-9'>
                                  {t('channels.dialogs.buttons.batchAdd')}
                                </Button>
                              </TooltipTrigger>
                              <TooltipContent>
                                <p>{t('channels.dialogs.buttons.batchAddTooltip')}</p>
                              </TooltipContent>
                            </Tooltip>
                          </div>

                          {supportedModels.length === 0 && (
                            <p className='text-destructive text-sm'>{t('channels.dialogs.fields.supportedModels.required')}</p>
                          )}

                          {/* Supported models display - limited to 3 with expand button */}
                          <div className='flex flex-wrap items-center gap-1'>
                            {displayedSupportedModels.map((model) => (
                              <Badge key={model} variant='secondary' className='max-w-full text-xs'>
                                <span className='min-w-0 text-left break-all whitespace-normal'>{model}</span>
                                <ManualModelBadge isManual={manualModels.includes(model)} className='ml-1' />
                                <button type='button' onClick={() => removeModel(model)} className='hover:text-destructive ml-1 shrink-0'>
                                  <X size={12} />
                                </button>
                              </Badge>
                            ))}
                            {supportedModels.length > MAX_MODELS_DISPLAY && !supportedModelsExpanded && (
                              <Button
                                type='button'
                                variant='ghost'
                                size='sm'
                                className='h-6 px-2 text-xs'
                                onClick={() => {
                                  setShowSupportedModelsPanel(true);
                                  setShowFetchedModelsPanel(false);
                                  setShowApiKeysPanel(false);
                                }}
                              >
                                <ChevronRight className='mr-1 h-3 w-3' />
                                {t('channels.dialogs.fields.supportedModels.showMore', {
                                  count: supportedModels.length - MAX_MODELS_DISPLAY,
                                })}
                              </Button>
                            )}
                          </div>

                          {/* Auto sync checkbox */}
                          {!modelDirectoryBlocked && <div className='pt-3'>
                            <FormField
                              control={form.control}
                              name='autoSyncSupportedModels'
                              render={({ field }) => (
                                <FormItem
                                  className={`flex items-center gap-2 ${isCodexType || isClaudeCodeType || isCopilotType ? 'opacity-60' : ''}`}
                                >
                                  {wrapUnsupported(
                                    isCodexType || isClaudeCodeType || isCopilotType,
                                    <Checkbox
                                      checked={field.value}
                                      onCheckedChange={field.onChange}
                                      data-testid='auto-sync-supported-models-checkbox'
                                      disabled={isCodexType || isClaudeCodeType || isCopilotType}
                                      className={isCodexType || isClaudeCodeType || isCopilotType ? 'pointer-events-none' : undefined}
                                    />,
                                    'inline-flex items-center'
                                  )}
                                  <div className='flex flex-1 items-center justify-between'>
                                    <div className='space-y-0.5'>
                                      <div className='flex items-center gap-1.5'>
                                        <FormLabel className='cursor-pointer text-sm font-normal'>
                                          {t('channels.dialogs.fields.autoSyncSupportedModels.label')}
                                        </FormLabel>
                                        <Tooltip>
                                          <TooltipTrigger asChild>
                                            <button
                                              type='button'
                                              className='text-muted-foreground hover:text-foreground inline-flex items-center'
                                              aria-label={t('channels.dialogs.fields.autoSyncSupportedModels.description')}
                                              data-testid='auto-sync-supported-models-tip'
                                            >
                                              <Info className='h-3.5 w-3.5' />
                                            </button>
                                          </TooltipTrigger>
                                          <TooltipContent>
                                            <p>{t('channels.dialogs.fields.autoSyncSupportedModels.description')}</p>
                                          </TooltipContent>
                                        </Tooltip>
                                      </div>
                                    </div>
                                    {isEdit && field.value && (
                                      <Button
                                        type='button'
                                        size='sm'
                                        variant='outline'
                                        onClick={handleSyncNow}
                                        data-testid='channel-sync-models'
                                        disabled={syncChannelModels.isPending || updateChannelSettings.isPending}
                                      >
                                        <Play className={`mr-1 h-3 w-3 ${syncChannelModels.isPending ? 'animate-spin' : ''}`} />
                                        {syncChannelModels.isPending
                                          ? t('channels.dialogs.buttons.syncingNow')
                                          : t('channels.dialogs.buttons.syncNow')}
                                      </Button>
                                    )}
                                  </div>
                                </FormItem>
                              )}
                            />

                            {/* Auto sync model pattern */}
                            {form.watch('autoSyncSupportedModels') && (
                              <FormField
                                control={form.control}
                                name='autoSyncModelPattern'
                                render={({ field }) => (
                                  <FormItem className='mt-2 pl-6'>
                                    <FormLabel className='text-sm font-normal'>
                                      {t('channels.dialogs.fields.autoSyncModelPattern.label')}
                                    </FormLabel>
                                    <FormControl>
                                      <Input
                                        placeholder={t('channels.dialogs.fields.autoSyncModelPattern.placeholder')}
                                        {...field}
                                        value={field.value || ''}
                                        onChange={(e) => {
                                          const val = e.target.value;
                                          field.onChange(val);
                                          if (val === '') {
                                            setPatternError(null);
                                          } else if (isValidModelPattern(val)) {
                                            setPatternError(null);
                                          } else {
                                            setPatternError(t('channels.dialogs.fields.autoSyncModelPattern.invalid'));
                                          }
                                        }}
                                        className='font-mono text-sm'
                                      />
                                    </FormControl>
                                    <p className='text-muted-foreground text-xs'>
                                      {t('channels.dialogs.fields.autoSyncModelPattern.description')}
                                    </p>
                                    {patternError && <p className='text-destructive text-xs'>{patternError}</p>}
                                  </FormItem>
                                )}
                              />
                            )}
                          </div>}

                        </div>
                      </div>

                      {quickModels.length > 0 && (
                        <div className={fieldRow} data-testid='quick-models'>
                          <span className='flex items-center text-sm leading-none font-medium md:col-span-2 md:min-h-7'>
                            {t('channels.dialogs.fields.supportedModels.defaultModelsLabel')}
                          </span>
                          <div className='flex min-w-0 flex-wrap items-center gap-2 md:col-span-6'>
                            {quickModels.map((model) => (
                              <Badge key={model} asChild variant={selectedDefaultModels.includes(model) ? 'default' : 'secondary'} className='max-w-full whitespace-normal'>
                                <button
                                  type='button'
                                  className='cursor-pointer text-left break-all'
                                  title={supportedModels.includes(model) ? t('channels.dialogs.fields.supportedModels.added') : undefined}
                                  aria-pressed={selectedDefaultModels.includes(model)}
                                  onClick={() => toggleDefaultModel(model)}
                                  data-testid={`quick-model-${model}`}
                                >
                                  {model}
                                  {selectedDefaultModels.includes(model) && <span aria-hidden='true' className='ml-1'>✓</span>}
                                </button>
                              </Badge>
                            ))}
                            <Button type='button' onClick={addSelectedDefaultModels} size='sm' variant='outline' className='h-7 px-2'
                              disabled={selectedDefaultModels.length === 0} data-testid='add-selected-models-button'>
                              <Plus className='h-3.5 w-3.5' />
                              {t('channels.dialogs.buttons.addSelected')}
                            </Button>
                          </div>
                        </div>
                      )}

                      <FormField
                        control={form.control}
                        name='defaultTestModel'
                        render={({ field }) => (
                          <FormItem className={fieldRow}>
                            <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                              {t('channels.dialogs.fields.defaultTestModel.label')}
                            </FormLabel>
                            <div className='min-w-0 space-y-1 md:col-span-6'>
                              <SelectDropdown
                                defaultValue={field.value && defaultChoices.includes(field.value) ? field.value : ''}
                                onValueChange={(value) => { if (defaultChoices.includes(value)) field.onChange(value); }}
                                items={defaultChoices.map((model) => ({ value: model, label: model }))}
                                placeholder={field.value || t('channels.dialogs.fields.defaultTestModel.description')}
                                className='w-full min-w-0 *:data-[slot=select-value]:block *:data-[slot=select-value]:truncate'
                                disabled={defaultChoices.length === 0}
                                isControlled={true}
                                data-testid='default-test-model-select'
                              />
                              <FormMessage />
                            </div>
                          </FormItem>
                        )}
                      />

                      <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                        <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                          {t('channels.dialogs.userAgentPassThrough.label')}
                        </FormLabel>
                        <div className='space-y-1 md:col-span-6'>
                          <Select
                            value={passThroughUserAgent === null ? 'inherit' : passThroughUserAgent ? 'enabled' : 'disabled'}
                            onValueChange={(value) => setPassThroughUserAgent(value === 'inherit' ? null : value === 'enabled')}
                          >
                            <SelectTrigger>
                              <SelectValue placeholder={t('channels.dialogs.userAgentPassThrough.inherit')} />
                            </SelectTrigger>
                            <SelectContent>
                              <SelectItem value='inherit'>{t('channels.dialogs.userAgentPassThrough.inherit')}</SelectItem>
                              <SelectItem value='enabled'>{t('channels.dialogs.userAgentPassThrough.enabled')}</SelectItem>
                              <SelectItem value='disabled'>{t('channels.dialogs.userAgentPassThrough.disabled')}</SelectItem>
                            </SelectContent>
                          </Select>
                        </div>
                      </FormItem>

                      <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                        <div className='flex items-center gap-1.5 pt-2 md:col-span-2 md:justify-start'>
                          <FormLabel className='font-medium'>{t('channels.dialogs.retryableStatusCodes.label')}</FormLabel>
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <button
                                type='button'
                                className='text-muted-foreground hover:text-foreground inline-flex items-center'
                                aria-label={t('channels.dialogs.retryableStatusCodes.tooltip')}
                              >
                                <Info className='h-3.5 w-3.5' />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent className='max-w-sm'>
                              <p>{t('channels.dialogs.retryableStatusCodes.tooltip')}</p>
                            </TooltipContent>
                          </Tooltip>
                        </div>
                        <div className='md:col-span-6'>
                          <Input
                            value={retryableStatusCodesText}
                            onChange={(event) => setRetryableStatusCodesText(event.target.value)}
                            placeholder={t('channels.dialogs.retryableStatusCodes.placeholder')}
                            className='font-mono text-sm'
                          />
                        </div>
                      </FormItem>

                      <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                        <div className='flex items-center gap-1.5 pt-2 md:col-span-2 md:justify-start'>
                          <FormLabel className='font-medium'>{t('channels.dialogs.retryableErrorPatterns.label')}</FormLabel>
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <button
                                type='button'
                                className='text-muted-foreground hover:text-foreground inline-flex items-center'
                                aria-label={t('channels.dialogs.retryableErrorPatterns.description')}
                              >
                                <Info className='h-3.5 w-3.5' />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent className='max-w-sm'>
                              <p>{t('channels.dialogs.retryableErrorPatterns.description')}</p>
                            </TooltipContent>
                          </Tooltip>
                        </div>
                        <div className='md:col-span-6'>
                          <Textarea
                            value={retryableErrorPatternsText}
                            onChange={(event) => setRetryableErrorPatternsText(event.target.value)}
                            placeholder={t('channels.dialogs.retryableErrorPatterns.placeholder')}
                            className='min-h-[88px] resize-y font-mono text-sm'
                          />
                        </div>
                      </FormItem>

                      <FormField
                        control={form.control}
                        name='tags'
                        render={({ field }) => (
                          <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                            <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                              {t('channels.dialogs.fields.tags.label')}
                            </FormLabel>
                            <div className='space-y-1 md:col-span-6'>
                              <TagsAutocompleteInput
                                value={field.value || []}
                                onChange={field.onChange}
                                placeholder={t('channels.dialogs.fields.tags.placeholder')}
                                suggestions={allTags}
                                isLoading={isLoadingTags}
                              />
                              <p className='text-muted-foreground text-xs'>{t('channels.dialogs.fields.tags.description')}</p>
                              <FormMessage />
                            </div>
                          </FormItem>
                        )}
                      />

                      <FormField
                        control={form.control}
                        name='remark'
                        render={({ field }) => (
                          <FormItem className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
                            <FormLabel className='pt-2 font-medium md:col-span-2 md:text-right'>
                              {t('channels.dialogs.fields.remark.label')}
                            </FormLabel>
                            <div className='space-y-1 md:col-span-6'>
                              <Textarea
                                placeholder={t('channels.dialogs.fields.remark.placeholder')}
                                className='min-h-[80px] resize-y'
                                {...field}
                                value={field.value || ''}
                              />
                              <p className='text-muted-foreground text-xs'>{t('channels.dialogs.fields.remark.description')}</p>
                              <FormMessage />
                            </div>
                          </FormItem>
                        )}
                      />
                      <ChannelEgressFields
                        config={egressConfig}
                        onChange={(next) => {
                          if (strict && next.isolation !== 'strict') { setStrictAccount(undefined); setExitDraft(''); setExitSaveRejected(false); }
                          if (egressConfig.persona === 'headers' && next.persona !== 'headers') {
                            setTemplateHeaderOperations(undefined);
                            setEgressConfig({ ...next, header_template_id: originalConfig.header_template_id });
                          } else {
                            setEgressConfig(next);
                          }
                        }}
                        profiles={exits.data?.profiles ?? []}
                        nativeGeminiPrimary={selectedApiFormat === GEMINI_CONTENTS && !isAntigravityType}
                        nativeTurnRecoverySupported={nativeTurnRecoverySupported}
                        nativeTurnRecoveryReadOnly={!exits.owner}
                        disabled={isSubmitting}
                        onTemplateSelect={(template) => {
                          setEgressConfig((current) => ({
                            ...current,
                            header_template_id: template.id,
                          }));
                          // Snapshot only header operations; body and every other
                          // setting stay byte-for-byte with the existing channel.
                          setTemplateHeaderOperations(template.headerOverrideOperations);
                        }}
                        fixedExitControls={strict && <ChannelFixedExitField directory={exits.data} status={exits.status} counts={boundAccounts}
                          draft={exitDraft} onSelect={(url) => { setExitDraft(url); setExitSaveRejected(false); }}
                          reload={() => { exits.reload(); setExitSaveRejected(false); }} refreshing={exits.refreshing} disabled={isSubmitting} saveRejected={exitSaveRejected}
                          noCredential={noBindableCredential}
                          newKeysNeedAccount={ambiguousNewKey}>
                          {canMaintainExit && channelID && Number.isSafeInteger(channelID) && channelID > 0 ? <ChannelBoundExitEditor
                            key={`${exits.selectionScope}:${channelID}:${originalChoice}`} exits={exits} disabled={isSubmitting}
                            target={{ channelID, accountID: originalChoice, bindingCount: savedBindings.length }} /> : null}
                        </ChannelFixedExitField>}
                        accountControls={
                          <div className='space-y-2'>
                            <Label htmlFor='channel-egress-account' className='text-base font-bold'>{t('channels.dialogs.egress.account')}</Label>
                            <select
                              id='channel-egress-account'
                              data-testid='channel-egress-account'
                              disabled={isSubmitting || exits.status !== 'ready'}
                              className='border-input bg-background h-9 w-full rounded-md border px-3 text-base'
                              value={accountChoice}
                              onChange={(event) => {
                                const choice = event.target.value === 'keep' ? 'keep' : Number(event.target.value);
                                if (strict) { setStrictAccount(choice); setExitDraft(''); setExitSaveRejected(false); } else setStandardAccount(choice);
                              }}
                            >
                              {originalChoice === 'keep' && <option value='keep'>{t('channels.dialogs.egress.keepBindings')}</option>}
                              {allowAutomaticAccount && <option value={0}>{t('channels.fixedExit.autoAccount')}</option>}
                              {missingAccount && <option value={accountChoice} disabled>{egressAccountChanged
                                ? t('channels.fixedExit.removedOption') : t('channels.fixedExit.boundAccount', { id: accountChoice })}</option>}
                              {accountOptions.map((account) => <option key={account.id} value={account.id}>
                                {account.name}{account.site ? ` · ${account.site}` : ''}
                              </option>)}
                            </select>
                            <p className='text-muted-foreground text-sm'>{t('channels.dialogs.egress.accountHint')}</p>
                          </div>
                        }
                      />
                    </div>
                  </div>
                </form>
              </Form>
            </div>

            {/* Expandable Side Panel */}
            <div
              className='border-border relative flex min-h-0 flex-col overflow-hidden border-l pt-1.5 pl-4 transition-all duration-300 ease-out'
              style={{
                width: showFetchedModelsPanel || showSupportedModelsPanel || showApiKeysPanel ? '400px' : '0px',
                opacity: showFetchedModelsPanel || showSupportedModelsPanel || showApiKeysPanel ? 1 : 0,
                paddingLeft: showFetchedModelsPanel || showSupportedModelsPanel || showApiKeysPanel ? '16px' : '0px',
              }}
            >
              {/* Fetched Models Panel Content */}
              {showFetchedModelsPanel && !modelDirectoryBlocked && <div className='flex h-full min-h-0 flex-col'>
                <div className='mb-3 flex items-center justify-between'>
                  <h3 className='text-sm font-semibold'>{t('channels.dialogs.fields.supportedModels.fetchedModelsLabel')}</h3>
                  <Button type='button' variant='ghost' size='sm' className='h-6 w-6 p-0' onClick={closeFetchedModelsPanel}>
                    <ChevronLeft className='h-4 w-4' />
                  </Button>
                </div>

                {/* Search */}
                <div className='relative mb-3'>
                  <Search className='text-muted-foreground absolute top-1/2 left-2 h-4 w-4 -translate-y-1/2' />
                  <Input
                    placeholder={t('channels.dialogs.fields.supportedModels.searchPlaceholder')}
                    value={fetchedModelsSearch}
                    onChange={(e) => setFetchedModelsSearch(e.target.value)}
                    className='h-8 pl-8 text-sm'
                  />
                </div>

                {/* Filter and Actions */}
                <div className='mb-3 flex items-center justify-between gap-2'>
                  <div className='flex flex-col gap-1.5'>
                    <label className='flex cursor-pointer items-center gap-2 text-xs'>
                      <Checkbox
                        checked={showNotAddedModelsOnly}
                        onCheckedChange={(checked) => setShowNotAddedModelsOnly(checked === true)}
                      />
                      {t('channels.dialogs.fields.supportedModels.showNotAddedOnly')}
                    </label>
                    {watchedAutoSync && watchedAutoSyncPattern && !patternError && (
                      <label className='flex cursor-pointer items-center gap-2 text-xs'>
                        <Checkbox checked={applyPatternFilter} onCheckedChange={(checked) => setApplyPatternFilter(checked === true)} />
                        {t('channels.dialogs.fields.supportedModels.filterByPattern')}
                      </label>
                    )}
                  </div>
                  <div className='flex gap-1'>
                    <Button type='button' variant='outline' size='sm' className='h-6 px-2 text-xs' onClick={selectAllFilteredModels}>
                      {t('channels.dialogs.buttons.selectAll')}
                    </Button>
                    <Button type='button' variant='outline' size='sm' className='h-6 px-2 text-xs' onClick={deselectAllFetchedModels}>
                      {t('channels.dialogs.buttons.deselectAll')}
                    </Button>
                  </div>
                </div>

                {/* Model List */}
                <div ref={fetchedModelsParentRef} className='min-h-0 flex-1 overflow-auto pr-3'>
                  <div
                    style={{
                      height: `${fetchedModelsVirtualizer.getTotalSize()}px`,
                      width: '100%',
                      position: 'relative',
                    }}
                  >
                    {fetchedModelsVirtualizer.getVirtualItems().map((virtualItem) => {
                      const model = filteredFetchedModels[virtualItem.index];
                      const isAdded = supportedModels.includes(model);
                      const isSelected = selectedFetchedModels.includes(model);
                      return (
                        <div
                          key={virtualItem.key}
                          style={{
                            position: 'absolute',
                            top: 0,
                            left: 0,
                            width: '100%',
                            height: `${virtualItem.size}px`,
                            transform: `translateY(${virtualItem.start}px)`,
                          }}
                        >
                          <FetchedModelItem
                            model={model}
                            isAdded={isAdded}
                            isSelected={isSelected}
                            onToggle={() => toggleFetchedModelSelection(model)}
                            addedLabel={t('channels.dialogs.fields.supportedModels.added')}
                            willRemoveLabel={t('channels.dialogs.fields.supportedModels.willRemove')}
                          />
                        </div>
                      );
                    })}
                  </div>
                </div>

                {/* Action Buttons */}
                <div className='mt-2 flex gap-2 border-t pt-2'>
                  <Button
                    type='button'
                    className='flex-1'
                    size='sm'
                    onClick={addSelectedFetchedModels}
                    disabled={selectedFetchedModels.length === 0}
                  >
                    {selectedFetchedModels.some((model) => supportedModels.includes(model))
                      ? t('channels.dialogs.buttons.confirmSelection')
                      : t('channels.dialogs.buttons.addSelectedCount', { count: selectedFetchedModels.length })}
                  </Button>
                  <Button
                    type='button'
                    variant='outline'
                    className='flex-1'
                    size='sm'
                    onClick={removeDeprecatedModels}
                    disabled={deprecatedModelsCount === 0}
                  >
                    <Trash2 className='mr-1 h-4 w-4' />
                    {t('channels.dialogs.buttons.removeDeprecated', { count: deprecatedModelsCount })}
                  </Button>
                </div>
              </div>}

              {showFetchedModelsPanel && showSupportedModelsPanel && <div className='border-border my-2 border-t' />}

              {/* API Keys Panel Content */}
              <div
                className={`flex h-full min-h-0 flex-col transition-opacity duration-200 ${showApiKeysPanel ? 'opacity-100' : 'pointer-events-none absolute opacity-0'}`}
              >
                <div className='mb-3 flex items-center justify-between'>
                  <h3 className='text-sm font-semibold'>{t('channels.dialogs.fields.apiKey.panelTitle', { count: apiKeysCount })}</h3>
                  <Button type='button' variant='ghost' size='sm' className='h-6 w-6 p-0' onClick={closeApiKeysPanel}>
                    <ChevronLeft className='h-4 w-4' />
                  </Button>
                </div>

                <p className='text-muted-foreground mb-3 text-xs'>{t('channels.dialogs.fields.apiKey.panelDescription')}</p>

                {/* Search */}
                <div className='relative mb-3'>
                  <Search className='text-muted-foreground absolute top-1/2 left-2 h-4 w-4 -translate-y-1/2' />
                  <Input
                    placeholder={t('channels.dialogs.fields.apiKey.searchPlaceholder')}
                    value={apiKeysSearch}
                    onChange={(e) => setApiKeysSearch(e.target.value)}
                    className='h-8 pl-8 text-sm'
                  />
                </div>

                {/* Keys List */}
                <ScrollArea className='min-h-0 flex-1' type='always'>
                  <div className='space-y-1 pr-3'>
                    {(() => {
                      const validKeys = [...new Set((apiKeys || []).map((key) => key.trim()).filter((key) => key.length > 0))];
                      const isLastKey = validKeys.length <= 1;
                      const enabledKeysCount = validKeys.filter((k) => savedAPIKeySet.has(k) && !disabledKeySet.has(k)).length;
                      return validKeys
                        .filter((k) => {
                          if (!apiKeysSearch.trim()) return true;
                          const search = apiKeysSearch.trim().toLowerCase();
                          return k.toLowerCase().includes(search) || k.slice(-4).toLowerCase().includes(search);
                        })
                        .map((key) => {
                          const isSelected = selectedKeysToRemove.has(key);
                          const isDisabled = disabledKeySet.has(key);
                          const isSavedKey = savedAPIKeySet.has(key);
                          const masked = key.length > 8 ? `${key.slice(0, 4)}****${key.slice(-4)}` : `****${key.slice(-4)}`;

                          return (
                            <div key={key} className='hover:bg-accent flex items-center justify-between gap-2 rounded-md p-2 text-sm'>
                              <div className='flex min-w-0 items-center gap-2'>
                                <Checkbox
                                  checked={isSelected}
                                  disabled={isLastKey}
                                  onCheckedChange={(checked) => {
                                    setSelectedKeysToRemove((prev) => {
                                      const next = new Set(prev);
                                      if (checked) {
                                        next.add(key);
                                      } else {
                                        next.delete(key);
                                      }
                                      return next;
                                    });
                                  }}
                                  aria-label={t('common.columns.selectRow')}
                                />

                                <div className='min-w-0'>
                                  <div className='flex min-w-0 items-center gap-2'>
                                    <code className='bg-muted shrink-0 rounded px-2 py-0.5 font-mono text-xs'>{masked}</code>
                                    {isDisabled && (
                                      <Badge variant='destructive' className='h-5 px-2 text-[10px]'>
                                        {t('channels.dialogs.fields.apiKey.disabled')}
                                      </Badge>
                                    )}
                                  </div>
                                  {isDisabled && (
                                    <p className='text-muted-foreground mt-1 text-xs'>{t('channels.dialogs.fields.apiKey.disabledHint')}</p>
                                  )}
                                </div>
                              </div>

                              <div className='flex items-center gap-1'>
                                {/* Disable / Enable button — only for keys saved in backend */}
                                {isSavedKey &&
                                  (isDisabled ? (
                                    <Popover
                                      open={confirmDisableKey === key}
                                      onOpenChange={(isOpen) => setConfirmDisableKey(isOpen ? key : null)}
                                    >
                                      <PopoverTrigger asChild>
                                        <Button type='button' variant='ghost' size='sm' className='h-7 w-7 p-0'>
                                          <RefreshCw className='h-4 w-4' />
                                        </Button>
                                      </PopoverTrigger>
                                      <PopoverContent className='w-72'>
                                        <div className='flex flex-col gap-3'>
                                          <p className='text-sm'>{t('channels.dialogs.fields.apiKey.confirmEnable')}</p>
                                          <div className='flex justify-end gap-2'>
                                            <Button size='sm' variant='outline' onClick={() => setConfirmDisableKey(null)}>
                                              {t('common.buttons.cancel')}
                                            </Button>
                                            <Button
                                              size='sm'
                                              onClick={async () => {
                                                if (!currentRow?.id) return;
                                                await enableAPIKey.mutateAsync({ channelID: currentRow.id, key });
                                                setConfirmDisableKey(null);
                                              }}
                                            >
                                              {t('common.buttons.confirm')}
                                            </Button>
                                          </div>
                                        </div>
                                      </PopoverContent>
                                    </Popover>
                                  ) : enabledKeysCount <= 1 ? (
                                    <Tooltip>
                                      <TooltipTrigger asChild>
                                        <span className='inline-flex'>
                                          <Button type='button' variant='ghost' size='sm' className='text-muted-foreground h-7 w-7 p-0' disabled>
                                            <Ban className='h-4 w-4' />
                                          </Button>
                                        </span>
                                      </TooltipTrigger>
                                      <TooltipContent>
                                        <p>{t('channels.dialogs.fields.apiKey.mustKeepOneEnabled')}</p>
                                      </TooltipContent>
                                    </Tooltip>
                                  ) : (
                                    <Popover
                                      open={confirmDisableKey === key}
                                      onOpenChange={(isOpen) => setConfirmDisableKey(isOpen ? key : null)}
                                    >
                                      <PopoverTrigger asChild>
                                        <Button type='button' variant='ghost' size='sm' className='text-orange-500 h-7 w-7 p-0' disabled={disableAPIKey.isPending || isFetchingDisabledKeys}>
                                          <Ban className='h-4 w-4' />
                                        </Button>
                                      </PopoverTrigger>
                                      <PopoverContent className='w-72'>
                                        <div className='flex flex-col gap-3'>
                                          <p className='text-sm'>{t('channels.dialogs.fields.apiKey.confirmDisable')}</p>
                                          <div className='flex justify-end gap-2'>
                                            <Button size='sm' variant='outline' onClick={() => setConfirmDisableKey(null)}>
                                              {t('common.buttons.cancel')}
                                            </Button>
                                            <Button
                                              size='sm'
                                              disabled={disableAPIKey.isPending || isFetchingDisabledKeys}
                                              onClick={async () => {
                                                if (!currentRow?.id) return;
                                                await disableAPIKey.mutateAsync({ channelID: currentRow.id, key });
                                                setConfirmDisableKey(null);
                                              }}
                                            >
                                              {t('common.buttons.confirm')}
                                            </Button>
                                          </div>
                                        </div>
                                      </PopoverContent>
                                    </Popover>
                                  ))}

                                {/* Delete button */}
                                {isLastKey ? (
                                  <Tooltip>
                                    <TooltipTrigger asChild>
                                      <span className='inline-flex'>
                                        <Button
                                          type='button'
                                          variant='ghost'
                                          size='sm'
                                          className='text-muted-foreground h-7 w-7 p-0'
                                          disabled
                                        >
                                          <Trash2 className='h-4 w-4' />
                                        </Button>
                                      </span>
                                    </TooltipTrigger>
                                    <TooltipContent>
                                      <p>{t('channels.dialogs.fields.apiKey.mustKeepOne')}</p>
                                    </TooltipContent>
                                  </Tooltip>
                                ) : (
                                  <Popover
                                    open={confirmRemoveKey === key}
                                    onOpenChange={(isOpen) => setConfirmRemoveKey(isOpen ? key : null)}
                                  >
                                    <PopoverTrigger asChild>
                                      <Button type='button' variant='ghost' size='sm' className='text-destructive h-7 w-7 p-0'>
                                        <Trash2 className='h-4 w-4' />
                                      </Button>
                                    </PopoverTrigger>
                                    <PopoverContent className='w-72'>
                                      <div className='flex flex-col gap-3'>
                                        <p className='text-sm'>{t('channels.dialogs.fields.apiKey.confirmRemoveSingle')}</p>
                                        <div className='flex justify-end gap-2'>
                                          <Button size='sm' variant='outline' onClick={() => setConfirmRemoveKey(null)}>
                                            {t('common.buttons.cancel')}
                                          </Button>
                                          <Button size='sm' variant='destructive' onClick={() => removeApiKeys([key])}>
                                            {t('common.buttons.confirm')}
                                          </Button>
                                        </div>
                                      </div>
                                    </PopoverContent>
                                  </Popover>
                                )}
                              </div>
                            </div>
                          );
                        });
                    })()}
                  </div>
                </ScrollArea>

                {/* Action Buttons */}
                <div className='mt-2 flex gap-2 border-t pt-2'>
                  <Popover open={confirmRemoveSelectedOpen} onOpenChange={setConfirmRemoveSelectedOpen}>
                    <PopoverTrigger asChild>
                      <Button type='button' variant='destructive' size='sm' className='flex-1' disabled={selectedKeysToRemove.size === 0}>
                        <Trash2 className='mr-1 h-4 w-4' />
                        {t('channels.dialogs.fields.apiKey.removeSelected', { count: selectedKeysToRemove.size })}
                      </Button>
                    </PopoverTrigger>
                    <PopoverContent className='w-80' align='end'>
                      <div className='flex flex-col gap-3'>
                        <p className='text-sm'>
                          {t('channels.dialogs.fields.apiKey.confirmRemoveSelected', { count: selectedKeysToRemove.size })}
                        </p>
                        <div className='flex justify-end gap-2'>
                          <Button size='sm' variant='outline' onClick={() => setConfirmRemoveSelectedOpen(false)}>
                            {t('common.buttons.cancel')}
                          </Button>
                          <Button size='sm' variant='destructive' onClick={() => removeApiKeys(Array.from(selectedKeysToRemove))}>
                            {t('common.buttons.confirm')}
                          </Button>
                        </div>
                      </div>
                    </PopoverContent>
                  </Popover>

                  <Button
                    type='button'
                    variant='outline'
                    size='sm'
                    className='flex-1'
                    onClick={() => {
                      setSelectedKeysToRemove(new Set());
                      setConfirmRemoveSelectedOpen(false);
                      setConfirmRemoveKey(null);
                      setConfirmDisableKey(null);
                    }}
                    disabled={selectedKeysToRemove.size === 0}
                  >
                    {t('channels.dialogs.fields.apiKey.clearSelection')}
                  </Button>
                </div>
              </div>

              {/* Supported Models Panel Content */}
              <div
                className={`flex h-full min-h-0 flex-col transition-opacity duration-200 ${showSupportedModelsPanel ? 'opacity-100' : 'pointer-events-none absolute opacity-0'}`}
              >
                <div className='mb-3 flex items-center justify-between'>
                  <div className='flex items-center gap-2'>
                    <Button type='button' variant='ghost' size='sm' className='h-6 w-6 p-0' onClick={closeSupportedModelsPanel}>
                      <PanelLeft className='h-4 w-4' />
                    </Button>
                    <h3 className='text-sm font-semibold'>
                      {manualModels.length > 0
                        ? t('channels.dialogs.fields.supportedModels.allModelsWithManual', {
                            autoCount: Math.max(0, supportedModels.length - manualModels.length),
                            manualCount: manualModels.length,
                          })
                        : t('channels.dialogs.fields.supportedModels.allModels', { count: supportedModels.length })}
                    </h3>
                  </div>
                  <Popover open={showClearAllPopover} onOpenChange={setShowClearAllPopover}>
                    <PopoverTrigger asChild>
                      <Button type='button' variant='ghost' size='sm' className='h-6 w-6 p-0' disabled={supportedModels.length === 0}>
                        <X className='h-4 w-4' />
                      </Button>
                    </PopoverTrigger>
                    <PopoverContent className='border-destructive/50 bg-background w-80' align='end'>
                      <div className='space-y-3'>
                        <div className='space-y-1'>
                          <h4 className='leading-none font-medium'>{t('channels.dialogs.fields.supportedModels.clearAllTitle')}</h4>
                          <p className='text-muted-foreground text-sm'>
                            {t('channels.dialogs.fields.supportedModels.clearAllDescription', { count: supportedModels.length })}
                          </p>
                        </div>
                        <div className='flex justify-end gap-2'>
                          <Button type='button' variant='ghost' size='sm' onClick={() => setShowClearAllPopover(false)}>
                            {t('common.buttons.cancel')}
                          </Button>
                          <Button
                            type='button'
                            variant='destructive'
                            size='sm'
                            onClick={() => {
                              handleClearAllSupportedModels();
                              setShowClearAllPopover(false);
                            }}
                          >
                            {t('channels.dialogs.buttons.clearAll')}
                          </Button>
                        </div>
                      </div>
                    </PopoverContent>
                  </Popover>
                </div>

                {/* Search */}
                <div className='relative mb-3'>
                  <Search className='text-muted-foreground absolute top-1/2 left-2 h-4 w-4 -translate-y-1/2' />
                  <Input
                    placeholder={t('channels.dialogs.fields.supportedModels.searchPlaceholder')}
                    value={supportedModelsSearch}
                    onChange={(e) => setSupportedModelsSearch(e.target.value)}
                    className='h-8 pl-8 text-sm'
                  />
                </div>

                {/* Model List */}
                <div ref={supportedModelsParentRef} className='min-h-0 flex-1 overflow-auto pr-3'>
                  <div
                    style={{
                      height: `${supportedModelsVirtualizer.getTotalSize()}px`,
                      width: '100%',
                      position: 'relative',
                    }}
                  >
                    {supportedModelsVirtualizer.getVirtualItems().map((virtualItem) => {
                      const model = filteredSupportedModels[virtualItem.index];
                      return (
                        <div
                          key={virtualItem.key}
                          style={{
                            position: 'absolute',
                            top: 0,
                            left: 0,
                            width: '100%',
                            height: `${virtualItem.size}px`,
                            transform: `translateY(${virtualItem.start}px)`,
                          }}
                        >
                          <SupportedModelItem model={model} isManual={manualModels.includes(model)} onRemove={() => removeModel(model)} />
                        </div>
                      );
                    })}
                  </div>
                </div>
              </div>
            </div>
          </div>
          <DialogFooter className='flex-shrink-0'>
            <DialogClose asChild>
              <Button type='button' variant='outline'>{t('common.buttons.cancel')}</Button>
            </DialogClose>
            <Button
              type='submit'
              form='channel-form'
              disabled={isSubmitting || supportedModels.length === 0 || exitBlocked || newRecoveryChoiceBlocked}
              data-testid='channel-submit-button'
            >
              {isSubmitting
                ? isEdit
                  ? t('common.buttons.editing')
                  : t('common.buttons.creating')
                : isEdit
                  ? t('common.buttons.edit')
                  : t('common.buttons.create')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  );
}
