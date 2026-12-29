import { useMemo, useState } from 'react';
import { IconCopy, IconRefresh, IconSearch } from '@tabler/icons-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { GraphQLRequestError } from '@/gql/graphql';
import { copyTextToClipboard } from '@/lib/clipboard';
import { useDebounce } from '@/hooks/use-debounce';
import { usePermissions } from '@/hooks/usePermissions';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import {
  useChannelModelAssociationCheck,
  type AssociationChannel,
  type ChannelModelAssociationSnapshot,
} from '../data/model-associations';

interface ReportProps {
  snapshot?: ChannelModelAssociationSnapshot;
  loading: boolean;
  refreshing: boolean;
  error: Error | null;
  canRead: boolean;
  canReadSettings: boolean;
  search: string;
  onSearchChange: (value: string) => void;
  onRefresh: () => void;
}

export function ChannelModelAssociationReport({ snapshot, loading, refreshing, error, canRead, canReadSettings, search, onSearchChange, onRefresh }: ReportProps) {
  const { t } = useTranslation();
  const debouncedSearch = useDebounce(search, 200);
  const results = useMemo(() => {
    const query = debouncedSearch.trim().toLocaleLowerCase();
    return (snapshot?.queryUnassociatedChannels ?? []).map(({ channel, models }) => {
      const entries = new Map(channel.allModelEntries.map((entry) => [entry.requestModel, entry]));
      const channelMatches = channel.name.toLocaleLowerCase().includes(query);
      return {
        channel,
        total: models.length,
        models: models.filter((id) => channelMatches || id.toLocaleLowerCase().includes(query) ||
          entries.get(id)?.actualModel.toLocaleLowerCase().includes(query))
          .sort((a, b) => a.localeCompare(b))
          .map((id) => ({ id, entry: entries.get(id) })),
      };
    }).filter(({ models }) => models.length > 0).sort((a, b) => a.channel.name.localeCompare(b.channel.name));
  }, [snapshot, debouncedSearch]);
  const configured = useMemo(() => new Set(snapshot?.models.edges.map(({ node }) => node.modelID)), [snapshot]);
  const settings = snapshot?.systemModelSettings;
  const totalModels = snapshot?.queryUnassociatedChannels.reduce((count, row) => count + row.models.length, 0) ?? 0;
  const visibleModels = results.reduce((count, row) => count + row.models.length, 0);
  const forbidden = !canRead || (error instanceof GraphQLRequestError && error.status === 403);

  const impact = (channel: AssociationChannel, model: string) => {
    if (channel.status !== 'enabled') return 'channelDisabled';
    if (configured.has(model)) return 'configured';
    if (channel.settings?.axoExcludedRoutingGroups?.includes(model)) return 'excluded';
    if (!settings) return 'unknown';
    return settings.fallbackToChannelsOnModelNotFound ? 'fallbackOn' : 'fallbackOff';
  };
  const copyModel = async (model: string) => {
    try {
      await copyTextToClipboard(model);
      toast.success(t('channels.associationCheck.copied'));
    } catch {
      toast.error(t('channels.associationCheck.copyFailed'));
    }
  };

  return (
    <div className='min-w-0 space-y-4' data-testid='channel-model-association-report' aria-busy={refreshing}>
      <div className='rounded-md border bg-muted/40 p-3 text-sm space-y-2'>
        <p>{t('channels.associationCheck.notHealth')}</p>
        <details>
          <summary className='cursor-pointer font-medium'>{t('channels.associationCheck.scopeTitle')}</summary>
          <div className='mt-2 space-y-2 text-muted-foreground'>
            <p>{t('channels.associationCheck.scope')}</p>
            <p>{t('channels.associationCheck.hiddenScope')}</p>
            <p>{t('channels.associationCheck.limitations')}</p>
            <p>{t('channels.associationCheck.resolveHelp')}</p>
          </div>
        </details>
      </div>
      <div className='flex flex-wrap items-center gap-2'>
        <Button variant='outline' size='sm' onClick={onRefresh} disabled={!canRead || refreshing}>
          <IconRefresh className={refreshing ? 'animate-spin' : ''} aria-hidden />
          {t('common.refresh')}
        </Button>
        {canRead && <Button asChild variant='outline' size='sm'><a href='/models' target='_blank' rel='noopener noreferrer'>{t('channels.associationCheck.openModels')}</a></Button>}
        {refreshing && <span role='status' className='text-sm text-muted-foreground'>{t('channels.associationCheck.loading')}</span>}
      </div>
      {forbidden ? (
        <p role='alert' className='rounded-md border p-4 text-sm'>{t('channels.associationCheck.permission')}</p>
      ) : error ? (
        <div role='alert' className='rounded-md border border-destructive/40 p-4 text-sm space-y-2'>
          <p>{t('channels.associationCheck.error')}</p>
          <p className='break-words text-muted-foreground'>{error.message}</p>
        </div>
      ) : loading || !snapshot ? (
        <p role='status' className='py-8 text-center text-sm text-muted-foreground'>{t('channels.associationCheck.loading')}</p>
      ) : (
        <>
          <section className='space-y-2 text-sm' aria-label={t('channels.associationCheck.policyTitle')}>
            <p className='font-medium'>{t('channels.associationCheck.policyTitle')}</p>
            {settings ? <>
              <p>{t(`channels.associationCheck.policy.${settings.fallbackToChannelsOnModelNotFound ? 'fallbackOn' : 'fallbackOff'}`)}</p>
              <p className='text-muted-foreground'>{t(`channels.associationCheck.policy.${settings.queryAllChannelModels ? 'listAll' : 'listConfigured'}`)}</p>
              {settings.modelBlacklistRegex && <p className='break-words text-muted-foreground'>{t('channels.associationCheck.policy.blacklist', { pattern: settings.modelBlacklistRegex })}</p>}
              {settings.hideUnroutableModelsInList && <p className='text-muted-foreground'>{t('channels.associationCheck.policy.hideUnroutable')}</p>}
            </> : <p className='text-muted-foreground'>{t(canReadSettings ? 'channels.associationCheck.policy.unavailable' : 'channels.associationCheck.policy.permission')}</p>}
          </section>
          <p role='status' className='text-sm font-medium'>
            {t('channels.associationCheck.summary', { channelCount: snapshot.queryUnassociatedChannels.length, modelCount: totalModels })}
          </p>
          {totalModels === 0 ? (
            <p className='rounded-md border p-4 text-sm'>{t('channels.associationCheck.empty')}</p>
          ) : <>
            <div className='relative min-w-0'>
              <IconSearch className='absolute left-3 top-2.5 h-4 w-4 text-muted-foreground' aria-hidden />
              <Input value={search} onChange={(event) => onSearchChange(event.target.value)} className='pl-9'
                aria-label={t('channels.associationCheck.search')} placeholder={t('channels.associationCheck.search')} />
            </div>
            <p className='text-sm text-muted-foreground' role='status'>
              {t('channels.associationCheck.filtered', { channelCount: results.length, modelCount: visibleModels })}
            </p>
            {results.length === 0 ? <p className='py-4 text-sm'>{t('channels.associationCheck.noResults')}</p> : (
              <div className='space-y-3'>
                {results.map(({ channel, models, total }) => (
                  <details key={channel.id} open className='min-w-0 rounded-lg border' data-testid='association-channel'>
                    <summary className='cursor-pointer p-3 text-sm'>
                      <span className='font-medium break-words [overflow-wrap:anywhere]'>{channel.name}</span>
                      <span className='ml-2 inline-flex flex-wrap gap-1 align-middle'>
                        <Badge variant='outline'>{t(`channels.status.${channel.status}`)}</Badge>
                        <Badge variant='secondary'>{t('channels.associationCheck.channelCount', { shown: models.length, total })}</Badge>
                      </span>
                    </summary>
                    <div className='space-y-2 px-3 pb-3'>
                      <div className='flex flex-wrap gap-1'>
                        {channel.settings?.hideOriginalModels && <Badge variant='outline'>{t('channels.dialogs.settings.modelMapping.hideOriginalModels.label')}</Badge>}
                        {channel.settings?.hideMappedModels && <Badge variant='outline'>{t('channels.dialogs.settings.modelMapping.hideMappedModels.label')}</Badge>}
                        {channel.settings?.lowercaseModelId && <Badge variant='outline'>{t('channels.dialogs.settings.lowercaseModelId.label')}</Badge>}
                      </div>
                      <ul className='max-h-80 min-w-0 space-y-2 overflow-y-auto' aria-label={channel.name}>
                        {models.map(({ id, entry }) => (
                          <li key={id} className='min-w-0 rounded-md bg-muted/50 p-3 text-sm'>
                            <div className='flex min-w-0 items-start justify-between gap-2'>
                              <code className='min-w-0 whitespace-pre-wrap break-words [overflow-wrap:anywhere]'>{id}</code>
                              <Button variant='ghost' size='icon-sm' onClick={() => void copyModel(id)}
                                aria-label={t('channels.associationCheck.copy', { model: id })} title={t('channels.associationCheck.copy', { model: id })}>
                                <IconCopy aria-hidden />
                              </Button>
                            </div>
                            <p className='mt-1 break-words text-xs text-muted-foreground [overflow-wrap:anywhere]'>
                              {t(`channels.associationCheck.source.${entry?.source ?? 'unknown'}`, { defaultValue: entry?.source ?? t('channels.associationCheck.source.unknown') })}
                              {entry && <> · {t('channels.associationCheck.actualModel')} <code>{entry.actualModel}</code></>}
                            </p>
                            <p className='mt-2 text-xs'>{t(`channels.associationCheck.impact.${impact(channel, id)}`)}</p>
                          </li>
                        ))}
                      </ul>
                    </div>
                  </details>
                ))}
              </div>
            )}
          </>}
        </>
      )}
    </div>
  );
}

export function ChannelModelAssociationDialog({ onOpenChange }: { onOpenChange: (open: boolean) => void }) {
  const { t } = useTranslation();
  const { hasSystemScope } = usePermissions();
  const [search, setSearch] = useState('');
  const query = useChannelModelAssociationCheck(true);

  return (
    <Dialog open onOpenChange={onOpenChange}>
      <DialogContent className='min-w-0 overflow-x-hidden sm:max-w-3xl' data-testid='channel-model-association-dialog'>
        <DialogHeader className='pr-6'>
          <DialogTitle>{t('channels.associationCheck.title')}</DialogTitle>
          <DialogDescription>{t('channels.associationCheck.description')}</DialogDescription>
        </DialogHeader>
        <ChannelModelAssociationReport snapshot={query.data} loading={query.isPending} refreshing={query.isFetching} error={query.error}
          canRead={hasSystemScope('read_channels')} canReadSettings={hasSystemScope('read_settings')} search={search} onSearchChange={setSearch}
          onRefresh={() => void query.refetch()} />
      </DialogContent>
    </Dialog>
  );
}
