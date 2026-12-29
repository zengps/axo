// Set by the backend only when a probe received a provider notice, not a model answer.
export function probeNoticeReason(error?: string | null): string | null {
  const marker = 'probe_not_applicable:';
  return error?.startsWith(marker) ? error.slice(marker.length).trim() : null;
}
