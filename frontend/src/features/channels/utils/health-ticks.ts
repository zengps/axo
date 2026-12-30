export interface TimedProbePoint {
  /** Bucket boundary, Unix seconds. */
  timestamp: number;
}

export interface TimedMonitorSample {
  /** Unix milliseconds. */
  probed_at: number;
}

export interface TimedKeepaliveSample extends TimedMonitorSample {
  id: string;
  model: string;
  ok: boolean;
  latency_ms: number;
}

export type HealthTick<P, M, K extends TimedKeepaliveSample = TimedKeepaliveSample> =
  | { kind: 'point'; point: P }
  | { kind: 'monitor'; monitor: M }
  | { kind: 'keepalive'; keepalive: K };

export const HEALTH_STRIP_LIMIT = 15;

// Keep an empty slot on the time axis without presenting it as a result.
export function probeTone(success: number, total: number) {
  if (!total) return 'empty';
  const rate = success / total;
  return rate >= 0.9 ? 'healthy' : rate >= 0.5 ? 'warning' : 'error';
}

/** Fallback freshness horizon when there is no probe bucket axis. */
export const KEEPALIVE_FRESH_MS = 24 * 60 * 60 * 1000;

export interface HealthTicksOptions<K extends TimedKeepaliveSample = TimedKeepaliveSample> {
  limit?: number;
  keepalives?: readonly K[];
  /** Unix milliseconds, freshness reference for keepalive samples. */
  now?: number;
}

/** Keep recent individual results visible even when the probe buckets are idle. */
export function healthTicks<P extends TimedProbePoint, M extends TimedMonitorSample, K extends TimedKeepaliveSample>(
  points: readonly P[],
  monitor: M | undefined,
  options: HealthTicksOptions<K> = {}
): HealthTick<P, M, K>[] {
  const limit = Math.max(1, Math.floor(options.limit ?? HEALTH_STRIP_LIMIT));
  const now = options.now ?? Date.now();
  const oldest = points[Math.max(0, points.length - limit)];
  const since = oldest ? oldest.timestamp * 1000 : now - KEEPALIVE_FRESH_MS;
  const keepaliveSince = now - KEEPALIVE_FRESH_MS;
  const ticks: HealthTick<P, M, K>[] = [];
  if (monitor && oldest && monitor.probed_at >= since) ticks.push({ kind: 'monitor', monitor });
  for (const keepalive of options.keepalives ?? []) {
    if (keepalive.probed_at >= keepaliveSince) ticks.push({ kind: 'keepalive', keepalive });
  }
  const slots = limit - ticks.length;
  for (let i = Math.max(0, points.length - slots); i < points.length; i++) {
    ticks.push({ kind: 'point', point: points[i] });
  }
  if (slots === limit) return ticks;
  const time = (tick: HealthTick<P, M, K>) => tick.kind === 'point' ? tick.point.timestamp * 1000
    : tick.kind === 'monitor' ? tick.monitor.probed_at : tick.keepalive.probed_at;
  ticks.sort((a, b) => time(a) - time(b));
  return slots < 0 ? ticks.slice(-limit) : ticks;
}
