import { useState } from 'react';
import { IconWorldShare } from '@tabler/icons-react';
import { Link } from '@tanstack/react-router';
import { Activity, CheckCircle2, Fingerprint, Info, KeyRound, RefreshCw, Shield, type LucideIcon } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { Main } from '@/components/layout/main';
import { usePermissions } from '@/hooks/usePermissions';
import { ChannelEditor } from './components/channel-editor';
import { ChannelList } from './components/channel-list';
import { ClientProfiles } from './components/client-profiles';
import { EgressDiagnostics } from './components/diagnostics';
import { ErrorNotice, egressControlsClassName, EgressHint } from './components/shared';
import { TransportProfiles } from './components/transport-profiles';
import { useClientProfiles, useEgressState, useEgressStatus, type EgressChannel } from './data/egress';

const panelClass = 'min-w-0 data-[state=inactive]:hidden';

export default function EgressPage() {
  const { t } = useTranslation();
  const { hasSystemScope } = usePermissions();
  const state = useEgressState();
  const status = useEgressStatus();
  const [editing, setEditing] = useState<EgressChannel | null>(null);
  const [activeTab, setTab] = useState('matrix');
  const clients = useClientProfiles(activeTab === 'clients' && !!state.data);
  const refreshing = state.isFetching || status.isFetching || clients.isFetching;
  const accounts = state.data?.accounts ?? [];
  const channels = state.data?.channels ?? [];
  const problemCount = status.data?.checks.filter((check) => check.severity !== 'ok').length ?? 0;
  const calm = !status.error && !!status.data?.checks.length && problemCount === 0;
  const tabs: { id: string; icon: LucideIcon; label: string; count?: number }[] = [
    { id: 'matrix', icon: KeyRound, label: t('axoEgress.tabs.matrix'), count: state.data?.channels.length },
    { id: 'profiles', icon: Fingerprint, label: t('axoEgress.tabs.profiles'), count: state.data?.profiles.length },
    { id: 'clients', icon: Shield, label: t('axoEgress.tabs.clients') },
    { id: 'diagnostics', icon: Activity, label: t('axoEgress.tabs.diagnostics') },
  ];

  return (
    <Main className={`min-w-0 space-y-4 ${egressControlsClassName}`}>
      <header className='flex flex-wrap items-center justify-between gap-3'>
        <div className='flex min-w-0 flex-wrap items-center gap-2'>
          <h1 className='flex items-center gap-2 text-2xl font-semibold'>
            <IconWorldShare className='size-5' aria-hidden='true' />
            {t('axoEgress.title')}
          </h1>
          <EgressHint content={`${t('axoEgress.subtitle')} ${t('axoEgress.bindingsHint')}`}>
            <Info className='text-muted-foreground size-4' aria-label={t('axoEgress.subtitle')} />
          </EgressHint>
          {calm && (
            <span className='inline-flex items-center gap-1 rounded-full border border-emerald-500/25 bg-emerald-500/10 px-2.5 py-0.5 text-sm font-medium text-emerald-700 dark:text-emerald-400'>
              <CheckCircle2 className='size-3.5' />
              {t('axoEgress.status.ok')}
            </span>
          )}
        </div>
        <div className='flex flex-wrap items-center gap-2'>
          {hasSystemScope('read_settings') && (
            <Button asChild variant='outline' size='sm'>
              <Link to='/proxy-presets'>{t('axoEgress.proxySettingsLink')}</Link>
            </Button>
          )}
          <Button
            variant='outline'
            size='sm'
            disabled={refreshing}
            onClick={() => {
              void state.refetch();
              void status.refetch();
              if (clients.isEnabled) void clients.refetch();
            }}
          >
            <RefreshCw className={refreshing ? 'animate-spin' : ''} />
            {t('axoEgress.refresh')}
          </Button>
        </div>
      </header>
      {state.isLoading && (
        <p role='status' className='text-muted-foreground text-sm'>
          {t('axoEgress.loading')}
        </p>
      )}
      {state.error && (
        <ErrorNotice
          error={state.error}
          onRetry={() => {
            void state.refetch();
          }}
        />
      )}
      {status.error && (
        <ErrorNotice
          error={status.error}
          onRetry={() => {
            void status.refetch();
          }}
        />
      )}
      {status.data && problemCount > 0 && (
        <div
          role='alert'
          className='border-destructive/25 bg-destructive/5 flex flex-wrap items-center justify-between gap-2 rounded-xl border px-4 py-3 text-sm'
        >
          <p>{t('axoEgress.status.problem', { count: problemCount })}</p>
          <Button size='sm' variant='outline' onClick={() => setTab('diagnostics')}>
            {t('axoEgress.status.title')}
          </Button>
        </div>
      )}
      <Tabs value={activeTab} onValueChange={setTab} className='min-w-0 gap-4'>
        <TabsList aria-label={t('axoEgress.title')} className='bg-muted/60 h-auto max-w-full flex-wrap justify-start gap-1 rounded-xl border p-1'>
          {tabs.map(({ id, label, count, icon: Icon }) => (
            <TabsTrigger key={id} value={id} className='h-auto flex-none cursor-default gap-1.5 rounded-lg px-2.5 py-1.5 text-sm sm:px-3 sm:py-2 sm:text-base'>
              <Icon className='size-3.5' aria-hidden='true' />
              <span>{label}</span>
              {count !== undefined && <span className='bg-foreground/5 rounded-full px-1.5 text-sm tabular-nums'>{count}</span>}
            </TabsTrigger>
          ))}
        </TabsList>
        <TabsContent value='matrix' forceMount className={`${panelClass} space-y-4`}>
          {state.data && <>
            <div className='flex flex-wrap items-center justify-between gap-3'>
              <h2 className='text-2xl font-semibold'>{t('axoEgress.tabs.matrix')}</h2>
              <Button asChild variant='outline' size='sm'>
                <Link to='/channels'>{t('axoEgress.manageChannels')}</Link>
              </Button>
            </div>
            {channels.length === 0 && (
              <p className='text-muted-foreground rounded-xl border border-dashed p-6 text-sm'>{t('axoEgress.matrix.empty')}</p>
            )}
            <ChannelList channels={channels} accounts={accounts} profiles={state.data.profiles} transports={status.error ? undefined : status.data?.transports} onConfigure={setEditing} />
          </>}
        </TabsContent>
        <TabsContent value='profiles' forceMount className={panelClass}>
          {state.data && <TransportProfiles profiles={state.data.profiles} localCLI={state.data.local_cli} />}
        </TabsContent>
        <TabsContent value='clients' forceMount className={panelClass}>
          {state.data && <ClientProfiles query={clients} channels={channels} onConfigure={setEditing} />}
        </TabsContent>
        <TabsContent value='diagnostics' forceMount className={panelClass}>
          {state.data && status.data && <EgressDiagnostics status={status.data} />}
        </TabsContent>
      </Tabs>
      {editing && state.data && (
        <ChannelEditor
          key={editing.id}
          channel={editing}
          accounts={accounts}
          profiles={state.data.profiles}
          onClose={() => setEditing(null)}
        />
      )}
    </Main>
  );
}
