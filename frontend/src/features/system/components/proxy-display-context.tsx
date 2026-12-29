import { createContext, useContext, useEffect, useMemo, useState, type ReactNode } from 'react';
import { usePermissions } from '@/hooks/usePermissions';
import { useAuthStore } from '@/stores/authStore';
import { canonicalHealthAddress, useProxyHealth, type ProxyHealthRow, type ProxyHealthState } from '../data/proxy-health';
import { inspectPresetAddress, presetName } from '../data/proxy-preset-address';
import { useProxyPresetSummaries, type ProxyPresetSummary } from '../data/system';

export type ProxyDisplayData = {
  names: ReadonlyMap<string, string>;
  rows: ReadonlyMap<string, ProxyHealthRow>;
  health?: ProxyHealthState;
  now: number;
};
const emptyNames = new Map<string, string>();
const emptyRows = new Map<string, ProxyHealthRow>();
const ProxyDisplayContext = createContext<ProxyDisplayData>({ names: emptyNames, rows: emptyRows, now: 0 });
export const useProxyDisplayData = () => useContext(ProxyDisplayContext);

export function proxyPresetKey(value: string): string | null {
  const address = inspectPresetAddress(value);
  return address?.endpoint ? `${address.scheme}://${address.endpoint}` : null;
}

export function proxyPresetNames(presets?: ProxyPresetSummary[]): ReadonlyMap<string, string> {
  if (!presets) return emptyNames;
  const grouped = new Map<string, Set<string>>();
  for (const preset of presets) {
    const key = proxyPresetKey(preset.url);
    const name = presetName(preset.name);
    if (!key || !name) continue;
    const names = grouped.get(key) ?? new Set<string>();
    names.add(name);
    grouped.set(key, names);
  }
  return new Map([...grouped].map(([key, names]) => [key, [...names].join(' / ')]));
}

// Mounted once above a table. Cells consume maps; they never fetch credentials or start pollers.
export function ProxyDisplayProvider({ children, enabled = true, showPresetNames = true }: { children: ReactNode; enabled?: boolean; showPresetNames?: boolean }) {
  const { user, isOwner, hasSystemScope } = usePermissions();
  const auth = useAuthStore((state) => state.auth);
  const valid = !!auth.accessToken && !!auth.user && auth.user.id === user?.id;
  const canReadNames = enabled && showPresetNames && valid && hasSystemScope('read_settings');
  const presets = useProxyPresetSummaries(canReadNames);
  const names = useMemo(() => proxyPresetNames(canReadNames && presets.isSuccess ? presets.data : undefined), [canReadNames, presets.isSuccess, presets.data]);
  if (valid && isOwner && auth.user?.isOwner === true) return <OwnerProxyDisplay names={names} enabled={enabled}>{children}</OwnerProxyDisplay>;
  return <ProxyDisplayContext.Provider value={{ names, rows: emptyRows, now: 0 }}>{children}</ProxyDisplayContext.Provider>;
}

function OwnerProxyDisplay({ names, children, enabled }: { names: ReadonlyMap<string, string>; children: ReactNode; enabled: boolean }) {
  const health = useProxyHealth(enabled);
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!enabled) return;
    const timer = setInterval(() => setNow(Date.now()), 30_000);
    return () => clearInterval(timer);
  }, [enabled]);
  const rows = useMemo(() => new Map(health.rows?.map((row) => [canonicalHealthAddress(row.address), row])), [health.rows]);
  const value = useMemo(() => ({ names, rows, health, now }), [names, rows, health, now]);
  return <ProxyDisplayContext.Provider value={value}>{children}</ProxyDisplayContext.Provider>;
}
