import { useEffect, useId, useState, useSyncExternalStore } from 'react';
import { onlineManager, useIsFetching, useIsMutating, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { z } from 'zod';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';
import { apiRequest } from '@/lib/api-client';
import { useAuthStore } from '@/stores/authStore';
import { selectClassName } from './shared';

const endpoint = '/admin/axo/exit-ports';
const listKey = ['axo', 'egress', 'exit-ports'] as const;
export const activeExitPortQueries = { queryKey: listKey, type: 'active' } as const;
const subscribeOnline = (notify: () => void) => onlineManager.subscribe(notify);
const isOnline = () => onlineManager.isOnline();

const count = z.number().int().nonnegative();
const portSchema = z.object({
  address: z.string().regex(/^(?:[a-z0-9.-]+|\[[a-f0-9:.]+\]):\d{1,5}$/i),
  port: z.number().int().min(1).max(65535),
  listener: z.enum(['listening', 'not_listening', 'unknown']).catch('unknown'),
  control: z.enum(['managed', 'scoped', 'account_fixed', 'unmanaged', 'unknown']).catch('unknown'),
  channel_count: count,
  enabled_channel_count: count,
  account_count: count,
}).refine((row) => row.address.endsWith(`:${row.port}`));
const inventorySchema = z.object({ ports: z.array(portSchema) });
// Only display host identifiers vouched for by this port's controller, never URLs or controller metadata.
const allowedHostsSchema = z.array(z.string().max(253).regex(/^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$/)).min(1).max(16);

export type ExitPortRow = z.infer<typeof portSchema> & { nodeControl: boolean };
type Endpoint = Pick<ExitPortRow, 'address' | 'port'>;
const nodeKey = ({ address, port }: Endpoint) => [...listKey, address, port] as const;
type Snapshot = { selected: string; choices: string[]; allowedHosts?: string[] };
type ExitResponse = { available: boolean; port: number; selected: string; choices: string[]; allowed_hosts?: unknown; reason?: string };
type Selection = { expected: string; node: string; allowedHosts?: string[] };
type Problem = 'conflict' | 'missing' | 'failed' | 'denied' | 'portMismatch' | 'scopeUnverified' | 'scopeChanged' | 'noControl' | 'control.account_fixed' | 'control.unmanaged';
type Notice = Problem | { confirmed: Snapshot } | null;

class ExitError extends Error {
  constructor(readonly status: number, readonly problem: Problem = status === 409 ? 'conflict' : status === 401 || status === 403 ? 'denied' : 'failed') {
    super(problem);
  }
}

async function request<T>(path: string, selection?: Selection): Promise<T> {
  const { accessToken, user } = useAuthStore.getState().auth;
  if (!accessToken || user?.isOwner !== true) throw new ExitError(403);
  try {
    return await apiRequest<T>(path, selection
      ? { requireAuth: true, method: 'POST', body: { expected: selection.expected, node: selection.node } }
      : { requireAuth: true });
  } catch (error) {
    const status = error && typeof error === 'object' && 'status' in error && typeof error.status === 'number' ? error.status : 0;
    // A denial from the optional controller is not an authentication decision for settings.
    if (status === 401) throw new ExitError(403, 'denied');
    // Keep controller diagnostics and response bodies out of both the UI and its cache.
    if (selection && error instanceof Error) {
      if (status === 400 && error.message === 'invalid_node') throw new ExitError(status, 'missing');
      if (status === 403 && (error.message === 'account_fixed' || error.message === 'unmanaged')) {
        throw new ExitError(status, `control.${error.message}`);
      }
    }
    throw new ExitError(status);
  }
}

async function requestPorts(): Promise<ExitPortRow[]> {
  const parsed = inventorySchema.safeParse(await request<unknown>(endpoint));
  if (!parsed.success) throw new ExitError(0);
  const { ports } = parsed.data;
  const occurrences = new Map<number, number>();
  for (const { port } of ports) occurrences.set(port, (occurrences.get(port) ?? 0) + 1);
  // The control route takes a number, not an address. Never let a same-number sibling borrow it.
  return ports.map((row) => ({
    ...row,
    nodeControl: (row.control === 'managed' || row.control === 'scoped') && row.listener === 'listening' &&
      row.address === `127.0.0.1:${row.port}` && occurrences.get(row.port) === 1,
  }));
}

async function requestNode(port: number, control: ExitPortRow['control'], selection?: Selection): Promise<Snapshot> {
  const data = await request<ExitResponse>(`${endpoint}/${port}/${selection ? 'select' : 'node'}`, selection);
  if (data?.port !== port) throw new ExitError(0, 'portMismatch');
  if (data.available === false) {
    if (data.reason === 'account_fixed' || data.reason === 'unmanaged') throw new ExitError(0, `control.${data.reason}`);
    if (data.reason === 'not_configured') throw new ExitError(0, 'noControl');
  }
  if (data.available !== true || typeof data.selected !== 'string' || !data.selected.trim() || !Array.isArray(data.choices) ||
      !data.choices.every((name) => typeof name === 'string' && name.trim() !== '') || !data.choices.includes(data.selected)) {
    throw new ExitError(0);
  }
  if (control === 'scoped' || data.allowed_hosts !== undefined) {
    const hosts = allowedHostsSchema.safeParse(data.allowed_hosts);
    if (control !== 'scoped' || !hosts.success || new Set(hosts.data).size !== hosts.data.length) {
      throw new ExitError(0, 'scopeUnverified');
    }
    return { selected: data.selected, choices: data.choices, allowedHosts: hosts.data };
  }
  return { selected: data.selected, choices: data.choices };
}

function sameHosts(left: string[] | undefined, right: string[] | undefined) {
  return left === right || (!!left && !!right && left.length === right.length && left.every((host, i) => host === right[i]));
}

function selectionProblem(snapshot: Snapshot | undefined, selection: Selection, control: ExitPortRow['control']): Problem | null {
  if (!snapshot) return 'failed';
  if ((control === 'scoped') !== !!snapshot.allowedHosts?.length) return 'scopeUnverified';
  if (!sameHosts(snapshot.allowedHosts, selection.allowedHosts)) return 'scopeChanged';
  if (!snapshot.choices.includes(selection.node)) return 'missing';
  if (selection.expected !== snapshot.selected || selection.node === snapshot.selected) return 'conflict';
  return null;
}

export function useExitPortNode({ address, port, control }: Pick<ExitPortRow, 'address' | 'port' | 'control'>) {
  const client = useQueryClient();
  const queryKey = nodeKey({ address, port });
  const [notice, setNotice] = useState<Notice>(null);
  const query = useQuery({
    queryKey,
    queryFn: () => requestNode(port, control),
    retry: false,
    staleTime: 0,
    refetchOnWindowFocus: false,
  });
  const confirmedSnapshot = () => {
    const state = client.getQueryState<Snapshot>(queryKey);
    return state?.status === 'success' && state.fetchStatus === 'idle' && !state.isInvalidated ? state.data : undefined;
  };
  const apply = useMutation({
    mutationKey: queryKey,
    mutationFn: async (selection: Selection) => {
      const list = client.getQueryState<ExitPortRow[]>(listKey);
      if (!isOnline() || list?.status !== 'success' || list.fetchStatus !== 'idle' || list.isInvalidated ||
          !list.data?.some((row) => row.address === address && row.port === port && row.control === control && row.nodeControl)) {
        throw new ExitError(0);
      }
      const problem = selectionProblem(confirmedSnapshot(), selection, control);
      if (problem) throw new ExitError(0, problem);
      return requestNode(port, control, selection);
    },
    retry: false,
    networkMode: 'always', // Never queue a switch for replay after reconnect.
    // Cache the server's observed reply, never an optimistic selection. Confirm against the subsequent GET.
    onSuccess: (actual) => { client.setQueryData(queryKey, actual); },
    onError: (error) => setNotice(error instanceof ExitError ? error.problem : 'failed'),
    onSettled: async (reply, error, { node, allowedHosts }) => {
      await client.invalidateQueries({ queryKey, exact: true });
      if (!error) {
        void client.invalidateQueries({ queryKey: ['axo', 'egress', 'proxy-health'], type: 'active' });
      }
      const actual = confirmedSnapshot();
      if (actual && actual.selected !== node && !actual.choices.includes(node)) setNotice('missing');
      else if (!error) {
        if (!reply || !actual) setNotice('failed');
        else if (!sameHosts(reply.allowedHosts, allowedHosts) || !sameHosts(actual.allowedHosts, allowedHosts)) setNotice('scopeChanged');
        else setNotice(reply.selected === node && actual.selected === node ? { confirmed: actual } : 'conflict');
      }
    },
  });
  return { query, apply, notice, setNotice };
}

function NodeSummary({ current, last }: { current: string; last?: string }) {
  const { t } = useTranslation();
  return (
    <dl className='grid min-w-0 grid-cols-[auto_minmax(0,1fr)] items-baseline gap-x-3 gap-y-1 text-sm'>
      <dt className='text-muted-foreground'>{t('axoEgress.ports.current')}</dt>
      <dd className='font-medium [overflow-wrap:anywhere]'>{current}</dd>
      {last && <>
        <dt className='text-muted-foreground'>{t('axoEgress.ports.lastConfirmed')}</dt>
        <dd className='[overflow-wrap:anywhere]'>{last}</dd>
      </>}
    </dl>
  );
}

function ManagedNode({ row, inventoryBusy }: { row: ExitPortRow; inventoryBusy: boolean }) {
  const { t } = useTranslation();
  const scopeId = useId();
  const { query, apply, notice, setNotice } = useExitPortNode(row);
  const [selection, setSelection] = useState<Selection | null>(null);
  const { refetch } = query;
  const checking = query.isFetching || apply.isPending;
  // A refresh can reclassify the same address:port while its previous GET is still finishing.
  const scopeMismatch = !!query.data && (row.control === 'scoped') !== !!query.data.allowedHosts?.length;
  const ready = !scopeMismatch && query.isSuccess && query.fetchStatus === 'idle' && !apply.isPending ? query.data : undefined;
  const busy = inventoryBusy || query.fetchStatus !== 'idle' || apply.isPending;
  const problem = selection && selectionProblem(ready, selection, row.control);
  const failure = query.error instanceof ExitError ? query.error.problem : scopeMismatch ? 'scopeUnverified' : 'failed';

  // A refresh can revoke a draft, but must never silently rebase its expected node.
  useEffect(() => {
    if (!problem || busy) return;
    setSelection(null);
    if (problem !== 'failed') {
      setNotice(problem);
      void refetch();
    }
  }, [problem, busy, refetch, setNotice]);

  return (
    <>
      <NodeSummary current={ready?.selected ?? t(checking || query.isPending ? 'axoEgress.ports.checking' : 'axoEgress.ports.unknown')}
        last={!ready && failure !== 'denied' ? query.data?.selected : undefined} />
      {(query.isError || scopeMismatch) && !checking && <p role='alert' className='text-destructive text-sm'>
        {t(`axoEgress.ports.${failure === 'failed' ? 'readFailed' : failure}`)}
      </p>}
      {ready?.allowedHosts && <div id={scopeId} className='text-muted-foreground space-y-1 text-sm'>
        <p>{t('axoEgress.ports.scopedHint')}</p>
        <p className='font-mono [overflow-wrap:anywhere]'>{ready.allowedHosts.join(' · ')}</p>
      </div>}
      {ready && (ready.choices.some((node) => node !== ready.selected) ? (
        <div className='flex flex-wrap items-end gap-2'>
          <label className='grid min-w-0 grow basis-48 gap-1 text-sm font-medium'>
            <span>{t('axoEgress.ports.switchTo')}<span className='sr-only'> · {row.address}</span></span>
            <select className={selectClassName} aria-describedby={ready.allowedHosts ? scopeId : undefined} disabled={busy} value={problem ? '' : selection?.node ?? ''}
              onChange={({ currentTarget: { value } }) => {
                setNotice(null);
                setSelection(value ? { expected: ready.selected, node: value, allowedHosts: ready.allowedHosts } : null);
              }}>
              <option value='' disabled>{t('axoEgress.ports.choose')}</option>
              {ready.choices.map((node) => <option key={node} value={node} disabled={node === ready.selected}>{node}</option>)}
            </select>
          </label>
          {selection && !problem && <Button type='button' disabled={busy} onClick={() => {
            setSelection(null);
            setNotice(null);
            apply.mutate(selection);
          }}>{t('axoEgress.ports.apply')}<span className='sr-only'> · {row.address}</span></Button>}
        </div>
      ) : <p className='text-muted-foreground text-sm'>{t('axoEgress.ports.noAlternative')}</p>)}
      {typeof notice === 'string' && <p role='alert' className='text-destructive text-sm'>{t(`axoEgress.ports.${notice}`)}</p>}
      {notice && typeof notice !== 'string' && notice.confirmed.selected === ready?.selected && sameHosts(notice.confirmed.allowedHosts, ready?.allowedHosts) &&
        <p role='status' className='text-sm'>{t('axoEgress.ports.confirmed')}</p>}
    </>
  );
}

export function ExitPortDetails({ row, verified, inventoryBusy }: { row: ExitPortRow; verified: boolean; inventoryBusy: boolean }) {
  const { t } = useTranslation();
  const client = useQueryClient();
  return (
    <div data-testid='exit-port-details' className='min-w-0 space-y-2'>
      {verified && row.nodeControl && row.control === 'managed' && row.port === 7979 &&
        <p className='text-muted-foreground text-sm'>{t('axoEgress.ports.shared')}</p>}
      <p className='text-sm font-medium'>
        {t(`axoEgress.ports.listener.${verified ? row.listener : 'unknown'}`)} · {t(`axoEgress.ports.control.${verified ? row.control : 'unknown'}`)}
      </p>
      <p className='text-muted-foreground text-sm'>{t('axoEgress.ports.usage', {
        channels: row.channel_count, enabled: row.enabled_channel_count, accounts: row.account_count,
      })}</p>
      {verified && row.nodeControl ? <ManagedNode key={row.control} row={row} inventoryBusy={inventoryBusy} /> :
        <NodeSummary current={t(!verified || row.listener !== 'listening' ? 'axoEgress.ports.unknown' : 'axoEgress.ports.noControl')}
          last={client.getQueryData<Snapshot>(nodeKey(row))?.selected} />}
    </div>
  );
}

export interface ExitPortInventory {
  rows?: ExitPortRow[];
  verified: boolean;
  inventoryBusy: boolean;
  loading: boolean;
  problem: 'denied' | 'offline' | 'listFailed' | null;
  refreshing: boolean;
  refresh: () => Promise<void>;
}

// Mounted only in the owner branch of System → Proxy presets. Preset CRUD does not depend on this query.
export function useExitPortInventory(): ExitPortInventory {
  const client = useQueryClient();
  const fetching = useIsFetching(activeExitPortQueries);
  const switching = useIsMutating({ mutationKey: listKey });
  const online = useSyncExternalStore(subscribeOnline, isOnline, isOnline);
  const query = useQuery({ queryKey: listKey, queryFn: requestPorts, retry: false, staleTime: 0, refetchOnWindowFocus: false });
  const denied = query.error instanceof ExitError && query.error.problem === 'denied';
  const rows = denied ? undefined : query.data;
  const verified = online && query.isSuccess && query.fetchStatus !== 'paused';
  return {
    rows, verified, inventoryBusy: query.isFetching,
    loading: online && query.isPending,
    problem: denied ? 'denied' : !online ? 'offline' : query.isError ? 'listFailed' : null,
    refreshing: fetching > 0 || switching > 0,
    refresh: () => client.refetchQueries(activeExitPortQueries),
  };
}
