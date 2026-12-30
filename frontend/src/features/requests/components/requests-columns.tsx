'use client';

import { format } from 'date-fns';
import { ColumnDef } from '@tanstack/react-table';
import { IconArrowsExchange, IconArrowsJoin2, IconRoute } from '@tabler/icons-react';
import { Ban, FileText } from 'lucide-react';
import { zhCN, enUS } from 'date-fns/locale';
import type { EgressChannel, Credential } from '@/features/axo-egress/data/egress';
import { deriveRowHealthDisplay } from '@/features/system/data/proxy-health';
import { inspectPresetAddress } from '@/features/system/data/proxy-preset-address';
import { useProxyDisplayData } from '@/features/system/components/proxy-display-context';
import { ProxyLocation } from '@/features/system/components/proxy-location';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { extractNumberID } from '@/lib/utils';
import { formatDuration } from '@/utils/format-duration';
import { usePaginationSearch } from '@/hooks/use-pagination-search';
import { usePermissions } from '@/hooks/usePermissions';
import { useAuthStore } from '@/stores/authStore';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { DataTableColumnHeader } from '@/components/data-table-column-header';
import { useGeneralSettings, useSecuritySettings, useUpdateSecuritySettings } from '@/features/system/data/system';
import { useRequestPermissions } from '../../../hooks/useRequestPermissions';
import { Request } from '../data/schema';
import { REQUEST_SOURCE_ALL } from '../utils/request-source-filter';
import { calculateTokensPerSecond, getTokensPerSecondValue } from '../utils/tokens-per-second';
import { getStatusColor } from './help';
import { ReasoningEffortBadge } from './reasoning-effort-badge';
import { RequestCaller } from './request-caller';
import { RequestUserAgent } from './request-user-agent';

interface UseRequestsColumnsOptions {
  onBodyClick?: (requestId: string, index: number) => void;
  onViewDetail?: (requestId: string) => void;
  egressChannels?: ReadonlyMap<number, EgressChannel>;
  waitingRequests?: Record<string, string>;
}
type RequestProxyRoute = Pick<Credential, 'effective_proxy' | 'proxy_source'>;
type RequestExecutionNode = NonNullable<NonNullable<NonNullable<Request['executions']>['edges'][number]>['node']>;

function getRequestExecutions(request: Pick<Request, 'executions'>): RequestExecutionNode[] {
  const edges = request.executions?.edges;
  if (!edges?.length) return [];
  const executions: RequestExecutionNode[] = [];
  for (const edge of edges) {
    if (edge.node) executions.push(edge.node);
  }
  return executions;
}

function executionNumericID(id?: string): number {
  const numeric = id ? Number(extractNumberID(id)) : NaN;
  return Number.isSafeInteger(numeric) && numeric > 0 ? numeric : NaN;
}

function compareExecutionRecency(
  a: { id?: string; createdAt?: Date | string },
  b: { id?: string; createdAt?: Date | string },
): number {
  const timeA = a.createdAt ? new Date(a.createdAt).getTime() : Number.NaN;
  const timeB = b.createdAt ? new Date(b.createdAt).getTime() : Number.NaN;
  if (Number.isFinite(timeA) && Number.isFinite(timeB) && timeA !== timeB) {
    return timeA - timeB;
  }
  if (Number.isFinite(timeA) !== Number.isFinite(timeB)) {
    return Number.isFinite(timeA) ? 1 : -1;
  }
  const idA = executionNumericID(a.id);
  const idB = executionNumericID(b.id);
  if (Number.isFinite(idA) && Number.isFinite(idB) && idA !== idB) {
    return idA - idB;
  }
  if (Number.isFinite(idA) !== Number.isFinite(idB)) {
    return Number.isFinite(idA) ? 1 : -1;
  }
  return 0;
}

function resolveFinalExecution(request: Pick<Request, 'executions'>): RequestExecutionNode | undefined {
  const edges = request.executions?.edges;
  if (!edges?.length) return undefined;
  let latest: RequestExecutionNode | undefined;
  for (const edge of edges) {
    const execution = edge.node;
    if (!execution) continue;
    if (!latest || compareExecutionRecency(execution, latest) > 0) {
      latest = execution;
    }
  }
  return latest;
}

export function resolveRequestChannel(request: Pick<Request, 'channel' | 'executions'>) {
  const finalExecution = resolveFinalExecution(request);
  return finalExecution?.channel ?? request.channel;
}

export interface RequestModelDisplay {
  requestedModel: string;
  executedModel: string | null;
  isMapped: boolean;
  hasMultipleExecutions: boolean;
  hasDistinctAttemptModels: boolean;
  sortedExecutions: RequestExecutionNode[];
  finalExecution?: RequestExecutionNode;
  totalExecutions: number;
}

export function resolveRequestModelDisplay(request: Pick<Request, 'modelID' | 'executions'>): RequestModelDisplay {
  const requestedModel = request.modelID?.trim() ?? '';
  const executions = getRequestExecutions(request);
  const sortedExecutions = [...executions].sort((a, b) => compareExecutionRecency(b, a));
  const finalExecution = sortedExecutions[0];
  const executedModel = finalExecution?.modelID?.trim() || null;
  const isMapped = Boolean(executedModel && executedModel !== requestedModel);

  const distinctAttemptModels = new Set(
    sortedExecutions
      .map((exe) => exe.modelID?.trim() ?? '')
      .filter((id) => id.length > 0),
  );
  const hasDistinctAttemptModels =
    distinctAttemptModels.size > 1 ||
    (!isMapped && Array.from(distinctAttemptModels).some((id) => id !== requestedModel));

  const totalExecutions = Math.max(sortedExecutions.length, request.executions?.totalCount ?? 0);
  const hasMultipleExecutions = totalExecutions > 1;

  return {
    requestedModel,
    executedModel,
    isMapped,
    hasMultipleExecutions,
    hasDistinctAttemptModels,
    sortedExecutions,
    finalExecution,
    totalExecutions,
  };
}

function canonicalProxyRouteKey(raw: string): string | null {
  const trimmed = raw.trim();
  const address = inspectPresetAddress(trimmed);
  if (!address?.endpoint) return null;
  const authority = /^[a-z][a-z\d+.-]*:\/\/([^/?#\\\s]+)/i.exec(trimmed)?.[1] ?? '';
  const lastAt = authority.lastIndexOf('@');
  const userinfo = lastAt >= 0 ? `${authority.slice(0, lastAt)}@` : '';
  return `${address.scheme}://${userinfo}${address.endpoint}`;
}

export function resolveRequestProxyRoute(request: Request, egressChannels?: ReadonlyMap<number, EgressChannel>): RequestProxyRoute | null {
  if (!egressChannels) return null;

  const finalExecution = resolveFinalExecution(request);
  const channel = finalExecution ? finalExecution.channel : request.channel;
  const channelID = channel?.id ? Number(extractNumberID(channel.id)) : NaN;
  if (!Number.isSafeInteger(channelID) || channelID <= 0) return null;

  const credentials = egressChannels.get(channelID)?.credentials.filter((credential) => credential.enabled) ?? [];
  if (!credentials.length) return null;

  const routeKeys = credentials.map((credential) => {
    const value = credential.effective_proxy?.trim();
    const source = credential.proxy_source;
    const knownSource = source === 'account' || source === 'channel' || source === 'environment';
    if (!value || !knownSource || value === 'direct' || value === 'unconfigured') return null;
    return canonicalProxyRouteKey(value);
  });
  if (routeKeys.some((key) => key === null) || new Set(routeKeys).size !== 1) return null;

  const value = credentials[0].effective_proxy?.trim();
  const source = credentials[0].proxy_source;
  return value && source ? { effective_proxy: value, proxy_source: source } : null;
}

export function useCanViewRequestProxyIP(): boolean {
  const { user, isOwner } = usePermissions();
  const auth = useAuthStore((state) => state.auth);
  const requestPermissions = useRequestPermissions();
  return requestPermissions.canViewChannels && !!auth.accessToken && auth.user?.isOwner === true && isOwner && auth.user.id === user?.id;
}

export function RequestProxyIPCell({
  request,
  egressChannels,
}: {
  request: Request;
  egressChannels?: ReadonlyMap<number, EgressChannel>;
}) {
  const { rows: proxyRows, health: proxyHealth, now: proxyHealthNow } = useProxyDisplayData();
  const route = resolveRequestProxyRoute(request, egressChannels);
  const address = route?.effective_proxy ? inspectPresetAddress(route.effective_proxy) : null;
  if (!address?.endpoint || !proxyHealth) return <span className='text-muted-foreground text-xs'>—</span>;

  const display = deriveRowHealthDisplay(proxyHealth, proxyRows.get(address.endpoint), false, proxyHealthNow);
  return display.state === 'available'
    ? <ProxyLocation display={display} />
    : <span className='text-muted-foreground text-xs'>—</span>;
}

export const MODEL_ID_COLUMN = 'modelID' as const;

export function requestDisplayStatus(request: Pick<Request, 'id' | 'status'>, waits?: Record<string, string>) {
  if (request.status !== 'processing' || !waits) return request.status;
  const stage = waits[extractNumberID(request.id)];
  return stage === 'recovering' ? stage : request.status;
}

function getRetryChannelButtonStyle(status: string): string {
  const base = getStatusColor(status);
  switch (status) {
    case 'completed':
      return `${base} border-green-200 hover:bg-green-200/70 dark:border-green-800/50 dark:bg-green-900/30 dark:text-green-300 dark:hover:bg-green-900/50`;
    case 'failed':
      return `${base} border-red-200 hover:bg-red-200/70 dark:border-red-800/50 dark:bg-red-900/30 dark:text-red-300 dark:hover:bg-red-900/50`;
    case 'recovering':
    case 'pending':
      return `${base} border-yellow-200 hover:bg-yellow-200/70 dark:border-yellow-800/50 dark:bg-yellow-900/30 dark:text-yellow-300 dark:hover:bg-yellow-900/50`;
    case 'processing':
      return `${base} border-blue-200 hover:bg-blue-200/70 dark:border-blue-800/50 dark:bg-blue-900/30 dark:text-blue-300 dark:hover:bg-blue-900/50`;
    default:
      return `${base} border-gray-200 hover:bg-gray-200/70 dark:border-gray-700 dark:bg-gray-800/60 dark:text-gray-300 dark:hover:bg-gray-800`;
  }
}

export function RequestChannelCell({
  request,
  waitingRequests,
}: {
  request: Request;
  waitingRequests?: Record<string, string>;
}) {
  const { t, i18n } = useTranslation();
  const executions = getRequestExecutions(request);
  const finalExecution = resolveFinalExecution(request);
  const channel = finalExecution?.channel ?? request.channel;

  if (!channel) return <span className='text-muted-foreground font-mono text-xs'>-</span>;

  const channelName = channel.name || t('requests.columns.unknown');
  const hasMultipleChannels = executions.some((exe) => exe.channel?.id && exe.channel.id !== channel.id);

  if (executions.length > 1 || hasMultipleChannels) {
    const locale = i18n.language.startsWith('zh') ? zhCN : enUS;
    const sortedExecutions = [...executions].sort((a, b) => compareExecutionRecency(b, a));
    const finalStatus = requestDisplayStatus(request, waitingRequests) || finalExecution?.status || '';
    const isFailed = finalStatus === 'failed';

    return (
      <Tooltip>
        <TooltipTrigger asChild>
          <button
            type='button'
            data-status={finalStatus || 'unknown'}
            className={`flex w-fit cursor-help items-center gap-1.5 rounded-lg border px-2 py-0.5 text-xs font-medium transition-colors ${getRetryChannelButtonStyle(finalStatus)}`}
          >
            <span>{channelName}</span>
            <IconArrowsJoin2 className='h-3.5 w-3.5 opacity-80' />
          </button>
        </TooltipTrigger>
        <TooltipContent
          side='right'
          className={
            isFailed
              ? 'border-red-200 bg-white p-0 dark:border-red-800/50 dark:bg-zinc-900'
              : 'border-border bg-white p-0 dark:bg-zinc-900'
          }
        >
          <div className='flex min-w-[240px] flex-col'>
            <div
              className={
                isFailed
                  ? 'flex flex-col gap-1 border-b bg-red-50/50 p-3 dark:bg-red-900/10'
                  : 'bg-muted/40 flex flex-col gap-1 border-b p-3'
              }
            >
              <div
                className={
                  isFailed
                    ? 'flex items-center gap-2 text-xs font-bold tracking-wider text-red-900 uppercase dark:text-red-300'
                    : 'text-foreground flex items-center gap-2 text-xs font-bold tracking-wider uppercase'
                }
              >
                <IconArrowsJoin2 className='h-3.5 w-3.5' />
                {t('requests.columns.retryProcess')}
              </div>
            </div>
            <div className='flex flex-col gap-1 p-2'>
              {sortedExecutions.map((exe, idx) => {
                const exeDate = exe.createdAt ? new Date(exe.createdAt) : null;
                return (
                  <div
                    key={exe.id || idx}
                    className='hover:bg-muted/50 flex items-center gap-2 rounded-md px-2 py-1.5 transition-colors'
                  >
                    <Badge className={`${getStatusColor(exe.status || '')} h-5 shrink-0 px-1.5 text-[10px] font-bold uppercase`}>
                      {exe.status ? t(`requests.status.${exe.status}`) : t('requests.columns.unknown')}
                    </Badge>
                    <div className='flex min-w-0 flex-col'>
                      <span className='text-foreground truncate text-xs font-semibold'>
                        {exe.channel?.name || t('requests.columns.unknown')}
                      </span>
                      {exeDate && Number.isFinite(exeDate.getTime()) && (
                        <span className='text-muted-foreground text-[10px]'>
                          {format(exeDate, 'HH:mm:ss', { locale })}
                        </span>
                      )}
                    </div>
                  </div>
                );
              })}
            </div>
          </div>
        </TooltipContent>
      </Tooltip>
    );
  }

  return <span className='font-mono text-xs'>{channelName}</span>;
}

export function RequestModelCell({
  request,
  waitingRequests,
}: {
  request: Request;
  waitingRequests?: Record<string, string>;
}) {
  const { t, i18n } = useTranslation();
  const {
    requestedModel,
    executedModel,
    isMapped,
    hasDistinctAttemptModels,
    sortedExecutions,
    finalExecution,
    totalExecutions,
  } = resolveRequestModelDisplay(request);

  const requestedLabel = requestedModel || t('requests.columns.unknown');
  const displayStatus = requestDisplayStatus(request, waitingRequests);
  const showAttemptsInTooltip =
    sortedExecutions.length > 1 || (displayStatus === 'recovering' && sortedExecutions.length > 0);
  const showInteractiveModel = isMapped || hasDistinctAttemptModels;

  const inboundFormat = request.format;
  const outboundFormat = finalExecution?.format;
  const passThroughApplied = sortedExecutions.some((execution) => execution.passThroughApplied);
  // Orange is reserved for a confirmed mismatch: a missing format on either
  // side is "unknown" and stays muted.
  const formatsComparable = Boolean(inboundFormat && outboundFormat);
  const outboundProtocolMatches = formatsComparable && outboundFormat === inboundFormat;
  const outboundProtocolTooltip = !formatsComparable
    ? t('requests.tooltips.outboundProtocolUnknown')
    : outboundProtocolMatches
      ? t('requests.tooltips.outboundProtocolMatching', { protocol: outboundFormat })
      : t('requests.tooltips.outboundProtocolConverted', { protocol: outboundFormat });

  const locale = i18n.language.startsWith('zh') ? zhCN : enUS;

  const modelLabel = showInteractiveModel ? (
    <Tooltip>
      <TooltipTrigger asChild>
        <button
          type='button'
          data-mapped={isMapped ? 'true' : 'false'}
          data-requested-model={requestedModel}
          data-executed-model={executedModel ?? ''}
          aria-label={
            isMapped && executedModel
              ? t('requests.model.mappedAria', { requested: requestedLabel, executed: executedModel })
              : t('requests.model.retryAria', { requested: requestedLabel })
          }
          className='hover:bg-muted/60 focus-visible:ring-ring -ml-1 inline-flex w-fit max-w-[256px] cursor-help items-center gap-1 rounded-md px-1 py-0.5 text-left font-mono text-xs transition-colors focus-visible:ring-1 focus-visible:outline-none'
        >
          {isMapped && executedModel ? (
            <>
              <span className='max-w-[96px] shrink-0 truncate rounded border border-amber-200/90 bg-amber-50 px-1.5 py-px text-[11px] leading-4 font-medium text-amber-800 dark:border-amber-800/60 dark:bg-amber-950/45 dark:text-amber-300'>
                {requestedLabel}
              </span>
              <span aria-hidden='true' className='text-muted-foreground/75 shrink-0 text-[11px] select-none'>
                →
              </span>
              <span className='text-foreground min-w-0 truncate font-medium'>{executedModel}</span>
            </>
          ) : (
            <span className='text-foreground min-w-0 truncate font-medium'>{requestedLabel}</span>
          )}
          {hasDistinctAttemptModels && (
            <IconArrowsJoin2 aria-hidden='true' className='text-muted-foreground h-3 w-3 shrink-0' />
          )}
        </button>
      </TooltipTrigger>
      <TooltipContent side='right' className='border-border bg-popover text-popover-foreground p-0'>
        <div className='flex max-w-[440px] min-w-[240px] flex-col'>
          <div className='bg-muted/40 flex flex-col gap-1.5 px-3 py-2.5'>
            <div className='flex items-start justify-between gap-3 text-xs'>
              <span className='text-muted-foreground shrink-0 whitespace-nowrap'>
                {t('requests.columns.requestedModelId')}
              </span>
              <span className='text-foreground min-w-0 text-right font-mono font-medium break-all'>
                {requestedLabel}
              </span>
            </div>
            {executedModel && (
              <div className='flex items-start justify-between gap-3 text-xs'>
                <span className='text-muted-foreground shrink-0 whitespace-nowrap'>
                  {t('requests.columns.executedModelId')}
                </span>
                <span
                  className={
                    isMapped
                      ? 'min-w-0 rounded bg-amber-100 px-1.5 py-0.5 text-right font-mono font-semibold break-all text-amber-900 dark:bg-amber-900/40 dark:text-amber-200'
                      : 'text-foreground min-w-0 text-right font-mono font-medium break-all'
                  }
                >
                  {executedModel}
                </span>
              </div>
            )}
          </div>
          {showAttemptsInTooltip && (
            <div className='border-t'>
              <div className='text-muted-foreground flex items-center justify-between gap-2 px-3 pt-2 pb-1 text-[11px] font-semibold tracking-wider uppercase'>
                <span className='flex items-center gap-1.5'>
                  <IconArrowsJoin2 className='h-3.5 w-3.5' />
                  {t('requests.columns.retryProcess')}
                </span>
                {totalExecutions > sortedExecutions.length && (
                  <span className='font-normal tracking-normal normal-case'>
                    {t('requests.model.attemptsSummary', { shown: sortedExecutions.length, total: totalExecutions })}
                  </span>
                )}
              </div>
              <div className='flex flex-col gap-1 px-2 pb-2'>
                {sortedExecutions.map((exe, idx) => {
                  const exeDate = exe.createdAt ? new Date(exe.createdAt) : null;
                  const timeText =
                    exeDate && Number.isFinite(exeDate.getTime()) ? format(exeDate, 'HH:mm:ss', { locale }) : null;
                  const meta = [exe.channel?.name?.trim() || null, timeText].filter(Boolean).join(' · ');
                  return (
                    <div
                      key={exe.id || idx}
                      className='hover:bg-muted/50 flex items-center gap-2 rounded-md px-2 py-1 transition-colors'
                    >
                      <Badge className={`${getStatusColor(exe.status || '')} h-5 shrink-0 px-1.5 text-[10px] font-bold uppercase`}>
                        {exe.status ? t(`requests.status.${exe.status}`) : t('requests.columns.unknown')}
                      </Badge>
                      <div className='flex min-w-0 flex-col'>
                        <span className='text-foreground truncate font-mono text-xs font-semibold'>
                          {exe.modelID?.trim() || t('requests.columns.unknown')}
                        </span>
                        {meta && <span className='text-muted-foreground truncate text-[10px]'>{meta}</span>}
                      </div>
                    </div>
                  );
                })}
              </div>
            </div>
          )}
        </div>
      </TooltipContent>
    </Tooltip>
  ) : (
    <span className='block w-fit max-w-[256px] truncate font-mono text-xs font-medium' title={requestedLabel}>
      {requestedLabel}
    </span>
  );

  return (
    <div className='flex min-w-[160px] flex-col gap-1'>
      {modelLabel}
      <div className='flex items-center gap-1.5'>
        <ReasoningEffortBadge execution={finalExecution} inbound={request.reasoningEffort} />
        <Tooltip>
          <TooltipTrigger asChild>
            <span
              className={`inline-flex h-5 w-5 items-center justify-center ${
                !formatsComparable
                  ? 'text-muted-foreground/45'
                  : outboundProtocolMatches
                    ? 'text-emerald-700 dark:text-emerald-300'
                    : 'text-orange-700 dark:text-orange-300'
              }`}
              tabIndex={0}
              role='img'
              aria-label={outboundProtocolTooltip}
            >
              <IconArrowsExchange className='h-3.5 w-3.5' />
            </span>
          </TooltipTrigger>
          <TooltipContent>{outboundProtocolTooltip}</TooltipContent>
        </Tooltip>
        <Tooltip>
          <TooltipTrigger asChild>
            <span
              className={`inline-flex h-5 w-5 items-center justify-center ${
                passThroughApplied ? 'text-amber-700 dark:text-amber-300' : 'text-muted-foreground/45'
              }`}
              tabIndex={0}
              role='img'
              aria-label={t(passThroughApplied ? 'requests.tooltips.passThroughApplied' : 'requests.tooltips.passThroughNotApplied')}
            >
              <IconRoute className='h-3.5 w-3.5' />
            </span>
          </TooltipTrigger>
          <TooltipContent>{t(passThroughApplied ? 'requests.tooltips.passThroughApplied' : 'requests.tooltips.passThroughNotApplied')}</TooltipContent>
        </Tooltip>
      </div>
    </div>
  );
}

export function useRequestsColumns(options?: UseRequestsColumnsOptions): ColumnDef<Request>[] {
  const { t, i18n } = useTranslation();
  const locale = i18n.language === 'zh' ? zhCN : enUS;
  const permissions = useRequestPermissions();
  const { hasSystemScope } = usePermissions();
  const canViewProxyIP = useCanViewRequestProxyIP();
  const { data: settings } = useGeneralSettings();
  const { data: securitySettings } = useSecuritySettings();
  const updateSecuritySettings = useUpdateSecuritySettings();
  const { navigateWithSearch } = usePaginationSearch({ defaultPageSize: 20 });
  const canManageSecuritySettings = hasSystemScope('write_settings');

  const blockedIPs = securitySettings?.blockedIPs ?? [];
  const showIPBanIcon = securitySettings?.showRequestLogIPBanIcon === true;

  const normalizeBlockedIPs = (ips: string[]) => Array.from(new Set(ips.map((ip) => ip.trim()).filter((ip) => ip.length > 0)));

  const handleBlockIP = async (clientIP: string) => {
    const normalizedIP = clientIP.trim();
    if (!normalizedIP) return;

    const nextBlockedIPs = normalizeBlockedIPs([...blockedIPs, normalizedIP]);
    if (nextBlockedIPs.length === blockedIPs.length && blockedIPs.includes(normalizedIP)) {
      toast.info(t('requests.actions.ipAlreadyBlocked'));
      return;
    }

    await updateSecuritySettings.mutateAsync({ blockedIPs: nextBlockedIPs });
  };

  const handleUnblockIP = async (clientIP: string) => {
    const normalizedIP = clientIP.trim();
    if (!normalizedIP) return;

    await updateSecuritySettings.mutateAsync({ blockedIPs: blockedIPs.filter((ip) => ip.trim() !== normalizedIP) });
  };

  const openDetail = (requestId: string) => {
    if (options?.onViewDetail) {
      options.onViewDetail(requestId);
      return;
    }

    navigateWithSearch({
      to: '/project/requests/$requestId',
      params: { requestId },
    });
  };

  const columns: ColumnDef<Request>[] = [
    {
      accessorKey: 'id',
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('common.columns.id')} />,
      enableSorting: true,
      sortingFn: 'alphanumeric',
      enableHiding: false,
      cell: ({ row }) => {
        const request = row.original;
        const isStream = request.stream;
        const status = requestDisplayStatus(request, options?.waitingRequests);

        return (
          <div className='flex min-w-[120px] flex-col gap-1.5'>
            <button
              type='button'
              onClick={() => options?.onBodyClick?.(request.id, row.index)}
              className='text-primary w-fit cursor-pointer font-mono text-xs hover:underline'
            >
              #{extractNumberID(request.id)}
            </button>
            <div className='flex flex-wrap items-center gap-1.5'>
              <Badge className={`${getStatusColor(status)} w-fit`} title={status !== request.status ? t(`requests.status.${status}Hint`) : undefined}>
                {t(`requests.status.${status}`)}
              </Badge>
              <Badge
                className={
                  isStream
                    ? 'border-green-200 bg-green-100 text-green-800 dark:border-green-800 dark:bg-green-900/20 dark:text-green-300'
                    : 'border-gray-200 bg-gray-100 text-gray-800 dark:border-gray-800 dark:bg-gray-900/20 dark:text-gray-300'
                }
              >
                {isStream ? t('requests.stream.streaming') : t('requests.stream.nonStreaming')}
              </Badge>
            </div>
          </div>
        );
      },
    },
    {
      id: 'status',
      accessorKey: 'status',
      enableHiding: false,
      filterFn: (row, id, value) => value.includes(row.getValue(id)),
      cell: () => null,
    },
    {
      id: 'modelID',
      accessorFn: (row) => row.modelID,
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('requests.columns.model')} />,
      enableSorting: false,
      enableHiding: false,
      cell: ({ row }) => <RequestModelCell request={row.original} waitingRequests={options?.waitingRequests} />,
    },
    {
      id: 'apiFormat',
      accessorFn: (row) => row.format,
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('requests.columns.apiFormat')} />,
      enableSorting: false,
      enableHiding: true,
      cell: ({ row }) => {
        const format = row.original.format;
        return format ? (
          <span className='inline-flex items-center rounded-md border border-zinc-200 bg-zinc-50 px-2 py-0.5 text-xs font-medium text-zinc-700 dark:border-zinc-700 dark:bg-zinc-800/50 dark:text-zinc-300'>
            {format}
          </span>
        ) : (
          <span className='text-muted-foreground text-xs'>-</span>
        );
      },
    },
    {
      id: 'source',
      accessorFn: (row) => (row.source === 'playground' ? 'test' : row.source),
      enableHiding: false,
      filterFn: (row, id, value) => value.includes(REQUEST_SOURCE_ALL) || value.includes(row.getValue(id)),
      cell: () => null,
    },
    {
      id: 'clientIP',
      accessorKey: 'clientIP',
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('requests.columns.clientIP')} />,
      enableSorting: false,
      enableHiding: true,
      cell: ({ row }) => {
        const normalizedIP = row.original.clientIP?.trim() ?? '';
        if (!normalizedIP) return <span className='text-muted-foreground text-xs'>-</span>;

        const isBlocked = blockedIPs.includes(normalizedIP);
        return (
          <div className='flex items-center gap-2'>
            <span className='font-mono text-xs'>{normalizedIP}</span>
            {canManageSecuritySettings &&
              showIPBanIcon &&
              (isBlocked ? (
                <Tooltip>
                  <TooltipTrigger asChild>
                    <Button
                      type='button'
                      variant='ghost'
                      size='icon-sm'
                      className='h-6 w-6 shrink-0 text-red-500/80 hover:bg-red-50 hover:text-red-600 dark:text-red-300/80 dark:hover:bg-red-950/30 dark:hover:text-red-300'
                      disabled={updateSecuritySettings.isPending}
                      onClick={() => void handleUnblockIP(normalizedIP)}
                      aria-label={t('requests.actions.unblockIP')}
                    >
                      <Ban className='h-3.5 w-3.5' />
                    </Button>
                  </TooltipTrigger>
                  <TooltipContent>{t('requests.actions.unblockIP')}</TooltipContent>
                </Tooltip>
              ) : (
                <Tooltip>
                  <TooltipTrigger asChild>
                    <Button
                      type='button'
                      variant='ghost'
                      size='icon-sm'
                      className='text-muted-foreground h-6 w-6 shrink-0 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/30 dark:hover:text-red-300'
                      disabled={updateSecuritySettings.isPending}
                      onClick={() => void handleBlockIP(normalizedIP)}
                      aria-label={t('requests.actions.blockIP')}
                    >
                      <Ban className='h-3.5 w-3.5' />
                    </Button>
                  </TooltipTrigger>
                  <TooltipContent>{t('requests.actions.blockIP')}</TooltipContent>
                </Tooltip>
              ))}
          </div>
        );
      },
    },
    {
      accessorKey: 'userAgent',
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('requests.columns.userAgent')} />,
      enableSorting: false,
      enableHiding: true,
      cell: ({ row }) => <RequestUserAgent value={row.original.userAgent} />,
    },
    ...(permissions.canViewChannels
      ? ([
          {
            id: 'channel',
            accessorFn: (row) => resolveRequestChannel(row)?.id ?? '',
            header: ({ column }) => <DataTableColumnHeader column={column} title={t('requests.columns.channel')} />,
            enableSorting: false,
            enableHiding: true,
            cell: ({ row }) => <RequestChannelCell request={row.original} waitingRequests={options?.waitingRequests} />,
            filterFn: (row, _id, value) => {
              if (value.length === 0) return true;
              const channel = resolveRequestChannel(row.original);
              return !!channel?.id && value.includes(channel.id);
            },
          },
          ...(canViewProxyIP
            ? ([
                {
                  id: 'proxyIP',
                  accessorFn: (row) => resolveRequestProxyRoute(row, options?.egressChannels)?.effective_proxy ?? '',
                  header: ({ column }) => (
                    <Tooltip>
                      <TooltipTrigger asChild>
                        <span tabIndex={0} className='inline-flex cursor-help items-center'>
                          <DataTableColumnHeader column={column} title={t('requests.columns.proxyIP')} />
                        </span>
                      </TooltipTrigger>
                      <TooltipContent className='max-w-xs font-normal tracking-normal normal-case'>
                        {t('requests.proxyIP.currentChannelHint')}
                      </TooltipContent>
                    </Tooltip>
                  ),
                  meta: {
                    className: 'min-w-[140px]',
                  },
                  enableSorting: false,
                  enableHiding: true,
                  cell: ({ row }) => <RequestProxyIPCell request={row.original} egressChannels={options?.egressChannels} />,
                },
              ] as ColumnDef<Request>[])
            : []),
        ] as ColumnDef<Request>[])
      : []),
    {
      id: 'tokens',
      accessorFn: (row) => {
        const usageLog = row.usageLogs?.edges?.[0]?.node;
        return (usageLog?.promptTokens || 0) + (usageLog?.completionTokens || 0);
      },
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('requests.columns.tokens')} />,
      cell: ({ row }) => {
        const usageLog = row.original.usageLogs?.edges?.[0]?.node;

        if (!usageLog) {
          return <div className='text-muted-foreground text-xs'>-</div>;
        }

        const promptTokens = usageLog.promptTokens || 0;
        const completionTokens = usageLog.completionTokens || 0;
        const reasoningTokens = usageLog.completionReasoningTokens || 0;
        const totalTokens = promptTokens + completionTokens;

        return (
          <div className='space-y-0.5 text-xs'>
            <div className='text-sm font-medium'>
              {t('requests.columns.totalTokens')}
              {(totalTokens || 0).toLocaleString()}
            </div>
            <div className='text-muted-foreground'>
              {t('requests.columns.input')}: {promptTokens.toLocaleString()} | {t('requests.columns.output')}:{' '}
              {completionTokens.toLocaleString()}
            </div>
            {reasoningTokens > 0 && (
              <div className='text-muted-foreground'>
                {t('requests.columns.reasoning')}: {reasoningTokens.toLocaleString()}
              </div>
            )}
          </div>
        );
      },
      enableSorting: true,
      enableHiding: true,
      sortingFn: (rowA, rowB) => {
        const a =
          (rowA.original.usageLogs?.edges?.[0]?.node?.promptTokens || 0) +
          (rowA.original.usageLogs?.edges?.[0]?.node?.completionTokens || 0);
        const b =
          (rowB.original.usageLogs?.edges?.[0]?.node?.promptTokens || 0) +
          (rowB.original.usageLogs?.edges?.[0]?.node?.completionTokens || 0);
        return a - b;
      },
    },
    {
      id: 'readCache',
      accessorFn: (row) => row.usageLogs?.edges?.[0]?.node?.promptCachedTokens || 0,
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('requests.columns.readCache')} />,
      cell: ({ row }) => {
        const usageLog = row.original.usageLogs?.edges?.[0]?.node;

        if (!usageLog) {
          return <div className='text-muted-foreground text-xs'>-</div>;
        }

        const cachedTokens = usageLog.promptCachedTokens || 0;
        const promptTokens = usageLog.promptTokens || 0;

        if (cachedTokens === 0) {
          return <div className='text-muted-foreground text-xs'>-</div>;
        }

        const hitRate = promptTokens > 0 ? (cachedTokens / promptTokens) * 100 : 0;
        const isLowHitRate = hitRate < 80 && promptTokens >= 40000;

        return (
          <div className='text-xs'>
            <div className='text-sm font-medium'>{cachedTokens.toLocaleString()}</div>
            <div className={isLowHitRate ? 'font-medium text-red-600 dark:text-red-400' : 'text-muted-foreground'}>
              {t('requests.columns.cacheHitRate', {
                rate: hitRate.toFixed(1),
              })}
            </div>
          </div>
        );
      },
      enableSorting: true,
      enableHiding: true,
      sortingFn: (rowA, rowB) => {
        const a = rowA.original.usageLogs?.edges?.[0]?.node?.promptCachedTokens || 0;
        const b = rowB.original.usageLogs?.edges?.[0]?.node?.promptCachedTokens || 0;
        return a - b;
      },
    },
    {
      id: 'writeCache',
      accessorFn: (row) => row.usageLogs?.edges?.[0]?.node?.promptWriteCachedTokens || 0,
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('requests.columns.writeCache')} />,
      cell: ({ row }) => {
        const usageLog = row.original.usageLogs?.edges?.[0]?.node;

        if (!usageLog) {
          return <div className='text-muted-foreground text-xs'>-</div>;
        }

        const writeCachedTokens = usageLog.promptWriteCachedTokens || 0;
        const promptTokens = usageLog.promptTokens || 0;

        if (writeCachedTokens === 0) {
          return <div className='text-muted-foreground text-xs'>-</div>;
        }

        return (
          <div className='text-xs'>
            <div className='text-sm font-medium'>{writeCachedTokens.toLocaleString()}</div>
            <div className='text-muted-foreground'>
              {t('requests.columns.writeCacheRate', {
                rate: promptTokens > 0 ? ((writeCachedTokens / promptTokens) * 100).toFixed(1) : '0.0',
              })}
            </div>
          </div>
        );
      },
      enableSorting: true,
      enableHiding: true,
      sortingFn: (rowA, rowB) => {
        const a = rowA.original.usageLogs?.edges?.[0]?.node?.promptWriteCachedTokens || 0;
        const b = rowB.original.usageLogs?.edges?.[0]?.node?.promptWriteCachedTokens || 0;
        return a - b;
      },
    },
    {
      id: 'cost',
      accessorFn: (row) => row.usageLogs?.edges?.[0]?.node?.totalCost ?? null,
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('requests.columns.cost')} />,
      enableSorting: false,
      enableHiding: true,
      cell: ({ row }) => {
        const cost = row.original.usageLogs?.edges?.[0]?.node?.totalCost;
        if (cost == null) return <span className='font-mono text-xs'>-</span>;

        return (
          <span className='font-mono text-xs font-medium'>
            {t('currencies.format', {
              val: cost,
              currency: settings?.currencyCode ?? 'USD',
              locale: i18n.language === 'zh' ? 'zh-CN' : 'en-US',
              minimumFractionDigits: 6,
            })}
          </span>
        );
      },
    },
    {
      id: 'duration',
      accessorFn: (row) => row.metricsLatencyMs ?? null,
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('requests.columns.duration')} />,
      enableSorting: true,
      enableHiding: true,
      cell: ({ row }) => {
        const request = row.original;
        if (request.status !== 'completed' || request.metricsLatencyMs == null) {
          return <span className='text-muted-foreground text-xs'>-</span>;
        }

        if (!request.stream) {
          return <span className='font-mono text-xs'>{t('requests.duration.total', { duration: formatDuration(request.metricsLatencyMs) })}</span>;
        }

        return (
          <div className='min-w-[128px] font-mono text-xs'>
            {request.metricsFirstTokenLatencyMs != null && <div>{t('requests.duration.firstToken', { duration: formatDuration(request.metricsFirstTokenLatencyMs) })}</div>}
            <div className='text-muted-foreground'>{t('requests.duration.total', { duration: formatDuration(request.metricsLatencyMs) })}</div>
          </div>
        );
      },
      sortingFn: (rowA, rowB) => (rowA.original.metricsLatencyMs ?? 0) - (rowB.original.metricsLatencyMs ?? 0),
    },
    {
      id: 'tokensPerSecond',
      accessorFn: (row) => getTokensPerSecondValue(row) ?? 0,
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('requests.columns.tokensPerSecond')} />,
      enableSorting: true,
      enableHiding: true,
      cell: ({ row }) => <span className='font-mono text-xs'>{calculateTokensPerSecond(row.original)}</span>,
      sortingFn: (rowA, rowB) => (getTokensPerSecondValue(rowA.original) ?? 0) - (getTokensPerSecondValue(rowB.original) ?? 0),
    },
    {
      id: 'caller',
      accessorFn: (row) => row.apiKey?.id ?? '',
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('requests.columns.caller')} />,
      enableSorting: false,
      enableHiding: true,
      cell: ({ row }) => <RequestCaller request={row.original} />,
      filterFn: (row, _id, value) => value.length === 0 || value.includes(row.original.apiKey?.id ?? ''),
    },
    {
      accessorKey: 'createdAt',
      header: ({ column }) => <DataTableColumnHeader column={column} title={t('common.columns.createdAt')} />,
      enableSorting: true,
      enableHiding: true,
      cell: ({ row }) => (
        <span className='text-xs whitespace-nowrap'>
          {format(new Date(row.original.createdAt), 'yyyy-MM-dd HH:mm:ss', { locale })}
        </span>
      ),
    },
    {
      id: 'details',
      header: () => <span className='sr-only'>{t('requests.columns.details')}</span>,
      cell: ({ row }) => (
        <Tooltip>
          <TooltipTrigger asChild>
            <Button
              type='button'
              variant='ghost'
              size='icon-sm'
              className='h-8 w-8'
              onClick={() => openDetail(row.original.id)}
              aria-label={t('requests.actions.viewDetails')}
            >
              <FileText className='h-4 w-4' />
            </Button>
          </TooltipTrigger>
          <TooltipContent>{t('requests.actions.viewDetails')}</TooltipContent>
        </Tooltip>
      ),
      enableHiding: false,
    },
  ];

  return columns;
}
