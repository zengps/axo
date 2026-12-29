import { useCallback, useEffect, useMemo, useState } from 'react';
import type { OnChangeFn, SortingState } from '@tanstack/react-table';
import { GraphQLRequestError } from '@/gql/graphql';
import type { UsePaginationSearchResult } from '@/hooks/use-pagination-search';
import type { ChannelOrder, ChannelOrderField } from '../data/channels';

const PRIMARY_KEY = 'channels-table-sorting';
const SECONDARY_KEY = 'channels-table-secondary-sorting';
const NAME_DEFAULT_MIGRATION = 'channels-table-name-default-v1';
const DEFAULT_PRIMARY: SortingState = [{ id: 'name', desc: false }];
const primaryFields: Record<string, ChannelOrderField> = {
  orderingWeight: 'ORDERING_WEIGHT', name: 'NAME', status: 'STATUS', provider: 'TYPE', type: 'TYPE',
  createdAt: 'CREATED_AT', updatedAt: 'UPDATED_AT',
};
const secondaryOrders = {
  NAME_ASC: { field: 'NAME', direction: 'ASC' },
  NAME_DESC: { field: 'NAME', direction: 'DESC' },
  CREATED_AT_ASC: { field: 'CREATED_AT', direction: 'ASC' },
  CREATED_AT_DESC: { field: 'CREATED_AT', direction: 'DESC' },
} as const satisfies Record<string, ChannelOrder>;
type Secondary = keyof typeof secondaryOrders;
const choices = Object.keys(secondaryOrders) as Secondary[];

export interface ChannelSecondarySortControl {
  value: Secondary;
  options: readonly Secondary[];
  onValueChange: (value: string) => void;
}

function readPreference(key: string): unknown {
  try {
    return JSON.parse(localStorage.getItem(key) ?? 'null');
  } catch {
    return null;
  }
}

function savePreference(key: string, value: SortingState | Secondary) {
  try {
    localStorage.setItem(key, JSON.stringify(value));
  } catch {
    // The current tab can still sort if browser storage is unavailable.
  }
}

function normalizePrimary(value: unknown): SortingState {
  const primary = Array.isArray(value) ? value[0] : null;
  return typeof primary?.id === 'string' && Object.hasOwn(primaryFields, primary.id) && typeof primary.desc === 'boolean'
    ? [{ id: primary.id, desc: primary.desc }]
    : DEFAULT_PRIMARY;
}

function isSecondary(value: unknown): value is Secondary {
  return typeof value === 'string' && Object.hasOwn(secondaryOrders, value);
}

type Pagination = Pick<UsePaginationSearchResult, 'paginationArgs' | 'pageSize' | 'startCursor' | 'endCursor' | 'cursorHistory' | 'setCursors' | 'resetCursor'>;

export function useChannelListSorting({ paginationArgs, pageSize, startCursor, endCursor, cursorHistory, setCursors, resetCursor }: Pagination) {
  const [initial] = useState(() => {
    const stored = readPreference(PRIMARY_KEY);
    const saved = normalizePrimary(stored);
    // Migrate the former date default once; later explicit header choices persist.
    const migrated = readPreference(NAME_DEFAULT_MIGRATION) !== true &&
      (stored === null || (saved[0].id === 'createdAt' && saved[0].desc));
    return { sorting: migrated ? DEFAULT_PRIMARY : saved, migrated };
  });
  const [sorting, setSorting] = useState(initial.sorting);
  useEffect(() => {
    savePreference(PRIMARY_KEY, initial.sorting);
    try {
      localStorage.setItem(NAME_DEFAULT_MIGRATION, 'true');
    } catch {
      // Sorting remains usable without browser storage.
    }
  }, [initial]);
  const [preferred, setPreferred] = useState<Secondary>(() => {
    const saved = readPreference(SECONDARY_KEY);
    return isSecondary(saved) ? saved : 'NAME_ASC';
  });
  const primary = sorting[0];
  const field = primaryFields[primary.id];
  const orderBy: ChannelOrder = { field, direction: primary.desc ? 'DESC' : 'ASC' };
  const options = useMemo(() => choices.filter((choice) => secondaryOrders[choice].field !== field), [field]);
  // A collision changes the effective choice, never the saved preference.
  const value = secondaryOrders[preferred].field !== field ? preferred : field === 'NAME' ? 'CREATED_AT_DESC' : 'NAME_ASC';

  // resetCursor navigates asynchronously. After an order change only trust the URL again
  // once a cursor issued by the new order lands there (even a prior Next may still be in flight).
  const [cursorFence, setCursorFence] = useState<{ resumeAfter?: string } | null>(() => initial.migrated ? {} : null);
  const hasRouteCursors = Boolean(startCursor || endCursor || cursorHistory.length);
  const resumed = !!cursorFence?.resumeAfter && cursorFence.resumeAfter === paginationArgs.after;
  const staleCursor = cursorFence !== null && hasRouteCursors && !resumed;
  useEffect(() => {
    if (staleCursor) resetCursor();
    else if (resumed) setCursorFence(null);
  }, [staleCursor, resumed, resetCursor]);

  const onQueryError = useCallback((error: unknown) => {
    if (!staleCursor && (paginationArgs.after || paginationArgs.before) &&
      error instanceof GraphQLRequestError && error.extensions?.code === 'STALE_CHANNEL_NAME_CURSOR') {
      // Fence the rejected cursor immediately; the URL reset may land a render later.
      setCursorFence({});
    }
  }, [staleCursor, paginationArgs.after, paginationArgs.before]);

  const onSortingChange: OnChangeFn<SortingState> = useCallback((update) => {
    const next = normalizePrimary(typeof update === 'function' ? update(sorting) : update);
    if (next[0].id === sorting[0].id && next[0].desc === sorting[0].desc) return;
    setCursorFence({});
    setSorting(next);
    savePreference(PRIMARY_KEY, next);
  }, [sorting]);

  const onValueChange = useCallback((choice: string) => {
    if (!isSecondary(choice) || !options.includes(choice) || choice === preferred) return;
    if (choice !== value) setCursorFence({});
    setPreferred(choice);
    savePreference(SECONDARY_KEY, choice);
  }, [options, preferred, value]);

  const setPageCursors: Pagination['setCursors'] = useCallback((start, end, direction) => {
    if (staleCursor) return;
    if (cursorFence) setCursorFence(resumed ? null : { resumeAfter: end });
    setCursors(start, end, direction);
  }, [cursorFence, resumed, staleCursor, setCursors]);

  const secondarySort: ChannelSecondarySortControl = useMemo(() => ({ value, options, onValueChange }), [value, options, onValueChange]);
  return {
    sorting, onSortingChange, secondarySort, staleCursor, setPageCursors, onQueryError,
    queryArgs: { ...(staleCursor ? { first: pageSize } : paginationArgs), orderBy, secondaryOrderBy: secondaryOrders[value] },
  };
}
