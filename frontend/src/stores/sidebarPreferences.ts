import { useCallback, useMemo, useSyncExternalStore } from 'react';
import type { NavGroup, NavItem } from '@/components/layout/types';

const STORAGE_EVENT = 'axonhub:sidebar-preferences';
const EMPTY_ROUTES: readonly string[] = [];

export function getSidebarPreferenceKey(origin: string, basePath: string, userId: string | undefined): string | null {
  return userId ? `axonhub:sidebar-hidden:v1:${JSON.stringify([origin, basePath, userId])}` : null;
}

function normalizeHiddenRoutes(routes: readonly unknown[]): string[] {
  return [...new Set(routes.filter((route): route is string => typeof route === 'string' && route.startsWith('/')))];
}

function decodeHiddenRoutes(snapshot: string | null): readonly string[] {
  if (!snapshot) return EMPTY_ROUTES;
  try {
    const value: unknown = JSON.parse(snapshot);
    return Array.isArray(value) ? normalizeHiddenRoutes(value) : EMPTY_ROUTES;
  } catch {
    return EMPTY_ROUTES;
  }
}

function readSnapshot(key: string | null): string | null {
  if (!key) return null;
  try {
    return localStorage.getItem(key);
  } catch {
    return null;
  }
}

export function readSidebarHiddenRoutes(key: string | null): readonly string[] {
  return decodeHiddenRoutes(readSnapshot(key));
}

export function saveSidebarHiddenRoutes(key: string | null, routes: readonly string[]): boolean {
  if (!key) return false;
  try {
    localStorage.setItem(key, JSON.stringify(normalizeHiddenRoutes(routes)));
  } catch {
    return false;
  }
  window.dispatchEvent(new Event(STORAGE_EVENT));
  return true;
}

export function restoreSidebarDefaults(key: string | null): boolean {
  if (!key) return false;
  try {
    localStorage.removeItem(key);
  } catch {
    return false;
  }
  window.dispatchEvent(new Event(STORAGE_EVENT));
  return true;
}

function subscribe(onChange: () => void) {
  window.addEventListener('storage', onChange);
  window.addEventListener(STORAGE_EVENT, onChange);
  return () => {
    window.removeEventListener('storage', onChange);
    window.removeEventListener(STORAGE_EVENT, onChange);
  };
}

export function useSidebarPreferences(userId: string | undefined) {
  const key = getSidebarPreferenceKey(window.location.origin, import.meta.env.BASE_URL, userId);
  const getSnapshot = useCallback(() => readSnapshot(key), [key]);
  const snapshot = useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
  const hiddenRoutes = useMemo(() => decodeHiddenRoutes(snapshot), [snapshot]);
  const saveHiddenRoutes = useCallback((routes: readonly string[]) => saveSidebarHiddenRoutes(key, routes), [key]);
  const restoreDefaults = useCallback(() => restoreSidebarDefaults(key), [key]);
  return { scopeKey: key, hiddenRoutes, canPersist: key !== null, saveHiddenRoutes, restoreDefaults };
}

// Preferences can only remove entries from the already permission/capability-filtered list.
// Storing a hidden list (not an allow-list) keeps newly added pages visible by default.
export function filterSidebarGroups(groups: NavGroup[], hiddenRoutes: readonly string[] = EMPTY_ROUTES): NavGroup[] {
  const hidden = new Set(hiddenRoutes);
  const isVisible = (item: { isDisabled?: boolean; url?: string }) => !item.isDisabled && (!item.url || !hidden.has(item.url));

  return groups.flatMap((group) => {
    const items = group.items.flatMap((item): NavItem[] => {
      if (!isVisible(item)) return [];
      if (!item.items) return [item];
      const children = item.items.filter(isVisible);
      return children.length ? [{ ...item, items: children }] : [];
    });
    return items.length ? [{ ...group, items }] : [];
  });
}
