import { useCallback, useRef, useSyncExternalStore } from 'react';
import { onlineManager } from '@tanstack/react-query';
import { useAuthStore } from '@/stores/authStore';
import type { RowHealthDisplay } from './proxy-health';
import { proxyGeoCache, proxyGeoIP } from './proxy-geo-cache';
const subscribeOnline = (notify: () => void) => onlineManager.subscribe(notify);
const isOnline = () => onlineManager.isOnline();

export function useProxyGeoLocation(display: RowHealthDisplay) {
  const auth = useAuthStore((state) => state.auth);
  const online = useSyncExternalStore(subscribeOnline, isOnline, isOnline);
  const userId = auth.user?.id;
  const ip = display.state === 'available' && online && auth.accessToken && auth.user?.isOwner === true
    ? proxyGeoIP(display.ip) : null;
  const currentIP = useRef(ip);
  currentIP.current = ip;
  const subscribe = useCallback((notify: () => void) => {
    if (!ip) return () => {};
    return proxyGeoCache.subscribe(ip, notify, () => {
      const current = useAuthStore.getState().auth;
      return currentIP.current === ip && onlineManager.isOnline() && !!current.accessToken &&
        current.user?.isOwner === true && current.user.id === userId;
    });
  }, [ip, userId]);
  const snapshot = useCallback(() => ip ? proxyGeoCache.get(ip) : undefined, [ip]);
  return useSyncExternalStore(subscribe, snapshot, snapshot);
}
