import { useState, useMemo, useCallback, useEffect, lazy, Suspense } from 'react';
import { useTranslation } from 'react-i18next';
import { useDebounce } from '@/hooks/use-debounce';
import { usePaginationSearch } from '@/hooks/use-pagination-search';
import { usePermissions } from '@/hooks/usePermissions';
import { useChannelMonitorHealth } from '@/features/axo-monitor/data/monitor';
import { useKeepaliveChannelHealth } from './data/keepalive-health';
import { useEgressState } from '@/features/axo-egress/data/egress';
import { ProxyDisplayProvider } from '@/features/system/components/proxy-display-context';
import { Header } from '@/components/layout/header';
import { Main } from '@/components/layout/main';
import { ChannelCellDataContext, createColumns } from './components/channels-columns';
import { AfterFirstOpen } from './components/after-first-open';
import { ChannelsErrorBanner } from './components/channels-error-banner';
import { useSnapshotStatus } from './hooks/use-snapshot-status';
import { ChannelsPrimaryButtons } from './components/channels-primary-buttons';
import { ChannelsTable } from './components/channels-table';
import { ChannelsTypeTabs } from './components/channels-type-tabs';
import { ChannelsCallNameTabs } from './components/channels-call-name-tabs';
import { callNames } from './data/call-names';
import ChannelsProvider, { useChannels } from './context/channels-context';
import { useChannelListSorting } from './utils/channel-list-sorting';
import {
  DEFAULT_CHANNEL_COLUMN_VISIBILITY,
  useQueryChannels,
  useChannelTypes,
  useErrorChannelsCount,
  useChannelProbeData,
  useChannelCallNameSources,
  type ChannelListColumnVisibility,
} from './data/channels';

const ChannelsDialogs = lazy(() => import('./components/channels-dialogs').then((m) => ({ default: m.ChannelsDialogs })));

function ChannelsContent() {
  const { t } = useTranslation();
  const { channelPermissions, isOwner } = usePermissions();
  const { showTypeTabs, showCallNameTabs, resetRowSelection, setSelectedChannels } = useChannels();
  const pagination = usePaginationSearch({
    defaultPageSize: 20,
    pageSizeStorageKey: 'channels-table-page-size',
  });
  const { pageSize, setPageSize, resetCursor } = pagination;
  const { sorting, onSortingChange, secondarySort, queryArgs, staleCursor, setPageCursors, onQueryError } = useChannelListSorting(pagination);
  const [nameFilter, setNameFilter] = useState<string>('');
  const [typeFilter, setTypeFilter] = useState<string[]>([]);
  const [statusFilter, setStatusFilter] = useState<string[]>([]);
  const [tagFilter, setTagFilter] = useState<string>('');
  const [modelFilter, setModelFilter] = useState<string>('');
  const [selectedTypeTab, setSelectedTypeTab] = useState<string>('all');
  const [showErrorOnly, setShowErrorOnly] = useState<boolean>(false);
  const [columnVisibility, setColumnVisibility] = useState<ChannelListColumnVisibility>(() => {
    const stored = localStorage.getItem('channels-table-column-visibility');
    if (stored) {
      try {
        return { ...DEFAULT_CHANNEL_COLUMN_VISIBILITY, ...JSON.parse(stored) };
      } catch {
        return DEFAULT_CHANNEL_COLUMN_VISIBILITY;
      }
    }
    return DEFAULT_CHANNEL_COLUMN_VISIBILITY;
  });

  useEffect(() => {
    if (!showTypeTabs && selectedTypeTab !== 'all') {
      setSelectedTypeTab('all');
      resetCursor();
    }
  }, [showTypeTabs, selectedTypeTab, resetCursor]);

  // Fetch channel types for tabs
  const { data: channelTypeCounts = [] } = useChannelTypes(statusFilter.length > 0 ? statusFilter : ['enabled', 'disabled'], { enabled: showTypeTabs });
  const callNameSources = useChannelCallNameSources(showCallNameTabs);
  const aliases = useMemo(() => showCallNameTabs ? callNames(callNameSources.data ?? [], statusFilter) : [], [showCallNameTabs, callNameSources.data, statusFilter]);

  // Fetch error channels count independently
  const { data: errorCount = 0 } = useErrorChannelsCount();

  // Debounce the name filter to avoid excessive API calls
  const debouncedNameFilter = useDebounce(nameFilter, 300);

  // Get types for the selected tab
  const tabFilteredTypes = useMemo(() => {
    if (selectedTypeTab === 'all') {
      return [];
    }
    // Filter types that start with the selected prefix
    return channelTypeCounts.filter(({ type }) => type.startsWith(selectedTypeTab)).map(({ type }) => type);
  }, [selectedTypeTab, channelTypeCounts]);

  // Build where clause with filters using useMemo
  const whereClause = useMemo(() => {
    const where: Record<string, string | string[] | boolean> = {};
    if (debouncedNameFilter) {
      where.nameContainsFold = debouncedNameFilter;
    }
    // Combine tab filter with manual type filter
    const combinedTypeFilter = [...typeFilter];
    if (tabFilteredTypes.length > 0) {
      // If tab is selected, use tab types
      combinedTypeFilter.push(...tabFilteredTypes);
    }
    if (combinedTypeFilter.length > 0) {
      where.typeIn = Array.from(new Set(combinedTypeFilter)); // Remove duplicates
    }
    if (statusFilter.length > 0) {
      where.statusIn = statusFilter;
    } else {
      // By default, exclude archived channels when no status filter is applied
      where.statusIn = ['enabled', 'disabled'];
    }
    if (showErrorOnly) {
      where.errorMessageNotNil = true;
    }
    return Object.keys(where).length > 0 ? where : undefined;
  }, [debouncedNameFilter, tabFilteredTypes, typeFilter, statusFilter, showErrorOnly]);

  const {
    data,
    error,
    isLoading,
    isPlaceholderData,
    dataUpdatedAt,
  } = useQueryChannels({
    ...queryArgs,
    where: whereClause,
    hasTag: tagFilter || undefined,
    model: modelFilter || undefined,
    columnVisibility,
  });
  const limiterSnapshotStatus = useSnapshotStatus({
    data, dataUpdatedAt, error,
    isPlaceholderData: isPlaceholderData || staleCursor,
  });

  useEffect(() => {
    onQueryError(error);
  }, [error, onQueryError]);

  const channels = useMemo(() => data?.edges.map(({ node }) => node) ?? [], [data?.edges]);
  const showHealth = columnVisibility.health !== false;
  const showProxy = columnVisibility.proxy !== false;
  const channelIDs = useMemo(() => showHealth ? channels.map(({ id }) => id) : [], [showHealth, channels]);
  const { data: probeData } = useChannelProbeData(channelIDs, { enabled: showHealth });
  const { data: monitorHealth } = useChannelMonitorHealth(isOwner && showHealth);
  const { data: keepaliveHealth } = useKeepaliveChannelHealth(showHealth);
  const { data: egress } = useEgressState(isOwner && showProxy);

  // These snapshots decorate cells; changing them must not replace the table's rows or column components.
  const probes = useMemo(() => showHealth && probeData ? new Map(probeData.map(({ channelID, points }) => [channelID, points])) : undefined, [showHealth, probeData]);
  const egressChannels = useMemo(() => isOwner && showProxy && egress ? new Map(egress.channels.map((channel) => [channel.id, channel])) : undefined, [isOwner, showProxy, egress]);
  const cellData = useMemo(() => ({
    probes,
    monitorHealth: showHealth && isOwner ? monitorHealth : undefined,
    keepaliveHealth: showHealth ? keepaliveHealth : undefined,
    egressChannels,
    limiterSnapshotStatus,
  }), [probes, showHealth, isOwner, monitorHealth, keepaliveHealth, egressChannels, limiterSnapshotStatus]);

  // Placeholder rows can stay visible, but their cursors belong to a different request.
  const pageInfo = staleCursor || isPlaceholderData ? undefined : data?.pageInfo;
  const handleNextPage = useCallback(() => {
    if (pageInfo?.hasNextPage && pageInfo.endCursor) {
      setPageCursors(pageInfo.startCursor ?? undefined, pageInfo.endCursor, 'after');
    }
  }, [pageInfo, setPageCursors]);

  const handlePreviousPage = useCallback(() => {
    if (pageInfo?.hasPreviousPage && pageInfo.startCursor) {
      setPageCursors(pageInfo.startCursor, pageInfo.endCursor ?? undefined, 'before');
    }
  }, [pageInfo, setPageCursors]);

  const handlePageSizeChange = useCallback(
    (newPageSize: number) => {
      setPageSize(newPageSize);
    },
    [setPageSize]
  );

  const handleNameFilterChange = useCallback(
    (filter: string) => {
      setNameFilter(filter);
      resetCursor();
    },
    [setNameFilter, resetCursor]
  );

  const handleTypeFilterChange = useCallback(
    (filters: string[]) => {
      setTypeFilter(filters);
      resetCursor();
    },
    [setTypeFilter, resetCursor]
  );

  const handleTabChange = useCallback(
    (tab: string) => {
      setSelectedTypeTab(tab);
      setTypeFilter([]);
      resetCursor();
    },
    [setSelectedTypeTab, setTypeFilter, resetCursor]
  );

  const handleStatusFilterChange = useCallback(
    (filters: string[]) => {
      setStatusFilter(filters);
      resetCursor();
    },
    [setStatusFilter, resetCursor]
  );

  const handleTagFilterChange = useCallback(
    (filter: string) => {
      setTagFilter(filter);
      resetCursor();
    },
    [setTagFilter, resetCursor]
  );

  const handleModelFilterChange = useCallback(
    (filter: string) => {
      resetRowSelection();
      setSelectedChannels([]);
      setModelFilter(filter);
      resetCursor();
    },
    [resetRowSelection, setSelectedChannels, setModelFilter, resetCursor]
  );

  const handleFilterErrorChannels = useCallback(() => {
    setShowErrorOnly(true);
    resetCursor();
  }, [setShowErrorOnly, resetCursor]);

  const handleExitErrorOnlyMode = useCallback(() => {
    setShowErrorOnly(false);
    resetCursor();
  }, [setShowErrorOnly, resetCursor]);

  const columns = useMemo(() => createColumns(t, channelPermissions.canWrite), [t, channelPermissions.canWrite]);

  return (
    <div className='flex flex-1 flex-col overflow-hidden'>
      <ChannelsErrorBanner
        errorCount={errorCount}
        onFilterErrorChannels={handleFilterErrorChannels}
        showErrorOnly={showErrorOnly}
        onExitErrorOnlyMode={handleExitErrorOnlyMode}
      />
      {showTypeTabs && <ChannelsTypeTabs typeCounts={channelTypeCounts} selectedTab={selectedTypeTab} onTabChange={handleTabChange} />}
      <div id='channel-call-name-tabs' hidden={!showCallNameTabs}>
        {showCallNameTabs && <ChannelsCallNameTabs names={aliases} selected={modelFilter} onChange={handleModelFilterChange} />}
        {showCallNameTabs && callNameSources.error && <p role='alert' className='text-destructive mb-2 text-sm'>{t('channels.filters.callNamesFailed')}</p>}
      </div>
      <ChannelCellDataContext.Provider value={cellData}>
      <ProxyDisplayProvider enabled={showProxy}>
      <ChannelsTable
        loading={isLoading}
        data={channels}
        columns={columns}
        pageInfo={pageInfo}
        pageSize={pageSize}
        totalCount={data?.totalCount}
        nameFilter={nameFilter}
        typeFilter={typeFilter}
        statusFilter={statusFilter}
        tagFilter={tagFilter}
        modelFilter={modelFilter}
        selectedTypeTab={selectedTypeTab}
        showErrorOnly={showErrorOnly}
        sorting={sorting}
        onSortingChange={onSortingChange}
        secondarySort={secondarySort}
        onExitErrorOnlyMode={handleExitErrorOnlyMode}
        onNextPage={handleNextPage}
        onPreviousPage={handlePreviousPage}
        onPageSizeChange={handlePageSizeChange}
        onResetCursor={resetCursor}
        onNameFilterChange={handleNameFilterChange}
        onTypeFilterChange={handleTypeFilterChange}
        onStatusFilterChange={handleStatusFilterChange}
        onTagFilterChange={handleTagFilterChange}
        onModelFilterChange={handleModelFilterChange}
        columnVisibility={columnVisibility}
        onColumnVisibilityChange={setColumnVisibility}
        canWrite={channelPermissions.canWrite}
      />
      </ProxyDisplayProvider>
      </ChannelCellDataContext.Provider>
    </div>
  );
}

function DeferredChannelsDialogs() {
  const { open } = useChannels();
  return (
    <AfterFirstOpen open={open !== null}>
      <Suspense fallback={null}><ChannelsDialogs /></Suspense>
    </AfterFirstOpen>
  );
}

export default function ChannelsManagement() {
  const { t } = useTranslation();

  return (
    <ChannelsProvider>
      <Header fixed>
        <div className='flex w-full flex-1 flex-col gap-2 md:flex-row md:items-center md:justify-between md:gap-0'>
          <div className='min-w-0'>
            <h2 className='text-xl font-bold tracking-tight'>{t('channels.title')}</h2>
            <p className='text-sm text-muted-foreground'>{t('channels.description')}</p>
          </div>
          <ChannelsPrimaryButtons />
        </div>
      </Header>

      <Main fixed>
        <ChannelsContent />
      </Main>
      <DeferredChannelsDialogs />
    </ChannelsProvider>
  );
}
