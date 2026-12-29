// The local panel can use any port. The authenticated bench API reports runner availability.
export function isBenchHost(hostname: string | undefined): boolean {
  return hostname !== undefined && ['localhost', '127.0.0.1', '[::1]'].includes(hostname);
}

export function isBenchEnabled(): boolean {
  return typeof window !== 'undefined' && isBenchHost(window.location?.hostname);
}

export const benchEnabled = isBenchEnabled();
