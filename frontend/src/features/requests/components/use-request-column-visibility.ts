import { useCallback, useEffect, useMemo, useState } from 'react';
import type { Updater, VisibilityState } from '@tanstack/react-table';
import { useIsMobile } from '@/hooks/use-mobile';

const STORAGE_KEY = 'requests-table-column-visibility';
const STORAGE_VERSION = 6;
const desktopDefaults: VisibilityState = {
  status: false, source: false, apiFormat: false, clientIP: false, proxyIP: false, userAgent: false, tokensPerSecond: false, writeCache: false,
};
const mobileDefaults: VisibilityState = {
  ...desktopDefaults, channel: false, tokens: false, readCache: false, cost: false, duration: false, caller: false,
};

function readOverrides(): VisibilityState {
  try {
    const stored = JSON.parse(window.localStorage.getItem(STORAGE_KEY) ?? 'null');
    if (stored?.v === STORAGE_VERSION && stored.overrides && typeof stored.overrides === 'object' && !Array.isArray(stored.overrides)) {
      return Object.fromEntries(Object.entries(stored.overrides).filter((entry): entry is [string, boolean] => typeof entry[1] === 'boolean'));
    }
  } catch {
    // Missing, unavailable or invalid storage: use the defaults.
  }
  return {};
}

// One visibility state drives both the table and its list projection, including
// the first fetch after a reload. Only explicit overrides survive a resize.
export function useRequestColumnVisibility() {
  const defaults = useIsMobile() ? mobileDefaults : desktopDefaults;
  const [overrides, setOverrides] = useState(readOverrides);
  const columnVisibility = useMemo(() => ({ ...defaults, ...overrides }), [defaults, overrides]);
  const onColumnVisibilityChange = useCallback((updater: Updater<VisibilityState>) => {
    setOverrides((current) => {
      const previous = { ...defaults, ...current };
      const next = typeof updater === 'function' ? updater(previous) : updater;
      const changed = { ...current };
      for (const [id, visible] of Object.entries(next)) {
        if (previous[id] !== visible) changed[id] = visible;
      }
      return changed;
    });
  }, [defaults]);

  useEffect(() => {
    try {
      window.localStorage.setItem(STORAGE_KEY, JSON.stringify({ v: STORAGE_VERSION, overrides }));
    } catch {
      // Keep the in-memory preference if storage is unavailable.
    }
  }, [overrides]);

  return { columnVisibility, onColumnVisibilityChange };
}
