'use client';

import { useEffect, useId, useMemo, useRef, useState, type ReactNode } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Activity, Loader2, Pencil, Plus, RefreshCw, Trash2 } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Switch } from '@/components/ui/switch';
import { ProxyLocation, ProxyLatency } from './proxy-location';
import { ConfirmDialog } from '@/components/confirm-dialog';
import { usePermissions } from '@/hooks/usePermissions';
import { cn } from '@/lib/utils';
import { useAuthStore } from '@/stores/authStore';
import { useExitPortInventory, type ExitPortInventory, type ExitPortRow } from '@/features/axo-egress/components/shared-exit-card';
import { inspectPresetAddress, presetName } from '../data/proxy-preset-address';
import {
  activeProxyHealthQueries,
  canonicalHealthAddress,
  deriveRowHealthDisplay,
  formatSampleTime,
  PROXY_HEALTH_INTERVALS,
  useProxyHealth,
  type ProxyHealthRow,
  type ProxyHealthState,
  type RowHealthDisplayState,
} from '../data/proxy-health';
import { useDeleteProxyPreset, useProxyPresetSummaries, type ProxyPresetSummary } from '../data/system';
import { ProxyPresetEditDialog } from './proxy-preset-edit-dialog';

type Draft = { preset?: ProxyPresetSummary; initialAddress?: string };
type ListProps = {
  presets?: ProxyPresetSummary[];
  presetsUpdatedAt: number;
  edit?: (draft: Draft) => void;
  remove?: (preset: ProxyPresetSummary) => void;
};
type EndpointGroup = {
  label: string | null;
  canonicalAddress: string | null;
  health?: ProxyHealthRow;
  saved: { preset: ProxyPresetSummary; scheme?: string }[];
};

function groupEndpoints(
  ports: ExitPortRow[] | undefined,
  presets: ProxyPresetSummary[] | undefined,
  healthRows?: ProxyHealthRow[]
) {
  const groups = new Map<string, EndpointGroup>();
  for (const port of ports ?? []) {
    const key = inspectPresetAddress(`http://${port.address}`)?.endpoint ?? port.address;
    groups.set(key, { label: port.address, canonicalAddress: key, saved: [] });
  }
  for (const [index, preset] of (presets ?? []).entries()) {
    const address = inspectPresetAddress(preset.url);
    // Non-endpoint legacy URLs keep their own editable record but can never acquire node controls or health probes.
    const key = address?.endpoint ?? `legacy-${index}`;
    const group: EndpointGroup = groups.get(key) ?? {
      label: address?.endpoint ?? address?.label ?? null,
      canonicalAddress: address?.endpoint ?? null,
      saved: [],
    };
    group.saved.push({ preset, scheme: address?.scheme });
    groups.set(key, group);
  }
  for (const row of healthRows ?? []) {
    const key = canonicalHealthAddress(row.address);
    const group: EndpointGroup = groups.get(key) ?? {
      label: row.address,
      canonicalAddress: key,
      saved: [],
    };
    group.health = row;
    groups.set(key, group);
  }
  return Array.from(groups.entries());
}

function statusBadgeClass(state: RowHealthDisplayState): string {
  switch (state) {
    case 'available':
      return 'border-emerald-500/40 bg-emerald-500/10 text-emerald-700 dark:text-emerald-400';
    case 'unavailable':
      return 'border-destructive/40 bg-destructive/10 text-destructive';
    case 'stale':
      return 'border-amber-500/40 bg-amber-500/10 text-amber-700 dark:text-amber-400';
    case 'checking':
      return 'border-border bg-muted text-foreground';
    default:
      return 'border-border bg-transparent text-muted-foreground';
  }
}


function EndpointTable({
  presets,
  edit,
  remove,
  inventory,
  health,
}: Omit<ListProps, 'presetsUpdatedAt'> & { inventory?: ExitPortInventory; health?: ProxyHealthState }) {
  const { t, i18n } = useTranslation();
  const ownerMode = Boolean(inventory && health);
  const [healthNow, setHealthNow] = useState(() => Date.now());
  useEffect(() => {
    if (!ownerMode) return;
    const timer = setInterval(() => setHealthNow(Date.now()), 30_000);
    return () => clearInterval(timer);
  }, [ownerMode]);
  const groups = useMemo(
    () => groupEndpoints(inventory?.rows, presets, health?.rows),
    [inventory?.rows, presets, health?.rows]
  );

  if (groups.length === 0) {
    if (presets === undefined || (ownerMode && (inventory?.loading || health?.loading))) return null;
    return (
      <p className='text-muted-foreground text-sm'>
        {t(ownerMode ? 'system.proxy.noEndpoints' : 'system.proxy.empty')}
      </p>
    );
  }

  return (
    <div className='w-full min-w-0 overflow-x-auto rounded-xl border'>
      <table aria-label={t('system.proxy.aria.table')} data-testid='proxy-endpoints-table' className='w-full border-collapse text-sm'>
        <thead className='bg-muted/40 text-muted-foreground border-b text-xs'>
          <tr>
            <th scope='col' className='px-2.5 py-2 text-left font-medium whitespace-nowrap'>{t('system.proxy.columns.name')}</th>
            {ownerMode ? (
              <>
                <th scope='col' className='px-2.5 py-2 text-left font-medium whitespace-nowrap'>{t('system.proxy.columns.status')}</th>
                <th scope='col' className='px-2.5 py-2 text-left font-medium whitespace-nowrap'>{t('system.proxy.columns.region')}</th>
                <th scope='col' className='px-2.5 py-2 text-left font-medium whitespace-nowrap'>{t('system.proxy.columns.checkedAt')}</th>
              </>
            ) : (
              <th scope='col' className='px-2.5 py-2 text-left font-medium whitespace-nowrap'>{t('system.proxy.columns.protocol')}</th>
            )}
            <th scope='col' className='px-2.5 py-2 text-right font-medium whitespace-nowrap'>{t('system.proxy.columns.actions')}</th>
          </tr>
        </thead>
        {groups.flatMap(([key, { label, canonicalAddress, health: healthRow, saved }]) => (saved.length ? saved : [undefined]).map((item, index) => {
          const heading = label ?? t('system.proxy.hiddenAddress');
          const preset = item?.preset;
          const scheme = item?.scheme?.toUpperCase();
          const primaryName = presetName(preset?.name);
          const actionName = primaryName || heading;

          const rowChecking = ownerMode && health ? health.isRowChecking(healthRow?.id) : false;
          const display = ownerMode && health ? deriveRowHealthDisplay(health, healthRow, rowChecking, healthNow) : null;
          const statusText = display ? t(`system.proxy.health.status.${display.state}`) : null;
          const locale = i18n.language || 'en';
          const sampleTime = display ? formatSampleTime(display.checkedAt, locale) : null;

          return (
            <tbody
              key={`${key}/${index}`}
              data-testid='proxy-endpoint'
              data-endpoint={heading}
              aria-label={heading}
              className='border-b last:border-b-0'
            >
              <tr data-testid='proxy-endpoint-row' className='hover:bg-muted/30 transition-colors'>
                <th scope='row' className='px-2.5 py-2 text-left font-normal whitespace-nowrap'>
                  <div className='min-w-0 max-w-[22rem] space-y-1'>
                    <p className='truncate font-medium' title={primaryName || heading}>{primaryName || heading}</p>
                    {primaryName && <p className='text-muted-foreground truncate font-mono text-xs' title={heading}>{heading}</p>}
                    {ownerMode && scheme && <span className='text-muted-foreground font-mono text-[10px] uppercase'>{scheme}</span>}
                    {ownerMode && presets !== undefined && !preset && <span className='text-muted-foreground text-[10px]'>{t('system.proxy.unsaved')}</span>}
                  </div>
                </th>

                {ownerMode && display && statusText && inventory && health ? (
                  <>
                    <td className='px-2.5 py-2 whitespace-nowrap'>
                      <Badge
                        variant='outline'
                        data-testid='proxy-health-status'
                        data-status={display.state}
                        aria-label={t('system.proxy.aria.status', { endpoint: heading, status: statusText })}
                        className={cn('gap-1 font-medium', statusBadgeClass(display.state))}
                      >
                        {display.checking && <Loader2 aria-hidden='true' className='size-3 animate-spin' />}
                        {statusText}
                      </Badge>
                      <span className='ml-1.5'><ProxyLatency display={display} /></span>
                    </td>
                    <td className='px-2.5 py-2 text-xs whitespace-nowrap'>
                      <ProxyLocation display={display} />
                    </td>
                    <td
                      data-testid='proxy-health-checked-at'
                      className={cn('px-2.5 py-2 text-xs whitespace-nowrap tabular-nums', display.stale && 'text-muted-foreground')}
                    >
                      {sampleTime ? (
                        <time dateTime={display.checkedAt ?? undefined} title={t('system.proxy.health.asOf', { time: sampleTime.full })}>
                          {sampleTime.compact}
                        </time>
                      ) : (
                        <span className='text-muted-foreground'>—</span>
                      )}
                    </td>
                  </>
                ) : (
                  <td className='text-muted-foreground px-2.5 py-2 font-mono text-xs whitespace-nowrap uppercase'>
                    {scheme || '—'}
                  </td>
                )}

                <td className='px-2.5 py-2 text-right whitespace-nowrap'>
                  <div className='inline-flex items-center justify-end gap-1'>
                    {edit && (preset || (presets !== undefined && canonicalAddress)) && (
                      <Button
                        type='button'
                        size='sm'
                        variant='ghost'
                        data-testid='proxy-edit'
                        className='h-7 px-2 text-xs'
                        aria-label={`${t('common.buttons.edit')} · ${actionName}`}
                        onClick={() => edit(preset ? { preset } : { initialAddress: canonicalAddress! })}
                      >
                        <Pencil aria-hidden='true' className='size-3.5' />
                        {t('common.buttons.edit')}
                      </Button>
                    )}
                    {preset && remove && (
                      <Button
                        type='button'
                        size='icon'
                        variant='ghost'
                        className='size-7'
                        aria-label={`${t('common.buttons.delete')} · ${actionName}`}
                        onClick={() => remove(preset)}
                      >
                        <Trash2 aria-hidden='true' className='size-3.5' />
                      </Button>
                    )}
                  </div>
                </td>
              </tr>
            </tbody>
          );
        }))}
      </table>
    </div>
  );
}

function OwnerEndpoints({
  presets,
  presetsUpdatedAt,
  edit,
  remove,
  canWrite,
  onCreate,
  presetBanner,
  draft,
  onClose,
}: ListProps & { canWrite: boolean; onCreate: () => void; presetBanner: ReactNode; draft: Draft | null; onClose: () => void }) {
  const { t } = useTranslation();
  const client = useQueryClient();
  const inventory = useExitPortInventory();
  const health = useProxyHealth();
  const prevPresetsUpdatedAt = useRef(presetsUpdatedAt);
  const [preferredInterval, setPreferredInterval] = useState<15 | 30 | 60>(30);
  const scheduleId = useId();
  const scheduleHintId = useId();
  useEffect(() => {
    if (health.intervalMinutes) setPreferredInterval(health.intervalMinutes);
  }, [health.intervalMinutes]);

  useEffect(() => {
    if (presetsUpdatedAt > 0 && prevPresetsUpdatedAt.current > 0 && presetsUpdatedAt !== prevPresetsUpdatedAt.current) {
      void client.invalidateQueries(activeProxyHealthQueries);
    }
    prevPresetsUpdatedAt.current = presetsUpdatedAt;
  }, [client, presetsUpdatedAt]);

  const scheduleDisabled =
    !health.verified || health.schedulePending || health.problem === 'denied' || health.problem === 'offline';
  const refreshing = inventory.refreshing || health.refreshing;

  return (
    <>
      <header className='flex flex-wrap items-center justify-between gap-2'>
        <div className='flex flex-wrap items-center gap-2'>
          <h2 id='proxy-presets-title' className='text-xl font-semibold'>{t('system.proxy.title')}</h2>
          {health.running && (
            <span role='status' data-testid='proxy-health-running' className='text-muted-foreground inline-flex items-center gap-1 text-xs'>
              <Loader2 aria-hidden='true' className='size-3 animate-spin' />
              {t('system.proxy.health.running')}
            </span>
          )}
        </div>

        <div className='flex flex-wrap items-center gap-2'>
          <div className='flex flex-wrap items-center gap-2' title={t('system.proxy.health.scheduleHint')}>
            <label htmlFor={scheduleId} className='text-xs font-medium'>{t('system.proxy.health.scheduleLabel')}</label>
            <Switch id={scheduleId} data-testid='proxy-health-auto' aria-label={t('system.proxy.health.scheduleLabel')}
              aria-describedby={scheduleHintId} disabled={scheduleDisabled}
              checked={health.verified && (health.intervalMinutes ?? 0) > 0}
              onCheckedChange={(checked) => health.setSchedule(checked ? preferredInterval : 0)} />
            <select
              data-testid='proxy-health-schedule'
              aria-label={t('system.proxy.health.scheduleAria')}
              className='border-input bg-background text-foreground focus-visible:ring-ring h-8 rounded-md border px-2 text-xs font-medium focus-visible:outline-none focus-visible:ring-2 disabled:opacity-50'
              disabled={scheduleDisabled}
              value={String(health.intervalMinutes || preferredInterval)}
              onChange={({ currentTarget: { value } }) => {
                const next = Number(value);
                if (next === 15 || next === 30 || next === 60) {
                  setPreferredInterval(next);
                  if (health.intervalMinutes) health.setSchedule(next);
                }
              }}
            >
              {PROXY_HEALTH_INTERVALS.filter((interval) => interval > 0).map((interval) => (
                <option key={interval} value={String(interval)}>{t(`system.proxy.health.interval.${interval}`)}</option>
              ))}
            </select>
            <span id={scheduleHintId} className='sr-only'>{t('system.proxy.health.scheduleHint')}</span>
          </div>

          <Button
            type='button'
            variant='outline'
            size='sm'
            data-testid='proxy-health-run-now'
            aria-label={t('system.proxy.health.checkAllAria')}
            disabled={scheduleDisabled || health.running || health.checkAllPending}
            onClick={() => health.checkAll()}
          >
            <Activity aria-hidden='true' className={cn('size-3.5', (health.running || health.checkAllPending) && 'animate-pulse')} />
            {t('system.proxy.health.checkAll')}
          </Button>

          <Button
            type='button'
            variant='outline'
            size='sm'
            data-testid='proxy-refresh'
            aria-label={t('system.proxy.aria.refresh')}
            disabled={refreshing}
            onClick={() => {
              void Promise.all([inventory.refresh(), health.refresh()]);
            }}
          >
            <RefreshCw aria-hidden='true' className={cn('size-3.5', refreshing && 'animate-spin')} />
            {t('system.proxy.refresh')}
          </Button>

          {canWrite && (
            <Button type='button' size='sm' data-testid='proxy-create' onClick={onCreate}>
              <Plus aria-hidden='true' className='size-3.5' />
              {t('system.proxy.create')}
            </Button>
          )}
        </div>
      </header>
      {presetBanner}

      {health.scheduleProblem && (
        <p role='alert' data-testid='proxy-health-schedule-alert' className='text-destructive text-xs'>
          {t(`system.proxy.health.scheduleError.${health.scheduleProblem}`)}
        </p>
      )}
      {health.problem && (
        <div role='alert' data-testid='proxy-health-alert' className='text-destructive flex flex-wrap items-center gap-2 text-xs'>
          <span>
            {t(`system.proxy.health.problem.${health.problem}`)}
            {health.rows && health.problem !== 'denied' ? ` ${t('system.proxy.health.staleHint')}` : ''}
          </span>
          {health.problem === 'failed' && (
            <Button
              type='button'
              size='sm'
              variant='outline'
              className='h-6 px-2 text-xs'
              disabled={health.refreshing}
              onClick={() => void health.refresh()}
            >
              {t('common.buttons.retry')}
            </Button>
          )}
        </div>
      )}
      {inventory.problem && (
        <p role='alert' data-testid='exit-ports-alert' className='text-destructive text-xs'>
          {t(`axoEgress.ports.${inventory.problem}`)} {inventory.rows && t('axoEgress.ports.lastInventory')}
        </p>
      )}
      {inventory.loading && <p role='status' className='text-muted-foreground text-xs'>{t('system.proxy.readingPorts')}</p>}

      <EndpointTable
        presets={presets}
        edit={edit}
        remove={remove}
        inventory={inventory}
        health={health}
      />
      {canWrite && draft && <ProxyPresetEditDialog {...draft} inventory={inventory} onClose={onClose} />}
    </>
  );
}

export function ProxyPresetsSettings() {
  const { t } = useTranslation();
  const { user, isOwner, hasSystemScope } = usePermissions();
  const auth = useAuthStore((state) => state.auth);
  if (!auth.accessToken || !auth.user || !user || auth.user.id !== user.id || !hasSystemScope('read_settings')) {
    return <p role='alert'>{t('common.routeGuard.noPermission')}</p>;
  }
  const canWrite = hasSystemScope('write_settings');
  const owner = auth.user.isOwner === true && isOwner;
  return <PresetManager key={`${user.id}/${owner}/${canWrite}`} owner={owner} canWrite={canWrite} />;
}

function PresetManager({ owner, canWrite }: { owner: boolean; canWrite: boolean }) {
  const { t } = useTranslation();
  const query = useProxyPresetSummaries();
  const deletion = useDeleteProxyPreset();
  const [draft, setDraft] = useState<Draft | null>(null);
  const [deleting, setDeleting] = useState<ProxyPresetSummary | null>(null);
  const presets = query.isSuccess ? query.data : undefined;
  const edit = canWrite ? setDraft : undefined;
  const remove = canWrite ? setDeleting : undefined;
  const presetBanner = (
    <>
      {query.isPending && <p role='status' className='text-muted-foreground text-xs'>{t('common.loading')}</p>}
      {query.isError && (
        <div role='alert' className='flex flex-wrap items-center gap-2 text-sm'>
          {t('system.proxy.readFailed')}
          <Button type='button' size='sm' variant='outline' disabled={query.isFetching} onClick={() => void query.refetch()}>
            {t('common.buttons.retry')}
          </Button>
        </div>
      )}
    </>
  );

  return (
    <section aria-labelledby='proxy-presets-title' className='min-w-0 space-y-3'>
      {owner ? (
        <OwnerEndpoints
          presets={presets}
          presetsUpdatedAt={query.dataUpdatedAt}
          edit={edit}
          remove={remove}
          canWrite={canWrite}
          onCreate={() => setDraft({})}
          presetBanner={presetBanner}
          draft={draft}
          onClose={() => setDraft(null)}
        />
      ) : (
        <>
          <header className='flex flex-wrap items-center justify-between gap-2'>
            <h2 id='proxy-presets-title' className='text-xl font-semibold'>{t('system.proxy.title')}</h2>
            {canWrite && (
              <Button type='button' size='sm' data-testid='proxy-create' onClick={() => setDraft({})}>
                <Plus aria-hidden='true' className='size-3.5' />
                {t('system.proxy.create')}
              </Button>
            )}
          </header>
          {presetBanner}
          <EndpointTable presets={presets} edit={edit} remove={remove} />
        </>
      )}
      {!owner && canWrite && draft && <ProxyPresetEditDialog {...draft} onClose={() => setDraft(null)} />}
      {canWrite && deleting && (
        <ConfirmDialog
          open
          destructive
          isLoading={deletion.isPending}
          onOpenChange={(open) => {
            if (!open && !deletion.isPending) setDeleting(null);
          }}
          title={t('system.proxy.deleteTitle')}
          desc={t('system.proxy.deleteHint', {
            name: presetName(deleting.name) || inspectPresetAddress(deleting.url)?.label || t('system.proxy.unnamed'),
          })}
          cancelBtnText={t('common.buttons.cancel')}
          confirmText={t('common.buttons.delete')}
          handleConfirm={() => deletion.mutate(deleting.url, { onSuccess: () => setDeleting(null) })}
        />
      )}
    </section>
  );
}
