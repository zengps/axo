import type { SiteAccount } from './egress';

export type DisplayOrder = { groups: string[]; accounts: number[] };
export const displayOrderKey = 'axo-egress-display-order';
const collator = new Intl.Collator('zh-CN', { numeric: true, sensitivity: 'base' });

export function parseDisplayOrder(raw: string | null): DisplayOrder {
  if (!raw) return { groups: [], accounts: [] };
  const value: unknown = JSON.parse(raw);
  if (!value || typeof value !== 'object') throw new Error('Invalid display order');
  const order = value as Record<string, unknown>;
  if (!Array.isArray(order.groups) || !order.groups.every((id) => typeof id === 'string') ||
      !Array.isArray(order.accounts) || !order.accounts.every((id) => Number.isSafeInteger(id) && id > 0)) {
    throw new Error('Invalid display order');
  }
  return { groups: [...new Set(order.groups)], accounts: [...new Set(order.accounts)] };
}

function naturalName(name: string): string {
  // A leading account ordinal (2林夕) has the same meaning as a suffix (林夕2).
  return name.trim().replace(/\s+/g, '').replace(/^(\d+)(\D.*)$/, '$2$1');
}

export function orderAccounts(accounts: SiteAccount[], saved: number[]): SiteAccount[] {
  const rank = new Map(saved.map((id, index) => [id, index]));
  return [...accounts].sort((a, b) => {
    const preferred = (rank.get(a.id) ?? Infinity) - (rank.get(b.id) ?? Infinity);
    return (Number.isNaN(preferred) ? 0 : preferred) || collator.compare(naturalName(a.name), naturalName(b.name)) || a.id - b.id;
  });
}

export function orderGroups<T extends [string, SiteAccount[]]>(groups: T[], saved: string[]): T[] {
  const rank = new Map(saved.map((name, index) => [name, index]));
  // Preserve existing site order until explicitly dragged.
  return [...groups].sort((a, b) => (rank.get(a[0]) ?? Infinity) - (rank.get(b[0]) ?? Infinity) || 0);
}

export function replaceAccountOrder(saved: number[], members: number[]): number[] {
  const moved = new Set(members);
  return [...saved.filter((id) => !moved.has(id)), ...members];
}
