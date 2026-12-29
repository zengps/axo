// Ordinary Key queries return this non-authenticating reference, never the issued credential.
export function isManagedKeyReference(value: string | null | undefined): boolean {
  return typeof value === 'string' && /^axo-recipient-hash-v1:[0-9a-fA-F]{64}$/.test(value);
}
