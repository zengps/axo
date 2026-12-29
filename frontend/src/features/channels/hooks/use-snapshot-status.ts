import { useEffect, useReducer } from 'react';

export type SnapshotStatus = 'fresh' | 'loading' | 'unavailable' | 'denied' | 'previous' | 'failed' | 'aged';

export interface SnapshotState {
  data?: unknown;
  dataUpdatedAt: number;
  sampledAt?: string;
  error?: unknown;
  denied?: boolean;
  isPlaceholderData?: boolean;
}

function expiresAt(state: SnapshotState) {
  return Math.min(state.dataUpdatedAt, state.sampledAt ? Date.parse(state.sampledAt) : Infinity) + 15_000;
}

export function snapshotStatus(state: SnapshotState, now: number): SnapshotStatus {
  const error = state.error;
  if (state.denied || (error && typeof error === 'object' && 'status' in error && (error.status === 401 || error.status === 403))) return 'denied';
  if (state.isPlaceholderData) return 'previous';
  if (state.data === undefined) return state.error ? 'unavailable' : 'loading';
  if (state.error) return 'failed';
  if (!state.dataUpdatedAt || now >= expiresAt(state)) return 'aged';
  // Starting the next poll does not change the age or validity of the displayed sample.
  return 'fresh';
}

// A stopped/paused poll must age visibly even when Query has no new events to emit.
export function useSnapshotStatus(state: SnapshotState): SnapshotStatus {
  const [, expire] = useReducer((tick: number) => tick + 1, 0);
  const status = snapshotStatus(state, Date.now());
  const expiry = status === 'fresh' ? expiresAt(state) : null;
  useEffect(() => {
    if (expiry === null) return;
    const timer = window.setTimeout(expire, Math.max(0, expiry - Date.now()));
    return () => window.clearTimeout(timer);
  }, [expiry]);
  return status;
}
