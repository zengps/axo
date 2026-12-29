import { z } from 'zod';
import { apiRequest } from '@/lib/api-client';
import { isManagedKeyReference } from './managed-key-reference';

const endpoint = '/admin/axo/access-recipients';
const numericId = z.number().int().positive();
const metadata = z.object({ id: numericId, name: z.string(), status: z.string() });
const person = z.object({
  id: z.string().min(1), name: z.string().min(1), channel_ids: z.array(numericId),
  enabled: z.boolean(), revision: z.string().min(1), keys: z.array(metadata),
});
// Project only the contract's metadata into the query cache, even if a future server adds fields.
const directory = z.object({ recipients: z.array(person), channels: z.array(metadata) });
const issued = z.object({ id: numericId, name: z.string(), key: z.string().min(1).refine((key) => !isManagedKeyReference(key)) });

export type RecipientDirectory = z.infer<typeof directory>;
export type ManagedRecipient = z.infer<typeof person>;
export type RecipientChannel = z.infer<typeof metadata>;
export type IssuedKey = z.infer<typeof issued>;
export type RecipientChange =
  | { kind: 'create'; name: string; channel_ids: number[] }
  | { kind: 'update'; id: string; revision: string; channel_ids: number[]; enabled: boolean }
  | { kind: 'issue'; id: string; revision: string; name: string };

export class RecipientError extends Error {
  constructor(readonly problem: 'scope' | 'changed' | 'denied' | 'invalid' | 'duplicate' | 'unconfirmed', readonly status = 0) {
    super(problem);
  }
}

async function request(projectId: string, path: string, options?: Parameters<typeof apiRequest>[1]) {
  try {
    return await apiRequest<unknown>(endpoint + path, { ...options, requireAuth: true, headers: { 'X-Project-ID': projectId } });
  } catch (error) {
    const status = error && typeof error === 'object' && 'status' in error && typeof error.status === 'number' ? error.status : 0;
    // Never propagate a raw response (including issuance errors) to a query, toast or log.
    if (status === 401 || status === 403) throw new RecipientError('denied', status);
    if (status === 409 && error instanceof Error && error.message === 'API key name already exists') throw new RecipientError('duplicate', status);
    if (status === 404 || status === 409 || status === 412) throw new RecipientError('changed', status);
    if (status === 400 || status === 422) throw new RecipientError('invalid', status);
    throw new RecipientError('unconfirmed', status);
  }
}

export async function readRecipients(projectId: string): Promise<RecipientDirectory> {
  const parsed = directory.safeParse(await request(projectId, ''));
  if (!parsed.success) throw new RecipientError('unconfirmed');
  return parsed.data;
}

export function canIssueKey(recipient: ManagedRecipient, channels: RecipientChannel[]): boolean {
  return recipient.enabled && recipient.channel_ids.length > 0 &&
    recipient.channel_ids.every((id) => channels.some((channel) => channel.id === id));
}

/** Send exactly one write against the snapshot the owner reviewed. No offline queue, retries or write cache. */
export async function writeRecipient(projectId: string, snapshot: RecipientDirectory, change: RecipientChange): Promise<IssuedKey | null> {
  if (change.kind !== 'create') {
    const target = snapshot.recipients.find(({ id }) => id === change.id);
    if (!target || target.revision !== change.revision) throw new RecipientError('changed');
    if (change.kind === 'issue') {
      if (!canIssueKey(target, snapshot.channels)) throw new RecipientError('changed');
      const reply = await request(projectId, `/${encodeURIComponent(target.id)}/keys`, {
        method: 'POST', body: { name: change.name },
      });
      const parsed = issued.safeParse(reply);
      if (!parsed.success) throw new RecipientError('unconfirmed');
      return parsed.data;
    }
  }
  if (!change.channel_ids.every((id) => snapshot.channels.some((channel) => channel.id === id))) {
    throw new RecipientError('changed');
  }
  if (change.kind === 'create') {
    await request(projectId, '', { method: 'POST', body: { name: change.name, channel_ids: change.channel_ids }, responseType: 'none' });
  } else {
    await request(projectId, `/${encodeURIComponent(change.id)}`, {
      method: 'PUT', body: { channel_ids: change.channel_ids, enabled: change.enabled, revision: change.revision }, responseType: 'none',
    });
  }
  return null;
}
