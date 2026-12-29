import { z } from 'zod';
import type { ProviderModel, ProvidersData } from '@/features/models/data/providers.schema';
import type { ModelReferencePrice } from '@/features/system/data/reference-prices';
import { DEVELOPER_IDS } from '../../models/data/constants.ts';
import { hasPriceTiers, pricingModes } from '../data/pricing-modes.ts';
import type { ChannelModelPrice, ModelPrice, Pricing, SaveChannelModelPriceInput } from '../data/schema';

export const priceItemCodes = ['prompt_tokens', 'completion_tokens', 'prompt_cached_tokens', 'prompt_write_cached_tokens'] as const;
export const promptWriteCacheVariantCodes = ['five_min', 'one_hour'] as const;

// Draft prices are strings, unlike the API schema's string/number union.
const formPricingSchema = z.object({
  mode: z.enum(pricingModes),
  flatFee: z.string().optional().nullable(),
  usagePerUnit: z.string().optional().nullable(),
  usageTiered: z
    .object({
      tiers: z.array(
        z.object({
          upTo: z.number().nullable().optional(),
          pricePerUnit: z.string(),
        })
      ),
    })
    .optional()
    .nullable(),
});

const formBaseItemSchema = z.object({
  itemCode: z.enum(priceItemCodes),
  pricing: formPricingSchema,
});

const formModelPriceSchema = z.object({
  items: z.array(
    formBaseItemSchema.extend({
      promptWriteCacheVariants: z
        .array(
          z.object({
            variantCode: z.enum(promptWriteCacheVariantCodes),
            pricing: formPricingSchema,
          })
        )
        .optional()
        .nullable(),
    })
  ),
  schedule: z
    .object({
      timezone: z.string(),
      overrides: z.array(
        z.object({
          name: z.string(),
          priority: z.number().int(),
          when: z.object({
            dailyTime: z
              .object({
                start: z.string(),
                end: z.string(),
              })
              .optional()
              .nullable(),
            weekdays: z.array(z.number().int().min(1).max(7)).optional().nullable(),
            dateRange: z
              .object({
                start: z.string(),
                end: z.string(),
              })
              .optional()
              .nullable(),
          }),
          // Schedule items keep the existing shape without cache-write variants.
          items: z.array(formBaseItemSchema),
        })
      ),
    })
    .optional()
    .nullable(),
});

export const createPriceFormSchema = (t: (key: string) => string) =>
  z
    .object({
      prices: z.array(
        z.object({
          modelId: z.string().min(1, { message: t('price.validation.modelRequired') }),
          price: formModelPriceSchema,
        })
      ),
    })
    .superRefine((data, ctx) => {
      type UsageTier = {
        upTo?: number | null;
        pricePerUnit?: string;
      };
      type PricingLike = {
        mode?: (typeof pricingModes)[number];
        flatFee?: string | null;
        usagePerUnit?: string | null;
        usageTiered?: {
          tiers: UsageTier[];
        } | null;
      };

      const validatePricing = (pricing: PricingLike | null | undefined, pathPrefix: Array<string | number>) => {
        const requiredMsg = t('price.validation.priceRequired');
        const { mode, flatFee, usagePerUnit, usageTiered } = pricing || {};
        if (mode === 'flat_fee' && !flatFee?.trim()) {
          ctx.addIssue({
            code: z.ZodIssueCode.custom,
            message: requiredMsg,
            path: [...pathPrefix, 'flatFee'],
          });
        }
        if (mode === 'usage_per_unit' && !usagePerUnit?.trim()) {
          ctx.addIssue({
            code: z.ZodIssueCode.custom,
            message: requiredMsg,
            path: [...pathPrefix, 'usagePerUnit'],
          });
        }
        if (hasPriceTiers(mode)) {
          const tiers = usageTiered?.tiers || [];
          if (tiers.length === 0) {
            ctx.addIssue({
              code: z.ZodIssueCode.custom,
              message: requiredMsg,
              path: [...pathPrefix, 'usageTiered'],
            });
          }

          const lastTierIndex = tiers.length - 1;
          tiers.forEach((tier: UsageTier, tierIndex: number) => {
            if (!tier.pricePerUnit?.trim()) {
              ctx.addIssue({
                code: z.ZodIssueCode.custom,
                message: requiredMsg,
                path: [...pathPrefix, 'usageTiered', 'tiers', tierIndex, 'pricePerUnit'],
              });
            }

            const isLastTier = tierIndex === lastTierIndex;
            if (isLastTier) {
              if (tier.upTo != null) {
                ctx.addIssue({
                  code: z.ZodIssueCode.custom,
                  message: requiredMsg,
                  path: [...pathPrefix, 'usageTiered', 'tiers', tierIndex, 'upTo'],
                });
              }
            } else {
              if (tier.upTo == null || (mode === 'usage_context' &&
                (!Number.isSafeInteger(tier.upTo) || tier.upTo <= (tiers[tierIndex - 1]?.upTo ?? 0)))) {
                ctx.addIssue({
                  code: z.ZodIssueCode.custom,
                  message: requiredMsg,
                  path: [...pathPrefix, 'usageTiered', 'tiers', tierIndex, 'upTo'],
                });
              }
            }
          });
        }
      };

      data.prices.forEach((price, priceIndex) => {
        // Check for duplicate item codes
        const itemCodes = new Map<string, number[]>();
        price.price.items.forEach((item, itemIndex) => {
          const code = item.itemCode;
          if (!itemCodes.has(code)) {
            itemCodes.set(code, []);
          }
          itemCodes.get(code)!.push(itemIndex);
        });

        itemCodes.forEach((indexes, _code) => {
          if (indexes.length > 1) {
            indexes.forEach((index) => {
              ctx.addIssue({
                code: z.ZodIssueCode.custom,
                message: t('price.duplicateItemCode'),
                path: ['prices', priceIndex, 'price', 'items', index, 'itemCode'],
              });
            });
          }
        });

        // Check for duplicate variant codes and validate pricing fields
        price.price.items.forEach((item, itemIndex) => {
          const variantCodes = new Map<string, number[]>();
          (item.promptWriteCacheVariants || []).forEach((variant, variantIndex) => {
            const code = variant.variantCode;
            if (!variantCodes.has(code)) {
              variantCodes.set(code, []);
            }
            variantCodes.get(code)!.push(variantIndex);
          });

          variantCodes.forEach((indexes, _code) => {
            if (indexes.length > 1) {
              indexes.forEach((index) => {
                ctx.addIssue({
                  code: z.ZodIssueCode.custom,
                  message: t('price.duplicateVariantCode'),
                  path: ['prices', priceIndex, 'price', 'items', itemIndex, 'promptWriteCacheVariants', index, 'variantCode'],
                });
              });
            }
          });

          // Validate item pricing based on mode
          validatePricing(item.pricing, ['prices', priceIndex, 'price', 'items', itemIndex, 'pricing']);

          // Validate variant pricing based on mode
          (item.promptWriteCacheVariants || []).forEach((variant, variantIndex) => {
            validatePricing(variant.pricing, [
              'prices',
              priceIndex,
              'price',
              'items',
              itemIndex,
              'promptWriteCacheVariants',
              variantIndex,
              'pricing',
            ]);
          });
        });

        // Validate schedule
        const schedule = price.price.schedule;
        if (schedule) {
          if (schedule.overrides.length === 0) {
            ctx.addIssue({
              code: z.ZodIssueCode.custom,
              message: t('price.schedule.validation.overridesRequired'),
              path: ['prices', priceIndex, 'price', 'schedule', 'overrides'],
            });
          }

          schedule.overrides.forEach((override, overrideIndex) => {
            const when = override.when;
            const hasDailyTime = !!when.dailyTime;
            const hasWeekdays = !!when.weekdays && when.weekdays.length > 0;
            const hasDateRange = !!when.dateRange?.start && !!when.dateRange?.end;
            if (!hasDailyTime && !hasWeekdays && !hasDateRange) {
              ctx.addIssue({
                code: z.ZodIssueCode.custom,
                message: t('price.schedule.when.atLeastOne'),
                path: ['prices', priceIndex, 'price', 'schedule', 'overrides', overrideIndex, 'when'],
              });
            }
            override.items.forEach((item, itemIndex) => {
              validatePricing(item.pricing, ['prices', priceIndex, 'price', 'schedule', 'overrides', overrideIndex, 'items', itemIndex, 'pricing']);
            });
          });
        }
      });
    });

export interface PriceFormData {
  prices: Array<{
    modelId: string;
    price: z.infer<typeof formModelPriceSchema>;
  }>;
}

export type ChannelModelPriceSnapshot = { id: string; modelId: string; referenceId: string };

export function snapshotChannelModelPrices(prices: ChannelModelPrice[]): ChannelModelPriceSnapshot[] {
  return prices.map(({ id, modelID, referenceID }) => ({ id, modelId: modelID, referenceId: referenceID }));
}

export function sameChannelModelPriceSnapshot(left: readonly ChannelModelPriceSnapshot[], right: readonly ChannelModelPriceSnapshot[]) {
  if (left.length !== right.length) return false;
  const byId = new Map(left.map((row) => [row.id, row]));
  return right.every((row) => {
    const previous = byId.get(row.id);
    return previous?.modelId === row.modelId && previous.referenceId === row.referenceId;
  });
}

export function createEmptyPriceItem(itemCode: (typeof priceItemCodes)[number] = 'prompt_tokens'): PriceFormData['prices'][number]['price']['items'][number] {
  return { itemCode, pricing: { mode: 'usage_per_unit', usagePerUnit: '' } };
}
type PriceFormPricing = PriceFormData['prices'][number]['price']['items'][number]['pricing'];

function trimPriceValue(value: string | number | null | undefined): string | number | null {
  if (value == null) return null;
  if (typeof value === 'number') return value;
  const trimmed = value.trim();
  return trimmed === '' ? null : trimmed;
}

export function buildAvailableModelsByIndex(prices: Array<PriceFormData['prices'][number] | undefined>, supportedModels: string[]) {
  return prices.map((p, currentIndex) => {
    const selectedModels = new Set(prices.map((p, i) => (i !== currentIndex ? p?.modelId : null)).filter(Boolean));

    const available = supportedModels.filter((model) => !selectedModels.has(model));
    if (p?.modelId && !available.includes(p.modelId)) {
      available.push(p.modelId);
    }

    return available;
  });
}

function mapPricingToForm(pricing: Pricing): PriceFormPricing {
  return {
    mode: pricing.mode,
    flatFee: pricing.flatFee?.toString() || '',
    usagePerUnit: pricing.usagePerUnit?.toString() || '',
    usageTiered: pricing.usageTiered
      ? {
          tiers: pricing.usageTiered.tiers.map((t) => ({
            upTo: t.upTo,
            pricePerUnit: t.pricePerUnit.toString(),
          })),
        }
      : null,
  };
}

function mapPriceToForm(price: ModelPrice): PriceFormData['prices'][number]['price'] {
  return {
    items: price.items.map((item) => ({
      itemCode: item.itemCode,
      pricing: mapPricingToForm(item.pricing),
      promptWriteCacheVariants:
        item.promptWriteCacheVariants?.map((v) => ({
          variantCode: v.variantCode,
          pricing: mapPricingToForm(v.pricing),
        })) || [],
    })),
    schedule: price.schedule
      ? {
          timezone: price.schedule.timezone,
          overrides: price.schedule.overrides.map((o) => ({
            name: o.name,
            priority: o.priority,
            when: {
              dailyTime: o.when.dailyTime || null,
              weekdays: o.when.weekdays || null,
              dateRange: o.when.dateRange || null,
            },
            items: o.items.map((item) => ({
              itemCode: item.itemCode,
              pricing: mapPricingToForm(item.pricing),
            })),
          })),
        }
      : null,
  };
}

export function mapServerPricesToFormData(currentPrices: ChannelModelPrice[]): PriceFormData {
  return {
    prices: currentPrices.map((p) => ({
      modelId: p.modelID,
      price: mapPriceToForm(p.price),
    })),
  };
}

export function mapSaveInputsToFormData(inputs: SaveChannelModelPriceInput[]): PriceFormData {
  return {
    prices: inputs.map((p) => ({
      modelId: p.modelId,
      price: mapPriceToForm(p.price),
    })),
  };
}

function mapPricingToSave(pricing: PriceFormPricing): Pricing {
  return {
    mode: pricing.mode,
    flatFee: trimPriceValue(pricing.flatFee),
    usagePerUnit: trimPriceValue(pricing.usagePerUnit),
    usageTiered: pricing.usageTiered
      ? {
          tiers: pricing.usageTiered.tiers.map((t) => ({
            upTo: t.upTo,
            pricePerUnit: t.pricePerUnit.trim(),
          })),
        }
      : null,
  };
}

export function mapFormDataToSaveInputs(data: PriceFormData): SaveChannelModelPriceInput[] {
  return data.prices.map((p) => ({
    modelId: p.modelId,
    price: {
      items: p.price.items.map((item) => ({
        itemCode: item.itemCode,
        pricing: mapPricingToSave(item.pricing),
        promptWriteCacheVariants:
          item.promptWriteCacheVariants?.map((v) => ({
            variantCode: v.variantCode,
            pricing: mapPricingToSave(v.pricing),
          })) || [],
      })),
      schedule: p.price.schedule
        ? {
            timezone: p.price.schedule.timezone,
            overrides: p.price.schedule.overrides.map((o) => ({
              name: o.name,
              priority: o.priority,
              when: {
                dailyTime: o.when.dailyTime || null,
                weekdays: o.when.weekdays?.length ? o.when.weekdays : null,
                dateRange:
                  o.when.dateRange?.start && o.when.dateRange?.end
                    ? { start: o.when.dateRange.start, end: o.when.dateRange.end }
                    : null,
              },
              items: o.items.map((item) => ({
                itemCode: item.itemCode,
                pricing: {
                  mode: item.pricing.mode,
                  // Preserve schedule scalar prices: only base/variant scalar prices are trimmed.
                  flatFee: item.pricing.flatFee || null,
                  usagePerUnit: item.pricing.usagePerUnit || null,
                  usageTiered: item.pricing.usageTiered
                    ? {
                        tiers: item.pricing.usageTiered.tiers.map((t) => ({
                          upTo: t.upTo,
                          pricePerUnit: t.pricePerUnit.trim(),
                        })),
                      }
                    : null,
                },
              })),
            })),
          }
        : null,
    },
  }));
}

export function normalizeProviderKeyFromChannelType(type?: string | null) {
  if (!type) return '';
  const first = type.split('_')[0] || '';
  return first === 'gemini' ? 'google' : first;
}

export function getProviderModelLabel(model: ProviderModel) {
  const name = model.display_name || model.name || '';
  if (!name || name === model.id) return model.id;
  return `${name} (${model.id})`;
}

// One index for the dropdowns, individual cards and bulk fill. Keep reseller
// quotes in their own provider bucket; the reference snapshot uses upstream IDs.
export type PriceCatalogMatch =
  | { kind: 'matched'; model: ProviderModel }
  | { kind: 'missing'; modelId: string }
  | { kind: 'ambiguous'; modelId: string; providerIds: string[] };

export interface ChannelPriceCatalog {
  providers: Map<string, { label: string; models: Map<string, ProviderModel> }>;
  findInProvider(providerId: string, id: string): ProviderModel | undefined;
  matchGlobal(id: string): PriceCatalogMatch;
}

export function matchChannelPriceModel(catalog: ChannelPriceCatalog, modelId: string, explicitProviderId?: string | null): PriceCatalogMatch {
  if (!explicitProviderId) return catalog.matchGlobal(modelId);
  const model = catalog.findInProvider(explicitProviderId, modelId);
  return model ? { kind: 'matched', model } : { kind: 'missing', modelId };
}

// Match upstream IDs independently of the channel transport. Explicit provider
// selection stays provider-specific; automatic matching prefers reference prices.
export function buildChannelPriceCatalog(
  library: ProvidersData,
  references: readonly ModelReferencePrice[] = [],
  issues: readonly { model: string; retained: boolean }[] = []
): ChannelPriceCatalog {
  // A rejected online quote must not reappear through an older bundled price.
  const blocked = new Set<string>();
  for (const issue of issues) {
    if (!issue.retained) blocked.add(issue.model);
  }
  const providers = new Map<string, { label: string; models: Map<string, ProviderModel> }>();
  const candidates = new Map<string, Map<string, ProviderModel[]>>();
  const canonical = new Map<string, ProviderModel>();
  // A saved snapshot is authoritative only when it contains one exact row for
  // an ID. Duplicate snapshot rows are retained as an explicit ambiguity rather
  // than allowing whichever row happened to be visited last to win.
  const referenceRows = new Map<string, { providerId: string; model: ProviderModel }[]>();
  const referenceConflicts = new Map<string, string[]>();
  function modelsFor(providerId: string) {
    let group = providers.get(providerId);
    if (!group) {
      const provider = library.providers[providerId];
      group = { label: provider?.display_name || provider?.name || providerId, models: new Map() };
      providers.set(providerId, group);
    }
    return group.models;
  }
  function add(providerId: string, model: ProviderModel) {
    const group = modelsFor(providerId);
    if (!group.has(model.id)) group.set(model.id, model);
    const byProvider = candidates.get(model.id) ?? new Map<string, ProviderModel[]>();
    const providerModels = byProvider.get(providerId) ?? [];
    providerModels.push(model);
    byProvider.set(providerId, providerModels);
    candidates.set(model.id, byProvider);
  }
  for (const [pid, provider] of Object.entries(library.providers)) {
    for (const model of provider.models ?? []) {
      const cost = model.cost;
      if (blocked.has(model.id) || !cost || !modelHasSupportedContextRates(model) || ![cost.input, cost.output, cost.cache_read, cost.cache_write].some(isQuotedRate)) continue;
      add(pid, model);
    }
  }
  for (const { model: id, provider: pid, ...cost } of references) {
    // A reference row without a finite quote is not a priced candidate. Never
    // turn an incomplete snapshot into an empty/zero-filled draft card.
    if (blocked.has(id) || ![cost.input, cost.output, cost.cache_read, cost.cache_write].some(isQuotedRate)) continue;
    const group = modelsFor(pid);
    const model: ProviderModel = { ...group.get(id), id, cost };
    if (!modelHasSupportedContextRates(model)) continue;
    // References are the provider's saved quote for this exact ID, so they
    // also replace the provider catalog's quote in explicit provider picks.
    group.set(id, model);
    add(pid, model);
    const rows = referenceRows.get(id) ?? [];
    rows.push({ providerId: pid, model });
    referenceRows.set(id, rows);
  }
  for (const [id, rows] of referenceRows) {
    if (rows.length === 1) canonical.set(id, rows[0].model);
    else referenceConflicts.set(id, [...new Set(rows.map(({ providerId }) => providerId))].sort());
  }
  // Some developers publish a rolling API ID (deepseek-flash) and a
  // versioned name (DeepSeek V4.1 Flash). Only link the full, current name
  // in the developer's own namespace. A reseller's family is not evidence.
  const developerQuotes = new Map<string, ProviderModel>();
  for (const providerId of DEVELOPER_IDS) {
    const models = providers.get(providerId)?.models;
    if (!models) continue;
    const prefix = `${providerId}-`;
    const aliases = new Map<string, ProviderModel | null>();
    for (const model of models.values()) {
      if (!model.id.startsWith(prefix) || referenceConflicts.has(model.id)) continue;
      if (!canonical.has(model.id) && candidates.get(model.id)?.get(providerId)?.length !== 1) continue;
      developerQuotes.set(model.id, model);
      const name = model.name?.trim().toLowerCase().replace(/\s+/g, '-');
      if (!name || !name.startsWith(prefix) || !/\d/.test(name) || blocked.has(name) || models.has(name)) continue;
      aliases.set(name, aliases.has(name) ? null : model);
    }
    for (const [id, source] of aliases) {
      if (!source || referenceConflicts.has(id) || canonical.has(id)) continue;
      const quote = { ...source, id };
      developerQuotes.set(id, quote);
      if (candidates.has(id)) models.set(id, quote);
    }
  }
  return {
    providers,
    findInProvider: (providerId, id) => providers.get(providerId)?.models.get(id),
    matchGlobal: (modelId) => {
      const canonicalModel = canonical.get(modelId);
      if (canonicalModel) return { kind: 'matched', model: canonicalModel };
      const referenceConflict = referenceConflicts.get(modelId);
      if (referenceConflict) return { kind: 'ambiguous', modelId, providerIds: referenceConflict };
      const developer = developerQuotes.get(modelId);
      if (developer) return { kind: 'matched', model: developer };
      const matches = candidates.get(modelId);
      if (!matches || matches.size === 0) return { kind: 'missing', modelId };
      // No authoritative match: never pick a reseller by iteration order.
      const providerIds = [...matches.keys()].sort();
      const candidateCount = [...matches.values()].reduce((count, models) => count + models.length, 0);
      if (candidateCount !== 1) return { kind: 'ambiguous', modelId, providerIds };
      return { kind: 'matched', model: matches.get(providerIds[0])![0] };
    },
  };
}

function isQuotedRate(rate: unknown): rate is number {
  return typeof rate === 'number' && Number.isFinite(rate) && rate >= 0;
}

// A tiered quote can be used as a flat price only when the catalog did not
// publish tiers. On an upstream model with an explicit, unsupported tier
// condition, disabling auto-fill is safer than under/over-quoting it.
function modelContextTiers(model: ProviderModel) {
  const cost = model.cost;
  if (!cost) return undefined;
  const tiers = cost.tiers ?? [];
  if (!tiers.length) return cost.context_over_200k ? null : [];
  if (tiers.some((entry) => entry.tier.type !== 'context' ||
      !Number.isSafeInteger(entry.tier.size) || entry.tier.size! <= 0)) return null;
  const ordered = [...tiers].sort((a, b) => a.tier.size! - b.tier.size!);
  if (ordered.some((entry, i) => i > 0 && ordered[i - 1].tier.size === entry.tier.size)) return null;
  return ordered;
}

function modelHasSupportedContextRates(model: ProviderModel) {
  return modelContextTiers(model) !== null;
}

export function isBulkPriceFillEnabled({ loaded, loading, multiplier, modelCount }: {
  loaded: boolean;
  loading: boolean;
  multiplier: number;
  modelCount: number;
}) {
  return loaded && !loading && Number.isFinite(multiplier) && multiplier >= 0 && modelCount > 0;
}

export function canUseReferencePricesWhileProvidersLoad({
  isOwner,
  hasReferences,
  providersLoading,
}: {
  isOwner: boolean;
  hasReferences: boolean;
  providersLoading: boolean;
}) {
  return isOwner && hasReferences && providersLoading;
}
/** Bulk fill matches exact model IDs globally and distinguishes missing from conflicting quotes. */
export function planBulkPriceFill(
  models: readonly string[],
  current: PriceFormData['prices'],
  multiplier: number,
  matchGlobal: (id: string) => PriceCatalogMatch,
) {
  const existing = new Map(current.map((row, i) => [row.modelId, i]));
  const additions: PriceFormData['prices'] = [];
  const updates: Array<{ index: number; items: PriceFormData['prices'][number]['price']['items'] }> = [];
  const missing: string[] = [];
  const ambiguous: Array<{ modelId: string; providerIds: string[] }> = [];
  let unchanged = 0;
  for (const modelId of new Set(models)) {
    const match = matchGlobal(modelId);
    if (match.kind !== 'matched') {
      if (match.kind === 'ambiguous') ambiguous.push({ modelId, providerIds: match.providerIds });
      else missing.push(modelId);
      continue;
    }
    const items = buildItemsFromProviderModel(match.model, multiplier);
    if (!items.length) {
      missing.push(modelId);
      continue;
    }
    const index = existing.get(modelId);
    if (index === undefined) additions.push({ modelId, price: { items } });
    else {
      const kept = current[index].price.items;
      const byCode = new Map(items.map((item) => [item.itemCode, item]));
      const filled = kept.map((old) => {
        const quote = byCode.get(old.itemCode);
        const empty = old.pricing.mode === 'usage_per_unit' ? !old.pricing.usagePerUnit?.trim()
          : old.pricing.mode === 'usage_volume' || old.pricing.mode === 'usage_context'
            ? !old.pricing.usageTiered?.tiers.some((tier) => tier.pricePerUnit.trim())
            : old.pricing.mode === 'flat_fee' && !old.pricing.flatFee?.trim();
        return quote && empty ? { ...old, pricing: quote.pricing } : old;
      });
      const missingItems = items.filter((item) => !kept.some((old) => old.itemCode === item.itemCode));
      if (missingItems.length || filled.some((item, i) => item !== kept[i])) updates.push({ index, items: [...filled, ...missingItems] });
      else unchanged++;
    }
  }
  return { additions, updates, unchanged, missing, ambiguous };
}

export function buildItemsFromProviderModel(model: ProviderModel, multiplier: number = 1): PriceFormData['prices'][number]['price']['items'] {
  const items: PriceFormData['prices'][number]['price']['items'] = [];
  const cost = model.cost;
  if (!cost) return items;
  const contextTiers = modelContextTiers(model);
  if (contextTiers === null) return items;

  const codes = [
    ['prompt_tokens', 'input'],
    ['completion_tokens', 'output'],
    ['prompt_cached_tokens', 'cache_read'],
    ['prompt_write_cached_tokens', 'cache_write'],
  ] as const;
  const format = (value: number) => {
    const scaled = Number((value * multiplier).toPrecision(15));
    const fixed = scaled.toFixed(4);
    return Number(fixed) === scaled ? fixed : String(scaled);
  };

  for (const [itemCode, key] of codes) {
    const rates = [cost[key], ...(contextTiers ?? []).map((tier) => tier[key])];
    // Do not promote the short-context rate when any quoted context band is missing.
    if (!rates.every(isQuotedRate)) continue;
    if (!contextTiers?.length) {
      items.push({ itemCode, pricing: { mode: 'usage_per_unit', usagePerUnit: format(rates[0]!) } });
      continue;
    }
    const tiers = contextTiers.map((tier, i) => ({ upTo: tier.tier.size, pricePerUnit: format(rates[i]!) }));
    items.push({
      itemCode,
      pricing: {
        mode: 'usage_context',
        usageTiered: { tiers: [...tiers, { upTo: null, pricePerUnit: format(rates.at(-1)!) }] },
      },
    });
  }

  return items;
}

export function mergeItemsWithProviderCost(
  currentItems: PriceFormData['prices'][number]['price']['items'],
  model: ProviderModel,
  multiplier: number = 1
): PriceFormData['prices'][number]['price']['items'] {
  const byCode = new Map<(typeof priceItemCodes)[number], PriceFormData['prices'][number]['price']['items'][number]>();
  currentItems.forEach((item) => {
    byCode.set(item.itemCode, item);
  });

  for (const quoted of buildItemsFromProviderModel(model, multiplier)) {
    const existing = byCode.get(quoted.itemCode);
    byCode.set(quoted.itemCode, existing
      ? { ...existing, pricing: { flatFee: '', usageTiered: null, ...quoted.pricing } }
      : quoted);
  }

  return Array.from(byCode.values());
}

