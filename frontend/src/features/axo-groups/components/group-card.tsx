import { useId, useMemo, type ReactNode } from 'react';
import type { TFunction } from 'i18next';
import { ChevronDown, CircleAlert, Info } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardHeader } from '@/components/ui/card';
import { Switch } from '@/components/ui/switch';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { errorMessage, isTransientGroupError } from '../data/groups';
import type {
  ConfiguredMember,
  GroupSummary,
  PreviewMember,
  PreviewResponse,
  RecentRoutingRequest,
  RoutingStrategy,
  SystemPolicy,
} from '../data/groups';

const dynamicLabels: Record<string, string> = {
  adaptive: 'axoGroups.dynamic.adaptive',
  failover: 'axoGroups.dynamic.failover',
  'circuit-breaker': 'axoGroups.dynamic.circuitBreaker',
  'round-robin': 'axoGroups.dynamic.roundRobin',
  prefer_previous_channel: 'axoGroups.dynamic.preferPreviousChannel',
  default: 'axoGroups.dynamic.default',
  disabled: 'axoGroups.dynamic.disabled',
  contextual: 'axoGroups.dynamic.contextual',
  partial: 'axoGroups.dynamic.partial',
  'configured-only': 'axoGroups.dynamic.configuredOnly',
  'bounded-jitter': 'axoGroups.dynamic.boundedJitter',
  healthy: 'axoGroups.dynamic.healthy',
  unhealthy: 'axoGroups.dynamic.unhealthy',
  'group-deferred': 'axoGroups.dynamic.groupDeferred',
  'group-recovering': 'axoGroups.failover.recovering',
  unknown: 'axoGroups.dynamic.unknown',
  'hard-unavailable': 'axoGroups.dynamic.hardUnavailable',
  excluded: 'axoGroups.dynamic.excluded',
  'participation-disabled': 'axoGroups.participation.off',
  'missing-cache': 'axoGroups.dynamic.missingCache',
};

function localizeDynamic(t: TFunction, value: string | null | undefined): string {
  if (!value) return '—';
  const key = dynamicLabels[value];
  return key ? t(key) : value;
}

function localizeRoutingText(t: TFunction, value: string): string {
  return value
    .replace('API key omitted', t('axoGroups.note.apiKeyOmitted'))
    .replace('key model mapping, access and profile restrictions are unknown', t('axoGroups.note.keyRestrictionsUnknown'))
    .replace(
      'messages/tools/headers and historical protocol requirements are not supplied',
      t('axoGroups.note.protocolRequirementsMissing')
    )
    .replace('prompt_tokens omitted', t('axoGroups.note.promptTokensOmitted'))
    .replace('token-dependent associations remain conditional', t('axoGroups.note.tokenAssociationsConditional'))
    .replace('trace/thread omitted', t('axoGroups.note.traceThreadOmitted'))
    .replace('no affinity scope is assumed', t('axoGroups.note.noAffinityScope'));
}

interface GroupCardProps {
  group: GroupSummary;
  preview?: PreviewResponse;
  previewLoading: boolean;
  referencePolicy?: SystemPolicy | RoutingStrategy;
  previewError?: unknown;
  onRetryPreview?: () => void;
  toolbar?: ReactNode;
  recent?: ReactNode;
  recentRequests?: RecentRoutingRequest[];
  recentError?: unknown;
  tab: string;
  onTabChange: (value: string) => void;
  canManageParticipation: boolean;
  pendingChannelIds: ReadonlySet<number>;
  participationErrors: ReadonlyMap<number, string>;
  onParticipationChange: (channelId: number, enabled: boolean) => void;
}

interface MemberEntry {
  member: ConfiguredMember;
  runtime?: PreviewMember;
  participationEnabled: boolean;
  configuredForGroup: boolean;
}

// Use the same four tracks for each header and member, including both halves of the wide list.
const memberColumns =
  'grid min-w-0 grid-cols-[minmax(0,1.3fr)_minmax(0,.85fr)_minmax(0,1fr)_3rem] items-center gap-x-1.5 px-2 @min-[33rem]:grid-cols-[minmax(0,1.6fr)_minmax(0,.85fr)_minmax(0,1fr)_3.5rem] @min-[33rem]:gap-x-3 @min-[33rem]:px-3';
const metricFocus = 'min-w-0 cursor-help rounded-sm outline-none focus-visible:ring-2 focus-visible:ring-ring';

const durationSeconds = (t: TFunction, ms: number | null | undefined) =>
  ms == null ? '—' : t('axoGroups.health.seconds', { value: (ms / 1000).toFixed(2) });

const outcomeLabels = {
  success: 'axoGroups.requestStatus.completed',
  failure: 'axoGroups.requestStatus.failed',
  mixed: 'axoGroups.requestStatus.mixed',
  canceled: 'axoGroups.requestStatus.canceled',
};
const outcomeColors = {
  success: 'bg-green-500',
  failure: 'bg-red-500',
  mixed: 'bg-orange-500',
  canceled: 'bg-slate-400/60 dark:bg-slate-500/70',
};

function healthPercent(rate: number) {
  if (rate > 0 && rate < 0.005) return '<1%';
  if (rate < 1 && rate >= 0.995) return '>99%';
  return `${Math.round(rate * 100)}%`;
}

type MetricProps = { health: PreviewMember['recent_health']; name: string; position: number };

function RecentHealth({ health, name, position }: MetricProps) {
  const { t } = useTranslation();
  const results = health?.results ?? [];
  let success = 0;
  let failure = 0;
  let canceled = 0;
  for (const result of results) {
    if (result === 'success') success++;
    else if (result === 'failure') failure++;
    else canceled++;
  }
  const decided = success + failure;
  const checks = health?.check_successes ?? 0;
  const apiRate = decided ? healthPercent(success / decided) : '—';
  const rate = health?.weighted_rate == null ? apiRate : healthPercent(health.weighted_rate);
  const bars: (keyof typeof outcomeColors)[] = [];
  for (let i = 0; i < results.length; i += 2) {
    const left = results[i];
    const right = results[i + 1];
    if (!right || right === 'canceled' || left === right) bars.push(left);
    else bars.push(left === 'canceled' ? right : 'mixed');
  }
  const scope = t('axoGroups.health.scope');
  const summary = results.length
    ? t('axoGroups.health.summary', { success, failure, canceled, count: decided, rate: apiRate })
    : t(health ? 'axoGroups.health.emptyHint' : 'axoGroups.health.unavailable');
  const hints = [summary];
  if (decided) hints.push(t('axoGroups.health.weighted', { checks, rate }));
  else if (checks) hints.push(t('axoGroups.health.onlyChecks', { checks }));
  hints.push(scope);
  const label = t('axoGroups.health.label', { name, position });

  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <div
          role='group'
          tabIndex={0}
          aria-label={`${label} ${hints.join(' ')}`}
          data-column='recent-health'
          data-testid='axo-group-recent-health'
          data-sample-count={health ? results.length : undefined}
          className={metricFocus}
        >
          {results.length ? (
            <div className='flex min-w-0 flex-col gap-1 text-xs'>
              <div className='flex flex-wrap items-baseline gap-x-1'>
                <span data-metric='success' className='font-medium tabular-nums'>
                  {rate}
                </span>
                {checks > 0 && <span className='text-muted-foreground text-[10px]'>{t('axoGroups.health.passed', { checks })}</span>}
              </div>
              <span
                role='img'
                aria-label={t('axoGroups.health.chronology', { results: results.map((result) => t(outcomeLabels[result])).join(' → ') })}
                data-testid='axo-group-health-strip'
                className='flex h-1.5 min-w-0 gap-px'
              >
                {bars.map((result, index) => (
                  <span
                    key={index}
                    aria-hidden='true'
                    data-result={result}
                    className={`h-full min-w-0 flex-1 rounded-[1px] ${outcomeColors[result]}`}
                  />
                ))}
              </span>
            </div>
          ) : checks ? (
            <span className='text-xs text-emerald-700 dark:text-emerald-400'>{t('axoGroups.health.passed', { checks })}</span>
          ) : (
            <span
              data-testid={health ? 'axo-group-recent-health-empty' : 'axo-group-recent-health-unknown'}
              className='text-muted-foreground text-xs'
            >
              {health ? t('axoGroups.health.empty') : '—'}
            </span>
          )}
        </div>
      </TooltipTrigger>
      <TooltipContent sideOffset={7} collisionPadding={12} className='space-y-1 text-xs'>
        {hints.map((hint) => (
          <p key={hint}>{hint}</p>
        ))}
      </TooltipContent>
    </Tooltip>
  );
}

function RecentTiming({ health, name, position }: MetricProps) {
  const { t } = useTranslation();
  const response = durationSeconds(t, health?.avg_response_ms);
  const firstToken = durationSeconds(t, health?.avg_first_token_ms);
  const responseHint = t('axoGroups.health.responseHint', { value: response });
  const firstTokenHint = t('axoGroups.health.firstTokenHint', { value: firstToken });
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <div
          role='group'
          tabIndex={0}
          aria-label={`${t('axoGroups.health.timingLabel', { name, position })} ${responseHint} ${firstTokenHint}`}
          data-column='timing'
          className={`${metricFocus} text-xs tabular-nums`}
        >
          {health?.results.length ? (
            <>
              <div data-metric='response'>
                <span className='text-muted-foreground'>{t('axoGroups.health.responseShort')}</span> {response}
              </div>
              <div data-metric='first-token'>
                <span className='text-muted-foreground'>{t('axoGroups.health.firstTokenShort')}</span> {firstToken}
              </div>
            </>
          ) : (
            <span className='text-muted-foreground'>—</span>
          )}
        </div>
      </TooltipTrigger>
      <TooltipContent sideOffset={7} collisionPadding={12} className='space-y-1 text-xs'>
        <p>{responseHint}</p>
        <p>{firstTokenHint}</p>
      </TooltipContent>
    </Tooltip>
  );
}

function FailoverRank({ row, t }: { row: PreviewMember; t: TFunction }) {
  const { rank_min: lo, rank_max: hi } = row;
  if (!row.eligible || lo == null || hi == null) return null;
  const debt = row.score_parts?.find((part) => part.id === 'group-failover')?.value;
  if (debt == null) return null;
  const label = t('axoGroups.failover.rank', { rank: lo === hi ? String(lo) : `${lo}–${hi}` });
  const speedPart = row.score_parts?.find((part) => part.id === 'group-speed')?.value;
  const speed = speedPart == null ? null : Math.max(0, -speedPart);
  const baseHint = t('axoGroups.failover.rankHint', { weight: row.ordering_weight, debt });
  const hint = speed === null ? baseHint : `${baseHint} ${t('axoGroups.failover.speedHint', { speed })}`;
  return (
    <span data-testid='axo-group-live-rank' className='text-muted-foreground block text-xs tabular-nums' title={hint}>
      {label}
      {debt > 0 && ` · ${t('axoGroups.failover.debt', { debt })}`}
      {speed !== null && speed > 0 && ` · ${t('axoGroups.failover.speed', { speed })}`}
    </span>
  );
}

function MemberRow({
  member,
  runtime,
  health,
  baseOrder,
  position,
  participationEnabled,
  configuredForGroup,
  groupName,
  previewHint,
  canManageParticipation,
  pending,
  error,
  onParticipationChange,
}: MemberEntry & {
  health: MetricProps['health'];
  baseOrder: boolean;
  groupName: string;
  previewHint: string;
  position: number;
  canManageParticipation: boolean;
  pending: boolean;
  error?: string;
  onParticipationChange: (enabled: boolean) => void;
}) {
  const { t } = useTranslation();
  const descriptionId = useId();
  const errorId = `${descriptionId}-error`;
  const name = member.channel_name || t('axoGroups.member.unknown');
  const actualModels = member.actual_models.join(', ');
  const leading =
    member.enabled && participationEnabled && runtime?.eligible && runtime.health !== 'hard-unavailable' && runtime.rank_min === 1;
  const status = pending
    ? t('axoGroups.participation.saving')
    : !participationEnabled
      ? t('axoGroups.participation.off')
      : !member.enabled
        ? t('axoGroups.participation.channelDisabled')
        : runtime?.eligible && runtime.sticky_source
          ? t('axoGroups.member.sessionFirst')
          : runtime?.deferred
            ? localizeDynamic(t, runtime.health)
            : runtime
              ? t(`axoGroups.topK.${runtime.top_k_status}`)
              : t('axoGroups.dynamic.configuredOnly');
  const disabledReason =
    previewHint ||
    (!configuredForGroup
      ? t('axoGroups.participation.notInGroup')
      : !canManageParticipation
        ? t('axoGroups.participation.ownerOnly')
        : pending
          ? t('axoGroups.participation.wait')
          : '');
  const participationHint =
    previewHint ||
    (!configuredForGroup
      ? t('axoGroups.participation.notInGroup')
      : t(participationEnabled ? 'axoGroups.participation.onHint' : 'axoGroups.participation.offHint', { group: groupName }));
  const statusClass = !participationEnabled
    ? 'text-muted-foreground'
    : runtime?.deferred
      ? 'text-amber-700 dark:text-amber-300'
      : leading
        ? 'text-primary font-medium'
        : 'text-muted-foreground';

  return (
    <div
      className='bg-background min-w-0'
      data-testid='axo-group-member'
      data-channel-id={member.channel_id}
      data-participation-enabled={participationEnabled}
    >
      <div className={`${memberColumns} py-2.5 ${leading ? 'bg-primary/5' : !participationEnabled ? 'bg-muted/20' : ''}`}>
        <div className='min-w-0' data-column='channel'>
          <span className='block truncate text-sm font-medium' title={name}>
            {name}
          </span>
          <span className='text-muted-foreground mt-0.5 flex min-w-0 flex-wrap gap-x-2 text-xs'>
            <span className='min-w-0 truncate' title={actualModels}>
              {actualModels || t('axoGroups.none')}
            </span>
            <span className={`max-w-full truncate ${statusClass}`} title={status}>
              {status}
            </span>
          </span>
          {baseOrder && (
            <span data-testid='axo-group-base-order' className='text-muted-foreground block text-xs tabular-nums'>
              {t('axoGroups.baseOrder', { position, weight: member.ordering_weight ?? '—' })}
            </span>
          )}
          {member.enabled && participationEnabled && runtime && <FailoverRank row={runtime} t={t} />}
        </div>
        <RecentHealth health={health} name={name} position={position} />
        <RecentTiming health={health} name={name} position={position} />
        <div data-column='participation' className='flex justify-end'>
          <Switch
            checked={participationEnabled}
            onCheckedChange={onParticipationChange}
            disabled={!configuredForGroup || !canManageParticipation || pending}
            aria-label={t('axoGroups.participation.label', { group: groupName, name, position })}
            aria-describedby={`${descriptionId}${error ? ` ${errorId}` : ''}`}
            aria-busy={pending}
            aria-invalid={!!error}
            title={disabledReason || participationHint}
            data-testid='axo-group-participation-switch'
          />
        </div>
      </div>
      <span id={descriptionId} className='sr-only'>
        {participationHint} {disabledReason}
      </span>
      {error && (
        <p id={errorId} role='alert' className='border-destructive/30 text-destructive flex items-start gap-2 border-t px-3 py-2 text-xs'>
          <CircleAlert className='size-3.5 shrink-0' aria-hidden='true' />
          <span className='min-w-0 break-words'>{t('axoGroups.participation.error', { message: error })}</span>
        </p>
      )}
    </div>
  );
}

function MemberHeader({ t, twoColumns }: { t: TFunction; twoColumns: boolean }) {
  return (
    <div className={`bg-border text-muted-foreground grid gap-px text-xs ${twoColumns ? '@min-[56rem]:grid-cols-2' : ''}`}>
      {[0, ...(twoColumns ? [1] : [])].map((column) => (
        <div
          key={column}
          data-testid='axo-group-member-header'
          className={`${memberColumns} bg-muted py-2 ${column === 1 ? 'hidden @min-[56rem]:grid' : ''}`}
        >
          <span data-column='channel'>{t('axoGroups.list.channel')}</span>
          <span data-column='recent-health'>{t('axoGroups.health.column')}</span>
          <span data-column='timing'>{t('axoGroups.health.timingColumn')}</span>
          <span data-column='participation' className='text-right'>
            {t('axoGroups.participation.column')}
          </span>
        </div>
      ))}
    </div>
  );
}

export function GroupCard({
  group,
  preview: response,
  previewLoading,
  previewError,
  referencePolicy,
  onRetryPreview,
  toolbar,
  recent,
  recentRequests,
  recentError,
  tab,
  onTabChange,
  canManageParticipation,
  pendingChannelIds,
  participationErrors,
  onParticipationChange,
}: GroupCardProps) {
  const { t } = useTranslation();
  const titleId = useId();
  const preview = previewError ? undefined : response;
  const transient = isTransientGroupError(previewError);
  const previewGroup = preview?.mapped_model || preview?.inbound_model || group.name;
  const otherGroup = previewGroup !== group.name;
  const previewHint = otherGroup ? t('axoGroups.participation.mappedPreview', { group: previewGroup }) : '';
  const { members, candidateIDs, leading, excludedCount } = useMemo(() => {
    // RoutingGroupsIndex assigns configured_order by association priority ASC
    // (nil = 0), weight DESC, then channel ID ASC. Preserve that order, even
    // for excluded rows. This display tie-break is NOT a scheduling decision.
    if (!preview)
      return {
        members: group.members.map(
          (member): MemberEntry => ({ member, participationEnabled: member.participation_enabled !== false, configuredForGroup: true })
        ),
        candidateIDs: new Set<number>(),
        leading: [],
        excludedCount: 0,
      };
    const configuredByChannel = otherGroup ? undefined : new Map(group.members.map((member) => [member.channel_id, member]));
    const entries: MemberEntry[] = preview.members.map((runtime) => {
      const configured = configuredByChannel?.get(runtime.channel_id);
      return {
        member: configured?.enabled === false && runtime.enabled ? { ...runtime, enabled: false } : runtime,
        runtime,
        participationEnabled: configured?.participation_enabled ?? runtime.participation_enabled ?? true,
        configuredForGroup: !!configured,
      };
    });
    if (!otherGroup) {
      const previewChannelIDs = new Set(preview.members.map((member) => member.channel_id));
      for (const member of group.members) {
        if (!previewChannelIDs.has(member.channel_id))
          entries.push({ member, participationEnabled: member.participation_enabled !== false, configuredForGroup: true });
      }
    }
    const candidates: MemberEntry[] = [];
    const excluded: MemberEntry[] = [];
    for (const entry of entries) {
      (entry.member.enabled && entry.participationEnabled && entry.runtime?.eligible ? candidates : excluded).push(entry);
    }
    return {
      members: candidates.concat(excluded),
      candidateIDs: new Set(candidates.map(({ member }) => member.channel_id)),
      leading: candidates.filter(({ runtime }) => runtime?.rank_min === 1 && runtime.health !== 'hard-unavailable'),
      excludedCount: excluded.length,
    };
  }, [group.members, preview, otherGroup]);
  const recentChannels = useMemo(
    () =>
      Array.from(
        new Map(
          (recentRequests ?? [])
            .flatMap((request) => request.executions)
            .filter((execution) => execution.channel_id != null)
            .map((execution) => [execution.channel_id as number, execution] as const)
        ).values()
      ),
    [recentRequests]
  );

  return (
    <Card
      className='min-w-0 gap-0 overflow-hidden rounded-xl py-0 shadow-none'
      role='region'
      aria-labelledby={titleId}
      data-testid='axo-group-detail'
      data-group-name={group.name}
    >
      <CardHeader className='min-w-0 border-b px-4 py-3'>
        <div className='flex min-w-0 flex-wrap items-baseline justify-between gap-2'>
          <h2 id={titleId} className='min-w-0 font-mono text-base font-semibold break-all sm:text-lg'>
            {group.name}
          </h2>
          <span className='text-muted-foreground text-xs'>
            {t('axoGroups.groupSummary', { channels: group.channel_count, enabled: group.enabled_count })}
          </span>
        </div>
        <p className='text-muted-foreground text-xs'>
          {previewHint || t(canManageParticipation ? 'axoGroups.participation.hint' : 'axoGroups.participation.ownerOnly')}
        </p>
        {!otherGroup && pendingChannelIds.size > 0 && group.members.some((m) => pendingChannelIds.has(m.channel_id)) && (
          <p role='status' className='text-muted-foreground text-xs'>
            {t('axoGroups.participation.saving')}
          </p>
        )}
      </CardHeader>
      <CardContent className='min-w-0 space-y-3 p-3 sm:p-4'>
        {toolbar}
        <Tabs value={tab} onValueChange={onTabChange} className='min-w-0 gap-3'>
          <TabsList aria-label={group.name} className='w-full sm:w-auto'>
            <TabsTrigger value='candidates'>{t(preview ? 'axoGroups.tabs.candidates' : 'axoGroups.tabs.configured')}</TabsTrigger>
            <TabsTrigger value='recent'>
              {t('axoGroups.recent.title')}
              {!!recentError && <CircleAlert className='text-destructive size-3.5' aria-label={t('axoGroups.recent.error')} />}
            </TabsTrigger>
          </TabsList>
          <TabsContent value='candidates' className='min-w-0 space-y-3'>
            {recentChannels.length > 0 && !recentError && (
              <div className='space-y-2 rounded-lg border border-amber-500/25 bg-amber-500/5 p-3'>
                <div className='flex flex-wrap items-center justify-between gap-2'>
                  <span className='font-medium'>{t('axoGroups.recent.actualSummary')}</span>
                  <span className='text-muted-foreground text-xs'>
                    {t('axoGroups.recent.actualSummaryCount', { count: recentChannels.length })}
                  </span>
                </div>
                <div className='flex flex-wrap gap-2'>
                  {recentChannels.map((execution) => {
                    const current = !!preview && candidateIDs.has(execution.channel_id as number);
                    return (
                      <Badge key={`${execution.channel_id}-${execution.execution_id}`} variant={current ? 'outline' : 'secondary'}>
                        {execution.channel_name || t('axoGroups.member.unknown')}
                        {preview && !current && ` · ${t('axoGroups.recent.notCurrentCandidate')}`}
                      </Badge>
                    );
                  })}
                </div>
                <p className='text-muted-foreground text-xs'>{t('axoGroups.recent.actualSummaryHint')}</p>
              </div>
            )}
            {!preview && (
              <div className='space-y-1'>
                {previewError ? (
                  <div role={transient ? 'status' : 'alert'} className='flex flex-wrap items-baseline gap-x-2 gap-y-1 text-sm'>
                    {transient ? (
                      <details className='text-muted-foreground min-w-0'>
                        <summary className='cursor-pointer'>{t('axoGroups.previewFailed')}</summary>
                        <p className='mt-1 text-xs break-words'>{errorMessage(previewError)}</p>
                      </details>
                    ) : (
                      <span className='text-destructive min-w-0 break-words'>
                        {t('axoGroups.previewRejected', { message: errorMessage(previewError) })}
                      </span>
                    )}
                    {onRetryPreview && (
                      <Button type='button' size='sm' variant='link' className='h-auto p-0' onClick={onRetryPreview}>
                        {t('axoGroups.retry')}
                      </Button>
                    )}
                  </div>
                ) : (
                  previewLoading && (
                    <p role='status' className='text-muted-foreground text-sm'>
                      {t('axoGroups.previewLoading')}
                    </p>
                  )
                )}
                {referencePolicy && (
                  <p className='text-xs font-medium'>
                    {typeof referencePolicy === 'string'
                      ? t('axoGroups.previewOverride', { strategy: localizeDynamic(t, referencePolicy) })
                      : t('axoGroups.systemDefault', { strategy: localizeDynamic(t, referencePolicy.strategy) })}
                  </p>
                )}
                <p className='text-muted-foreground text-xs'>{t('axoGroups.configOrderHint')}</p>
              </div>
            )}
            {preview && (
              <div className='bg-primary/5 space-y-3 rounded-lg p-3 sm:p-4'>
                <div className='flex flex-wrap items-center justify-between gap-2'>
                  <span className='text-primary text-xs font-medium'>{t('axoGroups.leading')}</span>
                  <span className='text-muted-foreground text-xs'>
                    {localizeDynamic(t, preview.effective_policy.strategy)} ·{' '}
                    <time dateTime={preview.captured_at}>{new Date(preview.captured_at).toLocaleTimeString()}</time>
                  </span>
                </div>
                <div className='flex flex-wrap gap-2'>
                  {leading.length ? (
                    leading.map(({ member }) => (
                      <Badge
                        key={JSON.stringify([
                          member.channel_id,
                          member.association_priority,
                          member.configured_order,
                          member.actual_models,
                        ])}
                        variant='outline'
                        className='border-primary/20 bg-background px-2.5 py-1 text-sm font-medium'
                      >
                        {member.channel_name || t('axoGroups.member.unknown')}
                      </Badge>
                    ))
                  ) : (
                    <span className='text-muted-foreground text-sm'>{t('axoGroups.none')}</span>
                  )}
                </div>
                <div className='text-muted-foreground flex flex-wrap items-center justify-between gap-2 text-xs'>
                  <span>{t('axoGroups.liveHint')}</span>
                  <details className='group/explanation max-w-full'>
                    <summary className='flex cursor-pointer list-none items-center gap-1 text-amber-700 dark:text-amber-300 [&::-webkit-details-marker]:hidden'>
                      <Info className='size-3.5' />
                      {t('axoGroups.previewNotes')}
                      <ChevronDown className='size-3.5 group-open/explanation:rotate-180' />
                    </summary>
                    <div className='bg-background mt-2 max-w-xl space-y-2 rounded-lg border p-3'>
                      <p>
                        {t('axoGroups.sticky')}: {localizeDynamic(t, preview.effective_policy.sticky)} ·{' '}
                        {localizeDynamic(t, preview.ranking_kind)}
                      </p>
                      <ul className='list-inside list-disc space-y-1'>
                        {preview.unresolved_conditions.map((condition) => (
                          <li key={condition}>{localizeRoutingText(t, condition)}</li>
                        ))}
                      </ul>
                    </div>
                  </details>
                </div>
                {preview.recent_health_unavailable && (
                  <p role='status' className='text-muted-foreground text-xs'>
                    {t('axoGroups.health.delayed')}
                  </p>
                )}
              </div>
            )}
            <div className='@container overflow-hidden rounded-lg border'>
              <MemberHeader t={t} twoColumns={members.length > 1} />
              <div
                className={`bg-border grid gap-px ${members.length > 1 ? '@min-[56rem]:grid-cols-2' : ''}`}
                data-testid='axo-group-member-list'
              >
                {members.map((entry, index) => {
                  const key = JSON.stringify([
                    entry.member.channel_id,
                    entry.member.association_priority,
                    entry.member.configured_order,
                    entry.member.actual_models,
                  ]);
                  return (
                    <MemberRow
                      key={key}
                      {...entry}
                      baseOrder={!preview}
                      health={preview?.recent_health_unavailable ? undefined : entry.runtime?.recent_health}
                      position={index + 1}
                      groupName={previewGroup}
                      previewHint={previewHint}
                      canManageParticipation={canManageParticipation}
                      pending={!otherGroup && pendingChannelIds.has(entry.member.channel_id)}
                      error={!otherGroup ? participationErrors.get(entry.member.channel_id) : undefined}
                      onParticipationChange={(enabled) => {
                        if (entry.configuredForGroup) onParticipationChange(entry.member.channel_id, enabled);
                      }}
                    />
                  );
                })}
              </div>
              {preview &&
                (candidateIDs.size === 0 ||
                  members.every(
                    ({ member, runtime }) => !candidateIDs.has(member.channel_id) || runtime?.health === 'hard-unavailable'
                  )) && <p className='text-muted-foreground border-t p-3 text-sm'>{t('axoGroups.noCandidates')}</p>}
              {!preview && !members.some(({ member, participationEnabled }) => member.enabled && participationEnabled) && (
                <p className='text-muted-foreground border-t p-3 text-sm'>
                  {t(members.length ? 'axoGroups.noParticipating' : 'axoGroups.noMembers')}
                </p>
              )}
              {excludedCount > 0 && (
                <p className='text-muted-foreground border-t px-3 py-2 text-xs'>{t('axoGroups.excludedCount', { count: excludedCount })}</p>
              )}
            </div>
          </TabsContent>
          <TabsContent value='recent' className='min-w-0'>
            {recent}
          </TabsContent>
        </Tabs>
      </CardContent>
    </Card>
  );
}
