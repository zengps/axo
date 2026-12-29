export interface ProxyGeoLocation {
  country_code?: string;
  country?: string;
  region?: string;
  city?: string;
  isp?: string;
  timezone?: string;
  latitude?: number;
  longitude?: number;
  accuracy_radius?: number;
  source: 'GeoJS';
}

type Entry = { expiresAt: number; location?: ProxyGeoLocation };
type Subscriber = { notify: () => void; allowed: () => boolean };
const storageKey = 'axo.proxy.geojs.v1';
const lifetime = 24 * 60 * 60_000;
const failureLifetime = 5 * 60_000;
const capacity = 128;
const deadline = 4000;
const text = (value: unknown) => typeof value === 'string' && value.trim() && value.length <= 256 ? value.trim() : undefined;

// Only literal IPs can enter the URL; never send a proxy address, preset, or credential.
export function proxyGeoIP(value: unknown): string | null {
  if (typeof value !== 'string' || value !== value.trim()) return null;
  if (/^(?:\d{1,3}\.){3}\d{1,3}$/.test(value)) {
    const parts = value.split('.');
    return parts.every((part) => String(Number(part)) === part && Number(part) <= 255) ? value : null;
  }
  if (!value.includes(':') || !/^[\da-f:.]+$/i.test(value)) return null;
  try {
    const host = new URL(`http://[${value}]/`).hostname;
    return host.startsWith('[') ? host.slice(1, -1) : null;
  } catch {
    return null;
  }
}

function coordinate(value: unknown, limit: number): number | undefined {
  if (typeof value !== 'number' && (typeof value !== 'string' || !value.trim())) return undefined;
  const number = Number(value);
  return Number.isFinite(number) && Math.abs(number) <= limit ? number : undefined;
}

function locationFrom(value: Record<string, unknown>, stored = false): ProxyGeoLocation | undefined {
  const countryCode = text(value.country_code)?.toUpperCase();
  const accuracy = stored ? value.accuracy_radius : value.accuracy;
  const location: ProxyGeoLocation = {
    country_code: countryCode && /^[A-Z]{2}$/.test(countryCode) ? countryCode : undefined,
    country: text(value.country), region: text(value.region), city: text(value.city),
    isp: text(stored ? value.isp : value.organization), timezone: text(value.timezone),
    latitude: coordinate(value.latitude, 90), longitude: coordinate(value.longitude, 180),
    accuracy_radius: typeof accuracy === 'number' && Number.isInteger(accuracy) && accuracy >= 0 ? accuracy : undefined,
    source: 'GeoJS',
  };
  return Object.entries(location).some(([key, field]) => key !== 'source' && field !== undefined) ? location : undefined;
}

/** Shared serial queue and bounded browser cache. Active subscribers alone authorize requests. */
export class ProxyGeoCache {
  private readonly entries = new Map<string, Entry>();
  private readonly subscribers = new Map<string, Set<Subscriber>>();
  private readonly queued = new Set<string>();
  private active?: { ip: string; controller: AbortController; cancelled: boolean };
  private timer?: ReturnType<typeof setTimeout>;
  private loaded = false;
  private blockedUntil = 0;

  constructor(private readonly storage: () => Pick<Storage, 'getItem' | 'setItem'> | undefined = () =>
    typeof localStorage === 'undefined' ? undefined : localStorage) {}

  get(ip: string): ProxyGeoLocation | undefined {
    this.load();
    const entry = this.entries.get(ip);
    return entry && entry.expiresAt > Date.now() ? entry.location : undefined;
  }

  subscribe(ip: string, notify: () => void, allowed: () => boolean): () => void {
    if (proxyGeoIP(ip) !== ip) return () => {};
    this.load();
    const subscriber = { notify, allowed };
    const listeners = this.subscribers.get(ip) ?? new Set<Subscriber>();
    listeners.add(subscriber);
    this.subscribers.set(ip, listeners);
    const entry = this.entries.get(ip);
    if (entry && entry.expiresAt > Date.now()) {
      this.entries.delete(ip);
      this.entries.set(ip, entry);
    } else {
      this.queued.add(ip);
    }
    this.pump();
    this.schedule();
    return () => {
      listeners.delete(subscriber);
      if (!listeners.size) {
        this.subscribers.delete(ip);
        this.queued.delete(ip);
        if (this.active?.ip === ip) {
          this.active.cancelled = true;
          this.active.controller.abort();
        }
      }
      this.schedule();
    };
  }

  private load() {
    if (this.loaded) return;
    this.loaded = true;
    try {
      const raw = this.storage()?.getItem(storageKey);
      if (!raw) return;
      const saved: unknown = JSON.parse(raw);
      if (!Array.isArray(saved)) return;
      const now = Date.now();
      for (const item of saved.slice(-capacity)) {
        if (!Array.isArray(item) || item.length !== 2) continue;
        const [ip, entry] = item;
        if (typeof ip !== 'string' || proxyGeoIP(ip) !== ip || !entry || typeof entry !== 'object' ||
          typeof entry.expiresAt !== 'number' || entry.expiresAt <= now || entry.expiresAt > now + lifetime ||
          !entry.location || typeof entry.location !== 'object') continue;
        const location = locationFrom(entry.location, true);
        if (location) this.entries.set(ip, { expiresAt: entry.expiresAt, location });
      }
    } catch { /* Blocked or invalid local storage never prevents the measured CF fallback. */ }
  }

  private store(ip: string, location?: ProxyGeoLocation) {
    const now = Date.now();
    this.entries.delete(ip);
    for (const [key, entry] of this.entries) if (entry.expiresAt <= now) this.entries.delete(key);
    this.entries.set(ip, { expiresAt: now + (location ? lifetime : failureLifetime), location });
    while (this.entries.size > capacity) {
      const oldest = this.entries.keys().next().value!;
      this.entries.delete(oldest);
      this.notify(oldest);
    }
    try {
      this.storage()?.setItem(storageKey, JSON.stringify([...this.entries].filter(([, entry]) => entry.location)));
    } catch { /* The same bounded in-memory cache works when persistence is unavailable. */ }
    this.notify(ip);
  }

  private notify(ip: string) {
    this.subscribers.get(ip)?.forEach(({ notify }) => notify());
  }

  private eligible(ip: string) {
    for (const subscriber of this.subscribers.get(ip) ?? []) if (subscriber.allowed()) return true;
    return false;
  }

  private pump() {
    if (this.active || this.blockedUntil > Date.now()) return;
    for (const ip of this.queued) {
      this.queued.delete(ip);
      if (!this.eligible(ip)) continue;
      const entry = this.entries.get(ip);
      if (entry && entry.expiresAt > Date.now()) continue;
      const active = { ip, controller: new AbortController(), cancelled: false };
      this.active = active;
      void this.lookup(active);
      break;
    }
  }

  private async lookup(active: NonNullable<ProxyGeoCache['active']>) {
    const timeout = setTimeout(() => active.controller.abort(), deadline);
    let location: ProxyGeoLocation | undefined;
    try {
      const response = await fetch(`https://get.geojs.io/v1/ip/geo/${encodeURIComponent(active.ip)}.json`, {
        credentials: 'omit', referrerPolicy: 'no-referrer', redirect: 'error', signal: active.controller.signal,
      });
      if (response.status === 403 || response.status === 429) this.blockedUntil = Date.now() + failureLifetime;
      if (response.ok) {
        const data: unknown = await response.json();
        if (data && typeof data === 'object' && 'ip' in data && proxyGeoIP(data.ip) === active.ip) {
          location = locationFrom(data as Record<string, unknown>);
        }
      }
    } catch { /* No fallback provider or automatic request retry. Keep the original CF IP/country. */ }
    finally {
      clearTimeout(timeout);
      this.active = undefined;
      if (!active.cancelled && this.eligible(active.ip)) this.store(active.ip, location);
      this.pump();
      this.schedule();
    }
  }

  private schedule() {
    clearTimeout(this.timer);
    this.timer = undefined;
    if (!this.subscribers.size) return;
    const now = Date.now();
    let next = this.queued.size && this.blockedUntil > now ? this.blockedUntil : Infinity;
    for (const [ip, entry] of this.entries) {
      if (this.subscribers.has(ip) && entry.expiresAt > now) next = Math.min(next, entry.expiresAt);
    }
    if (!Number.isFinite(next)) return;
    this.timer = setTimeout(() => {
      for (const [ip, entry] of this.entries) {
        if (entry.expiresAt <= Date.now() && this.subscribers.has(ip)) {
          this.entries.delete(ip);
          this.notify(ip);
          this.queued.add(ip);
        }
      }
      this.pump();
      this.schedule();
    }, Math.max(1, next - now));
  }
}

export const proxyGeoCache = new ProxyGeoCache();
