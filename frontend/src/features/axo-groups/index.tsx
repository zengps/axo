import { useMemo, useState } from 'react';
import { RefreshCw, Search, SlidersHorizontal } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Main } from '@/components/layout/main';
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible';
import { usePermissions } from '@/hooks/usePermissions';
import { useDebounce } from '@/hooks/use-debounce';
import { useSelectedProjectId } from '@/stores/projectStore';
import { errorMessage, isGroupAccessError, isTransientGroupError, useGroupParticipation, useGroupPreview, useGroupsSnapshot, useRecentRoutingRequests, type RecentRoutingRequest, type PreviewRequest, type RoutingStrategy } from './data/groups';
import { GroupCard } from './components/group-card';
import { RecentRouting } from './components/recent-routing';

const strategies: RoutingStrategy[] = ['adaptive', 'failover', 'circuit-breaker', 'round-robin'];
const joinRead = { cancelRefetch: false };

export default function GroupsPage() {
  const projectId = useSelectedProjectId();
  return <ProjectGroups key={projectId} projectId={projectId} />;
}

function ProjectGroups({ projectId }: { projectId: string | null }) {
  const { t } = useTranslation();
  const snapshot = useGroupsSnapshot();
  // Only transient refresh failures may reuse an authorized configuration.
  const index = snapshot.error && !isTransientGroupError(snapshot.error) ? undefined : snapshot.data;
  const { isOwner } = usePermissions();
  const [search, setSearch] = useState('');
  const [showAll, setShowAll] = useState(false);
  const [selectedGroupName, setSelectedGroupName] = useState<string | null>(null);
  const [contextOpen, setContextOpen] = useState(false);
  const [inboundModel, setInboundModel] = useState('');
  const [apiPath, setApiPath] = useState('');
  const [apiKeyId, setApiKeyId] = useState('');
  const [traceId, setTraceId] = useState('');
  const [threadId, setThreadId] = useState('');
  const [stream, setStream] = useState(false);
  const [promptTokens, setPromptTokens] = useState('');
  const [strategy, setStrategy] = useState<RoutingStrategy | 'system'>('system');
  const [selectedRequestId, setSelectedRequestId] = useState<number>();
  const [contextGroup, setContextGroup] = useState<string>();
  const [groupTab, setGroupTab] = useState('candidates');
  const [checkingAccess, setCheckingAccess] = useState<Error | null>(null);

  const useRequestSession = (request: RecentRoutingRequest) => {
    setApiPath(request.api_path);
    setApiKeyId(request.api_key_id == null ? '' : String(request.api_key_id));
    setTraceId(request.trace_id || '');
    setThreadId(request.thread_id || '');
    setStream(request.stream);
    setStrategy('system');
    setPromptTokens('');
    setInboundModel('');
    setSelectedRequestId(request.request_id);
  };

  const clearSession = () => {
    setTraceId('');
    setThreadId('');
    setSelectedRequestId(undefined);
  };

  const groups = useMemo(() => {
    const allGroups = index?.groups ?? [];
    const visibleGroups = showAll ? allGroups : allGroups.filter((group) => group.kinds.includes('mapping'));
    const query = search.trim().toLocaleLowerCase();
    if (!query) return visibleGroups;
    return visibleGroups.filter((group) => group.name.toLocaleLowerCase().includes(query));
  }, [search, showAll, index?.groups]);
  const selectedGroup = groups.find((group) => group.name === selectedGroupName) ?? groups[0];
  const participation = useGroupParticipation(selectedGroup?.name);
  const recent = useRecentRoutingRequests(selectedGroup?.name ?? null);

  if (selectedGroup && selectedGroup.name !== contextGroup) {
    setContextGroup(selectedGroup.name);
    setInboundModel('');
    setTraceId('');
    setThreadId('');
    setSelectedRequestId(undefined);
    setGroupTab('candidates');
  }

  const paths = index?.api_paths ?? [];
  const selectedPath = apiPath || paths.find((path) => path.id === 'anthropic_messages')?.id || paths[0]?.id || '';
  const textFields = useMemo(() => ({ inboundModel, traceId, threadId, promptTokens }), [inboundModel, traceId, threadId, promptTokens]);
  // Do not issue a full routing preview for each keystroke or keep the old
  // result on screen while the new text settles. Selections take effect at once.
  const editingText = useDebounce(textFields, 250) !== textFields;
  const inputProblem = !selectedPath ? 'axoGroups.context.noPath'
    : inboundModel && !inboundModel.trim() ? 'axoGroups.context.emptyModel'
    : promptTokens.trim() && (!Number.isSafeInteger(Number(promptTokens)) || Number(promptTokens) < 0) ? 'axoGroups.context.invalidTokens'
    : null;
  const previewInput = useMemo<PreviewRequest | null>(() => {
    if (!selectedGroup || inputProblem || editingText) return null;
    const input: PreviewRequest = {
      api_path: selectedPath,
      inbound_model: inboundModel.trim() || selectedGroup.name,
      stream,
    };
    if (strategy !== 'system') input.strategy = strategy;
    if (apiKeyId.trim()) input.api_key_id = Number(apiKeyId);
    if (traceId.trim()) input.trace_id = traceId.trim();
    if (threadId.trim()) input.thread_id = threadId.trim();
    if (promptTokens.trim()) input.prompt_tokens = Number(promptTokens);
    return input;
  }, [apiKeyId, inboundModel, selectedGroup?.name, selectedPath, strategy, stream, threadId, traceId, promptTokens, editingText, inputProblem]);
  const preview = useGroupPreview(selectedGroup?.name, index?.system_policy, previewInput);
  // A fast background poll can retain its current snapshot. Once expired,
  // invalidated or failed, cached dynamic ranks/health are no longer current.
  const livePreview = previewInput && !preview.isStale && !preview.error ? preview.data : undefined;
  const deniedRead = [snapshot.error, preview.error, recent.error].find(isGroupAccessError);
  const accessError = deniedRead || checkingAccess;
  const pageError = accessError || snapshot.error;
  const refreshing = snapshot.isFetching || preview.isFetching || recent.isFetching;

  const refresh = async () => {
    // All reads share the owner guard. A retry clears a first-fetch error on
    // start; do not reveal protected snapshots until the index authorizes us.
    if (accessError) setCheckingAccess(accessError);
    const [checkedIndex] = await Promise.all([
      snapshot.refetch(joinRead), previewInput && preview.refetch(joinRead), selectedGroup && projectId && recent.refetch(joinRead),
    ]);
    if (accessError && checkedIndex.isSuccess) setCheckingAccess(null);
  };

  return (
    <Main className='min-w-0 space-y-4'>
      <header className='flex min-w-0 flex-wrap items-start justify-between gap-3'>
        <div className='min-w-0'>
          <h1 className='text-2xl font-semibold tracking-tight'>{t('axoGroups.title')}</h1>
          <p className='text-muted-foreground mt-1 max-w-3xl text-sm'>{t('axoGroups.description')}</p>
        </div>
        <Button type='button' variant='outline' onClick={() => void refresh()} aria-busy={refreshing} className='shrink-0'>
          <RefreshCw className={`mr-2 size-4 ${refreshing ? 'animate-spin' : ''}`} />
          {t('axoGroups.refresh')}
        </Button>
      </header>

      {index && !accessError && <Collapsible open={contextOpen} onOpenChange={setContextOpen} className='min-w-0 rounded-xl border'>
        <CollapsibleTrigger asChild>
          <Button type='button' variant='ghost' className='flex h-auto w-full min-w-0 justify-between gap-3 rounded-xl px-4 py-3 text-left'>
            <span className='flex min-w-0 items-center gap-2'><SlidersHorizontal className='size-4 shrink-0' /><span className='min-w-0 truncate'>{t('axoGroups.context.title')}</span></span>
            <span className='text-muted-foreground shrink-0 text-xs'>{contextOpen ? t('axoGroups.context.hide') : t('axoGroups.context.show')}</span>
          </Button>
        </CollapsibleTrigger>
        <CollapsibleContent className='min-w-0 border-t px-4 py-4'>
          <p className='text-muted-foreground mb-3 text-xs'>{t('axoGroups.context.description')}</p>
          <div className='grid min-w-0 grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4'>
            <div className='min-w-0 space-y-1.5'>
              <Label htmlFor='axo-group-api-path'>{t('axoGroups.context.apiPath')}</Label>
              <Select value={selectedPath} onValueChange={(value) => { setApiPath(value); setSelectedRequestId(undefined); }}>
                <SelectTrigger id='axo-group-api-path' className='w-full min-w-0'><SelectValue placeholder={t('axoGroups.context.apiPath')} /></SelectTrigger>
                <SelectContent>{paths.map((path) => <SelectItem key={path.id} value={path.id}>{path.label} · {path.path}</SelectItem>)}</SelectContent>
              </Select>
            </div>
            <div className='min-w-0 space-y-1.5'>
              <Label htmlFor='axo-group-api-key'>{t('axoGroups.context.apiKey')}</Label>
              <Select value={apiKeyId || 'none'} onValueChange={(value) => { setApiKeyId(value === 'none' ? '' : value); setSelectedRequestId(undefined); }}>
                <SelectTrigger id='axo-group-api-key' className='w-full min-w-0'><SelectValue placeholder={t('axoGroups.context.none')} /></SelectTrigger>
                <SelectContent>
                  <SelectItem value='none'>{t('axoGroups.context.none')}</SelectItem>
                  {index.api_keys.map((key) => <SelectItem key={key.id} value={String(key.id)}>{t('axoGroups.context.keyOption', { name: key.name || t('axoGroups.context.unknown'), id: key.id })}</SelectItem>)}
                </SelectContent>
              </Select>
              <p className='text-muted-foreground break-words text-[11px]'>{t('axoGroups.context.apiKeyHelp')}</p>
            </div>
            <div className='min-w-0 space-y-1.5'><Label htmlFor='axo-group-trace'>{t('axoGroups.context.traceId')}</Label><Input id='axo-group-trace' value={traceId} onChange={(event) => { setTraceId(event.target.value); setSelectedRequestId(undefined); }} className='min-w-0' placeholder={t('axoGroups.context.optional')} /></div>
            <div className='min-w-0 space-y-1.5'><Label htmlFor='axo-group-thread'>{t('axoGroups.context.threadId')}</Label><Input id='axo-group-thread' value={threadId} onChange={(event) => { setThreadId(event.target.value); setSelectedRequestId(undefined); }} className='min-w-0' placeholder={t('axoGroups.context.optional')} /></div>
            <div className='min-w-0 space-y-1.5'><Label htmlFor='axo-group-inbound-model'>{t('axoGroups.context.inboundModel')}</Label><Input id='axo-group-inbound-model' value={inboundModel} onChange={(event) => { setInboundModel(event.target.value); setSelectedRequestId(undefined); }} className='min-w-0' placeholder={selectedGroup?.name || t('axoGroups.context.inboundModel')} /></div>
            <div className='min-w-0 space-y-1.5'><Label htmlFor='axo-group-strategy'>{t('axoGroups.context.strategy')}</Label><Select value={strategy} onValueChange={(value) => { setStrategy(value as RoutingStrategy | 'system'); setSelectedRequestId(undefined); }}><SelectTrigger id='axo-group-strategy' className='w-full min-w-0'><SelectValue /></SelectTrigger><SelectContent><SelectItem value='system'>{t('axoGroups.context.currentPolicy')}</SelectItem>{strategies.map((value) => <SelectItem key={value} value={value}>{t(`axoGroups.dynamic.${value === 'round-robin' ? 'roundRobin' : value === 'circuit-breaker' ? 'circuitBreaker' : value}`)}</SelectItem>)}</SelectContent></Select></div>
            <div className='min-w-0 space-y-1.5'><Label htmlFor='axo-group-prompt-tokens'>{t('axoGroups.context.promptTokens')}</Label><Input id='axo-group-prompt-tokens' type='number' min={0} step={1} value={promptTokens} onChange={(event) => { setPromptTokens(event.target.value); setSelectedRequestId(undefined); }} className='min-w-0' placeholder={t('axoGroups.context.unknown')} /></div>
            <label className='flex min-w-0 items-center gap-2 self-end pb-2 text-sm'><input type='checkbox' checked={stream} onChange={(event) => { setStream(event.target.checked); setSelectedRequestId(undefined); }} />{t('axoGroups.context.stream')}</label>
          </div>
          <p className='text-muted-foreground mt-3 break-words text-xs'>{t('axoGroups.context.partialWarning')}</p>
        </CollapsibleContent>
      </Collapsible>}

      {snapshot.isLoading && <p role='status' className='text-muted-foreground text-sm'>{t('axoGroups.loading')}</p>}
      {pageError && <Alert variant={!accessError && index ? 'default' : 'destructive'}>
        <AlertTitle>{t(accessError ? 'axoGroups.accessError' : index ? 'axoGroups.snapshotStale' : 'axoGroups.loadError')}</AlertTitle>
        <AlertDescription className='flex min-w-0 flex-wrap items-center gap-2 break-words'>
          <span className='min-w-0'>{errorMessage(pageError)}</span>
          <Button type='button' size='sm' variant='outline' onClick={accessError ? () => void refresh() : () => void snapshot.refetch(joinRead)}>{t('axoGroups.retry')}</Button>
        </AlertDescription>
      </Alert>}
      {index && !accessError && (
        <>
          <div className='flex min-w-0 flex-wrap items-center gap-2'>
            <div className='relative min-w-0 flex-1 sm:max-w-sm'><Search className='text-muted-foreground absolute top-2.5 left-3 size-4' /><Input id='axo-group-search' aria-label={t('axoGroups.search')} value={search} onChange={(event) => setSearch(event.target.value)} className='min-w-0 pl-9' placeholder={t('axoGroups.search')} /></div>
            <Button type='button' variant={showAll ? 'default' : 'outline'} onClick={() => setShowAll((value) => !value)} className='shrink-0'>{showAll ? t('axoGroups.mappingOnly') : t('axoGroups.allInbound')}</Button>
            <span className='text-muted-foreground text-xs'>{t('axoGroups.groupCount', { count: groups.length })}</span>
          </div>
          {groups.length === 0 ? <p className='text-muted-foreground rounded-xl border border-dashed p-8 text-center text-sm'>{t('axoGroups.empty')}</p> : <div className='grid min-w-0 grid-cols-1 items-start gap-4 lg:grid-cols-[15rem_minmax(0,1fr)] xl:grid-cols-[18rem_minmax(0,1fr)]' data-testid='axo-groups-master-detail'>
            <nav aria-label={t('axoGroups.groupPicker')} className='min-w-0 rounded-xl border p-1 lg:sticky lg:top-4'>
              <div className='max-h-64 space-y-1 overflow-y-auto lg:max-h-[calc(100vh-12rem)]'>
                {groups.map((group) => <Button key={group.name} type='button' variant={selectedGroup?.name === group.name ? 'secondary' : 'ghost'} aria-pressed={selectedGroup?.name === group.name} data-group-name={group.name} onClick={() => setSelectedGroupName(group.name)} className='h-auto w-full min-w-0 justify-between gap-3 px-3 py-3 text-left'>
                  <span className='min-w-0 truncate font-mono text-sm' title={group.name}>{group.name}</span>
                  <span className='text-muted-foreground shrink-0 text-xs tabular-nums' aria-label={t('axoGroups.memberCount', { count: group.channel_count })}>{group.channel_count}</span>
                </Button>)}
              </div>
            </nav>
            {selectedGroup && <GroupCard
              key={selectedGroup.name}
              group={selectedGroup}
              preview={livePreview}
              referencePolicy={strategy === 'system' ? index.system_policy : strategy}
              previewLoading={!livePreview && (preview.isFetching || editingText)}
              previewError={inputProblem ? new Error(t(inputProblem)) : preview.error}
              onRetryPreview={previewInput ? () => void preview.refetch(joinRead) : undefined}
              tab={groupTab}
              onTabChange={setGroupTab}
              canManageParticipation={isOwner}
              pendingChannelIds={participation.pendingIds}
              participationErrors={participation.errors}
              onParticipationChange={(channelId, enabled) => { if (isOwner) participation.save(channelId, enabled); }}
              recent={projectId ? <RecentRouting requests={recent.data?.requests ?? []} selectedRequestId={selectedRequestId} onSelect={useRequestSession} loading={recent.isLoading} error={recent.error} /> : <p className='text-muted-foreground text-sm'>{t('axoGroups.recent.selectProject')}</p>}
              recentRequests={recent.data?.requests}
              recentError={recent.error}
              toolbar={(traceId || threadId) ? <div className='flex min-w-0 flex-wrap items-center gap-2 rounded-lg bg-muted/40 px-3 py-2 text-xs'>
                <span className='font-medium'>{t('axoGroups.scope.session')}</span>
                {selectedRequestId && <span>{t('axoGroups.recent.request', { id: selectedRequestId })}</span>}
                <Button type='button' variant='ghost' size='sm' onClick={clearSession} className='ml-auto h-6 px-2 text-xs'>{t('axoGroups.scope.clear')}</Button>
                {livePreview && !livePreview.members.some((member) => member.sticky_source) && <span className='w-full text-amber-700 dark:text-amber-300'>{t('axoGroups.scope.noAffinity')}</span>}
              </div> : undefined}
            />}
          </div>}
        </>
      )}
    </Main>
  );
}
