import { lazy, Suspense, useState, useEffect, useCallback, useMemo, useRef } from 'react';
import {
  ColumnFiltersState,
  ColumnOrderState,
  RowData,
  SortingState,
  VisibilityState,
  Updater,
  flexRender,
  getCoreRowModel,
  getFacetedRowModel,
  getFacetedUniqueValues,
  getFilteredRowModel,
  getSortedRowModel,
  useReactTable,
} from '@tanstack/react-table';
import { motion, AnimatePresence } from 'framer-motion';
import { useTranslation } from 'react-i18next';
import type { DateTimeRangeValue } from '@/utils/date-range';
import type { AutoRefreshInterval } from '@/hooks/use-auto-refresh-interval';
import { useAnimatedList } from '@/hooks/useAnimatedList';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import { TableSkeleton } from '@/components/ui/table-skeleton';
import { ServerSidePagination } from '@/components/server-side-pagination';
import type { EgressChannel } from '@/features/axo-egress/data/egress';
import { Request, RequestConnection } from '../data/schema';
import { updateRequestSourceFilter } from '../utils/request-source-filter';
import { DataTableToolbar } from './data-table-toolbar';
const LazyRequestBodyDrawer = lazy(() =>
  import('./request-body-drawer').then((module) => ({ default: module.RequestBodyDrawer }))
);
import { useRequestsColumns } from './requests-columns';
import { readColumnOrder, writeColumnOrder, reconcileColumnOrder, isReorderableColumn } from '@/lib/column-order';

const COLUMN_ORDER_STORAGE_KEY = 'requests-table-column-order';
const COLUMN_ORDER_STORAGE_VERSION = 1;

const MotionTableRow = motion.create(TableRow);

declare module '@tanstack/react-table' {
  // eslint-disable-next-line @typescript-eslint/no-unused-vars
  interface ColumnMeta<TData extends RowData, TValue> {
    className: string;
  }
}

interface RequestsTableProps {
  columnVisibility: VisibilityState;
  onColumnVisibilityChange: (updater: Updater<VisibilityState>) => void;
  egressChannels?: ReadonlyMap<number, EgressChannel>;
  waitingRequests?: Record<string, string>;
  olderLiveRequests?: Request[];
  data: Request[];
  loading?: boolean;
  loadFailed?: boolean;
  pageInfo?: RequestConnection['pageInfo'];
  pageSize: number;
  totalCount?: number;
  statusFilter: string[];
  sourceFilter: string[];
  channelFilter: string[];
  apiKeyFilter: string[];
  modelIDFilter: string;
  dateRange?: DateTimeRangeValue;
  queryWhere?: Record<string, any>;
  onNextPage: () => void;
  onPreviousPage: () => void;
  onPageSizeChange: (pageSize: number) => void;
  onFiltersChange: (filters: RequestTableFilters) => void;
  onDateRangeChange: (range: DateTimeRangeValue | undefined) => void;
  onResetFilters: () => void;
  onViewDetail: (requestId: string) => void;
  onRefresh: () => void;
  showRefresh: boolean;
  autoRefreshInterval?: AutoRefreshInterval;
  autoRefreshResumeKey?: number;
  onAutoRefreshIntervalChange?: (interval: AutoRefreshInterval) => void;
}

export interface RequestTableFilters {
  statusFilter: string[];
  sourceFilter: string[];
  channelFilter: string[];
  apiKeyFilter: string[];
  modelIDFilter: string;
}

function getFilterArrayValue(filters: ColumnFiltersState, id: string) {
  const value = filters.find((filter) => filter.id === id)?.value;
  return Array.isArray(value) ? value.filter((item): item is string => typeof item === 'string') : [];
}

function getFilterStringValue(filters: ColumnFiltersState, id: string) {
  const value = filters.find((filter) => filter.id === id)?.value;
  return typeof value === 'string' ? value : '';
}

export function RequestsTable({
  columnVisibility,
  onColumnVisibilityChange,
  egressChannels,
  waitingRequests,
  olderLiveRequests,
  data,
  loading,
  loadFailed,
  pageInfo,
  totalCount,
  pageSize,
  statusFilter,
  sourceFilter,
  channelFilter,
  apiKeyFilter,
  modelIDFilter,
  dateRange,
  queryWhere,
  onNextPage,
  onPreviousPage,
  onPageSizeChange,
  onFiltersChange,
  onDateRangeChange,
  onResetFilters,
  onViewDetail,
  onRefresh,
  showRefresh,
  autoRefreshInterval = null,
  autoRefreshResumeKey = 0,
  onAutoRefreshIntervalChange,
}: RequestsTableProps) {
  const { t } = useTranslation();

  const [drawerOpen, setDrawerOpen] = useState(false);
  const [drawer, setDrawer] = useState<{
    session: number;
    requestId: string;
    requests: Request[];
    pageInfo?: RequestConnection['pageInfo'];
    queryWhere?: RequestsTableProps['queryWhere'];
  } | null>(null);

  const animationResetKey = useMemo(
    () => JSON.stringify({ queryWhere: queryWhere ?? null, autoRefreshResumeKey }),
    [queryWhere, autoRefreshResumeKey]
  );
  const pageRows = useAnimatedList(data, showRefresh && autoRefreshInterval !== null, pageSize, animationResetKey);
  // Pin after the animation queue so an arriving row cannot trim a long turn.
  const displayedData = useMemo(() => {
    if (!showRefresh) return pageRows;
    const live = pageRows.filter((row) => row.status === 'processing');
    if (olderLiveRequests?.length) {
      const visible = new Set(pageRows.map((row) => row.id));
      for (const row of olderLiveRequests) {
        if (!visible.has(row.id)) live.push(row);
      }
    }
    if (live.every((row, index) => pageRows[index] === row)) return pageRows;
    return live.concat(pageRows.filter((row) => row.status !== 'processing'));
  }, [showRefresh, pageRows, olderLiveRequests]);

  const handleBodyClick = useCallback(
    (requestId: string) => {
      // Freeze the visible rows before the lazy drawer loads or the next insertion animates.
      // A page change can leave the previous rows visible for one render. Don't borrow unrelated cursors.
      const samePage = pageRows === data || pageRows.some((row) => row.id === data[data.length - 1]?.id);
      setDrawer((previous) => ({
        session: (previous?.session ?? 0) + 1,
        requestId,
        requests: pageRows.some((row) => row.id === requestId) ? pageRows : displayedData,
        pageInfo: samePage ? pageInfo : undefined,
        queryWhere,
      }));
      setDrawerOpen(true);
    },
    [displayedData, pageRows, data, pageInfo, queryWhere]
  );
  const requestsColumns = useRequestsColumns({ onBodyClick: handleBodyClick, onViewDetail, egressChannels, waitingRequests });
  const columnIdsKey = useMemo(
    () => requestsColumns.map((column) => column.id ?? ('accessorKey' in column ? String(column.accessorKey) : '')).join(','),
    [requestsColumns]
  );
  const [sorting, setSorting] = useState<SortingState>([]);
  const [rowSelection, setRowSelection] = useState({});

  const [columnOrder, setColumnOrder] = useState<ColumnOrderState>([]);
  const columnOrderRef = useRef<ColumnOrderState>([]);

  // Hydrate column order from localStorage and reconcile when authorized columns change
  useEffect(() => {
    const allIds = table.getAllLeafColumns().map((c) => c.id);
    const reorderable = allIds.filter((id) => {
      const col = table.getColumn(id);
      return col ? isReorderableColumn(col) : false;
    });
    const stored = readColumnOrder(COLUMN_ORDER_STORAGE_KEY, COLUMN_ORDER_STORAGE_VERSION);
    setColumnOrder(
      reconcileColumnOrder({
        allColumnIds: allIds,
        reorderableColumnIds: reorderable,
        storedOrder: stored,
        pinnedLast: ['details'],
      }),
    );
  }, [columnIdsKey]);

  useEffect(() => {
    columnOrderRef.current = columnOrder;
  }, [columnOrder]);

  const handleColumnOrderChange = useCallback((updater: Updater<ColumnOrderState>) => {
    const next = typeof updater === 'function' ? updater(columnOrderRef.current) : updater;
    setColumnOrder(next);
    writeColumnOrder(COLUMN_ORDER_STORAGE_KEY, COLUMN_ORDER_STORAGE_VERSION, next);
  }, []);

  const columnFilters = useMemo<ColumnFiltersState>(() => {
    const filters: ColumnFiltersState = [];
    if (statusFilter.length > 0) {
      filters.push({ id: 'status', value: statusFilter });
    }
    if (sourceFilter.length > 0) {
      filters.push({ id: 'source', value: sourceFilter });
    }
    if (channelFilter.length > 0) {
      filters.push({ id: 'channel', value: channelFilter });
    }
    if (apiKeyFilter.length > 0) {
      filters.push({ id: 'caller', value: apiKeyFilter });
    }
    if (modelIDFilter) {
      filters.push({ id: 'modelID', value: modelIDFilter });
    }
    return filters;
  }, [statusFilter, sourceFilter, channelFilter, apiKeyFilter, modelIDFilter]);

  const handleColumnFiltersChange = useCallback(
    (updater: any) => {
      const newFilters = typeof updater === 'function' ? updater(columnFilters) : updater;

      onFiltersChange({
        statusFilter: getFilterArrayValue(newFilters, 'status'),
        sourceFilter: updateRequestSourceFilter(
          getFilterArrayValue(columnFilters, 'source'),
          getFilterArrayValue(newFilters, 'source')
        ),
        channelFilter: getFilterArrayValue(newFilters, 'channel'),
        apiKeyFilter: getFilterArrayValue(newFilters, 'caller'),
        modelIDFilter: getFilterStringValue(newFilters, 'modelID'),
      });
    },
    [columnFilters, onFiltersChange]
  );

  const table = useReactTable({
    data: displayedData,
    getRowId: (row) => row.id,
    columns: requestsColumns,
    state: {
      sorting,
      columnVisibility,
      columnOrder,
      rowSelection,
      columnFilters,
    },
    enableRowSelection: true,
    onRowSelectionChange: setRowSelection,
    onSortingChange: setSorting,
    onColumnFiltersChange: handleColumnFiltersChange,
    onColumnVisibilityChange,
    onColumnOrderChange: handleColumnOrderChange,
    getCoreRowModel: getCoreRowModel(),
    getFilteredRowModel: getFilteredRowModel(),
    getSortedRowModel: getSortedRowModel(),
    getFacetedRowModel: getFacetedRowModel(),
    getFacetedUniqueValues: getFacetedUniqueValues(),
    // Disable client-side pagination since we're using server-side
    manualPagination: true,
    manualFiltering: true, // Enable manual filtering for server-side filtering
  });

  return (
    <div className='flex flex-1 flex-col overflow-hidden'>
      <DataTableToolbar
        table={table}
        dateRange={dateRange}
        onDateRangeChange={onDateRangeChange}
        onResetFilters={onResetFilters}
        onRefresh={onRefresh}
        showRefresh={showRefresh}
        autoRefreshInterval={autoRefreshInterval}
        onAutoRefreshIntervalChange={onAutoRefreshIntervalChange}
        enableColumnOrdering
        getColumnLabel={(id) => t(`requests.columns.${id}`, { defaultValue: id })}
      />
      <div className='shadow-soft relative mt-2 flex-1 overflow-auto rounded-2xl border border-[var(--table-border)] sm:mt-4'>
        <div className='min-w-max'>
          <Table data-testid='requests-table' className='border-separate border-spacing-0 rounded-2xl bg-[var(--table-background)]'>
            <TableHeader className='sticky top-0 z-20 bg-[var(--table-header)] shadow-sm'>
              {table.getHeaderGroups().map((headerGroup) => (
                <TableRow key={headerGroup.id} className='group/row border-0'>
                  {headerGroup.headers.map((header) => {
                    return (
                      <TableHead
                        key={header.id}
                        colSpan={header.colSpan}
                        className={`${header.column.columnDef.meta?.className ?? ''} text-muted-foreground border-0 text-xs font-semibold tracking-wider uppercase`}
                      >
                        {header.isPlaceholder ? null : flexRender(header.column.columnDef.header, header.getContext())}
                      </TableHead>
                    );
                  })}
                </TableRow>
              ))}
            </TableHeader>
            <TableBody className='space-y-1 !bg-[var(--table-background)] p-2'>
              {loading ? (
                <TableSkeleton rows={pageSize} columns={table.getVisibleLeafColumns().length} />
              ) : table.getRowModel().rows?.length ? (
                <AnimatePresence initial={false} mode='popLayout'>
                  {table.getRowModel().rows.map((row) => (
                    <MotionTableRow
                      key={row.id}
                      data-state={row.getIsSelected() && 'selected'}
                      initial={{ opacity: 0, y: -20, height: 0 }}
                      animate={{ opacity: 1, y: 0, height: 'auto' }}
                      exit={{ opacity: 0, height: 0 }}
                      transition={{
                        type: 'spring',
                        stiffness: 500,
                        damping: 30,
                        mass: 1,
                        opacity: { duration: 0.2 },
                      }}
                      layout
                      className='group/row hover:bg-muted/50 data-[state=selected]:bg-muted'
                    >
                      {row.getVisibleCells().map((cell) => (
                        <TableCell
                          key={cell.id}
                          className={`${cell.column.columnDef.meta?.className ?? ''} border-b border-[var(--table-border)] py-3 group-last/row:border-0`}
                        >
                          {flexRender(cell.column.columnDef.cell, cell.getContext())}
                        </TableCell>
                      ))}
                    </MotionTableRow>
                  ))}
                </AnimatePresence>
              ) : (
                <TableRow className='!bg-[var(--table-background)]'>
                  <TableCell colSpan={requestsColumns.length} className='h-24 !bg-[var(--table-background)] text-center'>
                    {t(loadFailed ? 'common.errors.loadFailed' : 'common.noData')}
                  </TableCell>
                </TableRow>
              )}
            </TableBody>
          </Table>
        </div>
      </div>
      <div className='mt-2 flex-shrink-0 sm:mt-4'>
        <ServerSidePagination
          pageInfo={pageInfo}
          pageSize={pageSize}
          dataLength={data.length}
          totalCount={totalCount}
          selectedRows={table.getFilteredSelectedRowModel().rows.length}
          onNextPage={onNextPage}
          onPreviousPage={onPreviousPage}
          onPageSizeChange={onPageSizeChange}
        />
      </div>

      {drawer ? (
        <Suspense fallback={null}>
          <LazyRequestBodyDrawer
            key={drawer.session}
            open={drawerOpen}
            onOpenChange={setDrawerOpen}
            initialRequestId={drawer.requestId}
            initialRequests={drawer.requests}
            pageInfo={drawer.pageInfo}
            queryWhere={drawer.queryWhere}
            onViewDetail={onViewDetail}
          />
        </Suspense>
      ) : null}
    </div>
  );
}
