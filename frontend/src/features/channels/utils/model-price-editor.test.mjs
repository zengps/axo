import assert from 'node:assert/strict';
import test from 'node:test';
import {
  canUseReferencePricesWhileProvidersLoad,
  isBulkPriceFillEnabled,
  buildAvailableModelsByIndex,
  buildChannelPriceCatalog,
  buildItemsFromProviderModel,
  createEmptyPriceItem,
  createPriceFormSchema,
  getProviderModelLabel,
  mapFormDataToSaveInputs,
  mapSaveInputsToFormData,
  mapServerPricesToFormData,
  matchChannelPriceModel,
  sameChannelModelPriceSnapshot,
  snapshotChannelModelPrices,
  mergeItemsWithProviderCost,
  normalizeProviderKeyFromChannelType,
  planBulkPriceFill,
} from './model-price-editor.ts';

const t = (key) => key;
const item = (pricing, extra = {}) => ({ itemCode: 'prompt_tokens', pricing, ...extra });
const draft = (items = [item({ mode: 'usage_per_unit', usagePerUnit: '0' })], schedule) => ({
  prices: [{ modelId: 'model-a', price: { items, ...(schedule === undefined ? {} : { schedule }) } }],
});

function issues(data) {
  const parsed = createPriceFormSchema(t).safeParse(data);
  assert.equal(parsed.success, false);
  return parsed.error.issues.map(({ message, path }) => ({ message, path }));
}

test('draft schema retains optional/null fields and strips cache variants from schedule items only', () => {
  const variant = { variantCode: 'five_min', pricing: { mode: 'usage_per_unit', usagePerUnit: '0' } };
  const base = item({ mode: 'usage_per_unit', usagePerUnit: '0', flatFee: null }, { promptWriteCacheVariants: [variant] });
  const schedule = {
    timezone: 'UTC',
    overrides: [{ name: 'weekend', priority: 1, when: { weekdays: [6, 7] }, items: [base] }],
  };
  const parsed = createPriceFormSchema(t).parse(draft([base], schedule));
  assert.deepEqual(parsed.prices[0].price.items, [base]);
  assert.deepEqual(parsed.prices[0].price.schedule.overrides[0].items, [item(base.pricing)]);
  assert.equal(Object.hasOwn(parsed.prices[0].price.items[0].pricing, 'usageTiered'), false);
  assert.deepEqual(createPriceFormSchema(t).parse(draft([base], null)).prices[0].price.schedule, null);
  assert.equal(Object.hasOwn(createPriceFormSchema(t).parse(draft()).prices[0].price, 'schedule'), false);
  assert.equal(createPriceFormSchema(t).safeParse(draft([item({ mode: 'usage_per_unit', usagePerUnit: 0 })])).success, false);
});

test('validation keeps the duplicate/variant/pricing issue paths and their order', () => {
  const pricing = { mode: 'usage_per_unit', usagePerUnit: ' ' };
  assert.deepEqual(issues(draft([
    item(pricing, { promptWriteCacheVariants: [
      { variantCode: 'five_min', pricing: { mode: 'flat_fee', flatFee: '' } },
      { variantCode: 'five_min', pricing: { mode: 'usage_per_unit', usagePerUnit: '0' } },
    ] }),
    item({ mode: 'usage_per_unit', usagePerUnit: '0' }),
  ])), [
    { message: 'price.duplicateItemCode', path: ['prices', 0, 'price', 'items', 0, 'itemCode'] },
    { message: 'price.duplicateItemCode', path: ['prices', 0, 'price', 'items', 1, 'itemCode'] },
    { message: 'price.duplicateVariantCode', path: ['prices', 0, 'price', 'items', 0, 'promptWriteCacheVariants', 0, 'variantCode'] },
    { message: 'price.duplicateVariantCode', path: ['prices', 0, 'price', 'items', 0, 'promptWriteCacheVariants', 1, 'variantCode'] },
    { message: 'price.validation.priceRequired', path: ['prices', 0, 'price', 'items', 0, 'pricing', 'usagePerUnit'] },
    { message: 'price.validation.priceRequired', path: ['prices', 0, 'price', 'items', 0, 'promptWriteCacheVariants', 0, 'pricing', 'flatFee'] },
  ]);
});

test('tier validation preserves finite intermediate tiers, open final tier and required prices', () => {
  for (const mode of ['usage_tiered', 'usage_volume', 'usage_context']) {
    assert.deepEqual(issues(draft([item({ mode, usageTiered: { tiers: [] } })])), [
      { message: 'price.validation.priceRequired', path: ['prices', 0, 'price', 'items', 0, 'pricing', 'usageTiered'] },
    ]);
    const pricing = { mode, usageTiered: { tiers: [
      { upTo: null, pricePerUnit: '' },
      { upTo: 100, pricePerUnit: '1' },
    ] } };
    assert.deepEqual(issues(draft([item(pricing)])), [
      { message: 'price.validation.priceRequired', path: ['prices', 0, 'price', 'items', 0, 'pricing', 'usageTiered', 'tiers', 0, 'pricePerUnit'] },
      { message: 'price.validation.priceRequired', path: ['prices', 0, 'price', 'items', 0, 'pricing', 'usageTiered', 'tiers', 0, 'upTo'] },
      { message: 'price.validation.priceRequired', path: ['prices', 0, 'price', 'items', 0, 'pricing', 'usageTiered', 'tiers', 1, 'upTo'] },
    ]);
    assert.equal(createPriceFormSchema(t).safeParse(draft([item({ mode, usageTiered: { tiers: [
      { upTo: 100, pricePerUnit: '1' },
      { upTo: null, pricePerUnit: '2' },
    ] } })])).success, true);
  }
});

test('schedule validation requires entered prices while retaining conditions and explicit zero', () => {
  assert.deepEqual(issues(draft(undefined, { timezone: 'UTC', overrides: [] })), [
    { message: 'price.schedule.validation.overridesRequired', path: ['prices', 0, 'price', 'schedule', 'overrides'] },
  ]);
  const schedule = {
    timezone: 'UTC',
    overrides: [{ name: 'override', priority: 0, when: {}, items: [item({ mode: 'flat_fee', flatFee: '' })] }],
  };
  assert.deepEqual(issues(draft(undefined, schedule)), [
    { message: 'price.schedule.when.atLeastOne', path: ['prices', 0, 'price', 'schedule', 'overrides', 0, 'when'] },
    { message: 'price.validation.priceRequired', path: ['prices', 0, 'price', 'schedule', 'overrides', 0, 'items', 0, 'pricing', 'flatFee'] },
  ]);
  schedule.overrides[0].when.dailyTime = { start: '', end: '' };
  schedule.overrides[0].items[0].pricing.flatFee = '0';
  assert.equal(createPriceFormSchema(t).safeParse(draft(undefined, schedule)).success, true);
  assert.deepEqual(issues({ prices: [{ modelId: '', price: { items: [] } }] }), [
    { message: 'price.validation.modelRequired', path: ['prices', 0, 'modelId'] },
  ]);
});

test('server/import mapping shares numeric/string pricing conversion without mutating source values', () => {
  const when = { dailyTime: { start: '08:00', end: '12:00' }, weekdays: [], dateRange: null };
  const price = {
    items: [item({ mode: 'usage_tiered', flatFee: 0, usagePerUnit: null, usageTiered: { tiers: [
      { upTo: 100, pricePerUnit: 0 }, { upTo: null, pricePerUnit: ' 2.000 ' },
    ] } }, { promptWriteCacheVariants: [
      { variantCode: 'one_hour', pricing: { mode: 'flat_fee', flatFee: 0, usagePerUnit: ' 1 ' } },
    ] })],
    schedule: { timezone: 'Asia/Shanghai', overrides: [
      { name: 'morning', priority: 2, when, items: [item({ mode: 'usage_per_unit', usagePerUnit: 0 })] },
    ] },
  };
  const before = structuredClone(price);
  const mapped = mapServerPricesToFormData([{ id: 'price-1', modelID: 'model-a', price }]);
  assert.deepEqual(mapped, mapSaveInputsToFormData([{ modelId: 'model-a', price }]));
  assert.deepEqual(mapped.prices[0].price.items[0].pricing, {
    mode: 'usage_tiered', flatFee: '0', usagePerUnit: '', usageTiered: { tiers: [
      { upTo: 100, pricePerUnit: '0' }, { upTo: null, pricePerUnit: ' 2.000 ' },
    ] },
  });
  assert.deepEqual(mapped.prices[0].price.items[0].promptWriteCacheVariants[0].pricing, {
    mode: 'flat_fee', flatFee: '0', usagePerUnit: ' 1 ', usageTiered: null,
  });
  assert.equal(mapped.prices[0].price.schedule.overrides[0].when.dailyTime, when.dailyTime);
  assert.equal(mapped.prices[0].price.schedule.overrides[0].when.weekdays, when.weekdays);
  assert.deepEqual(price, before);
  assert.deepEqual(mapSaveInputsToFormData([{ modelId: 'model-a', price: { items: [item({ mode: 'flat_fee' })] } }]), {
    prices: [{ modelId: 'model-a', price: { items: [item({ mode: 'flat_fee', flatFee: '', usagePerUnit: '', usageTiered: null }, { promptWriteCacheVariants: [] })], schedule: null } }],
  });
});

test('save payload trims base/variant scalars but preserves schedule scalars, nulls and conditions', () => {
  const tiered = { tiers: [{ upTo: null, pricePerUnit: ' 0.2500 ' }] };
  const base = item({ mode: 'usage_tiered', flatFee: '   ', usagePerUnit: ' 1.5000 ', usageTiered: tiered }, {
    promptWriteCacheVariants: [{ variantCode: 'five_min', pricing: { mode: 'flat_fee', flatFee: ' 0 ', usagePerUnit: '', usageTiered: null } }],
  });
  const when = { dailyTime: { start: '08:00', end: '12:00' }, weekdays: [], dateRange: { start: '', end: '2026-11-27' } };
  const schedule = { timezone: 'UTC', overrides: [{
    name: 'morning', priority: 1, when,
    items: [item({ mode: 'usage_tiered', flatFee: '   ', usagePerUnit: ' 2 ', usageTiered: tiered })],
  }] };
  const input = draft([base], schedule);
  const before = structuredClone(input);
  const saved = mapFormDataToSaveInputs(input);
  assert.deepEqual(saved, [{ modelId: 'model-a', price: {
    items: [item({ mode: 'usage_tiered', flatFee: null, usagePerUnit: '1.5000', usageTiered: { tiers: [{ upTo: null, pricePerUnit: '0.2500' }] } }, {
      promptWriteCacheVariants: [{ variantCode: 'five_min', pricing: { mode: 'flat_fee', flatFee: '0', usagePerUnit: null, usageTiered: null } }],
    })],
    schedule: { timezone: 'UTC', overrides: [{
      name: 'morning', priority: 1,
      when: { dailyTime: when.dailyTime, weekdays: null, dateRange: null },
      items: [item({ mode: 'usage_tiered', flatFee: '   ', usagePerUnit: ' 2 ', usageTiered: { tiers: [{ upTo: null, pricePerUnit: '0.2500' }] } })],
    }] },
  } }]);
  assert.equal(saved[0].price.schedule.overrides[0].when.dailyTime, when.dailyTime);
  assert.deepEqual(input, before);
  assert.deepEqual(mapFormDataToSaveInputs(draft()), [{ modelId: 'model-a', price: {
    items: [item({ mode: 'usage_per_unit', flatFee: null, usagePerUnit: '0', usageTiered: null }, { promptWriteCacheVariants: [] })],
    schedule: null,
  } }]);
});

test('available model lists retain source order, selected unsupported IDs and duplicate-index semantics', () => {
  const models = ['model-a', 'model-b', 'model-c'];
  const prices = [
    { modelId: 'model-b', price: { items: [] } },
    { modelId: 'legacy-model', price: { items: [] } },
    { modelId: 'model-b', price: { items: [] } },
    undefined,
  ];
  assert.deepEqual(buildAvailableModelsByIndex(prices, models), [
    ['model-a', 'model-c', 'model-b'],
    ['model-a', 'model-c', 'legacy-model'],
    ['model-a', 'model-c', 'model-b'],
    ['model-a', 'model-c'],
  ]);
  assert.deepEqual(models, ['model-a', 'model-b', 'model-c']);
});

test('owners can match a loaded reference snapshot while the supplemental provider catalog is pending', () => {
  const modelId = 'gpt-6.3-astra';
  const reference = [{ model: modelId, provider: 'openai', input: 8, output: 40,
    tiers: [{ input: 16, output: 60, tier: { type: 'context', size: 272000 } }] }];
  const staleFallback = { providers: { openai: { models: [
    { id: modelId, cost: { input: 999, output: 999 } },
    { id: 'stale-only', cost: { input: 999, output: 999 } },
  ] } } };
  const pending = true;
  const referenceOnly = canUseReferencePricesWhileProvidersLoad({ isOwner: true, hasReferences: true, providersLoading: pending });
  assert.equal(referenceOnly, true);
  assert.equal(canUseReferencePricesWhileProvidersLoad({ isOwner: false, hasReferences: true, providersLoading: pending }), false);
  assert.equal(canUseReferencePricesWhileProvidersLoad({ isOwner: true, hasReferences: false, providersLoading: pending }), false);
  const catalog = buildChannelPriceCatalog(referenceOnly ? { providers: {} } : staleFallback, reference);
  assert.equal(catalog.matchGlobal(modelId).model.cost.input, 8);
  assert.equal(catalog.matchGlobal('stale-only').kind, 'missing');
  const filled = planBulkPriceFill([modelId, 'stale-only'], [], 1, catalog.matchGlobal);
  assert.equal(filled.additions[0].modelId, modelId);
  assert.equal(filled.additions[0].price.items[0].pricing.mode, 'usage_context');
  assert.deepEqual(filled.missing, ['stale-only']);
});

test('provider costs preserve explicit zeros, scale prices once and retain unquoted items and variants', () => {
  const model = { id: 'model-a', cost: { input: 1.25, output: 0, cache_read: 0.5, cache_write: 2 } };
  assert.deepEqual(buildItemsFromProviderModel(model, 2), [
    item({ mode: 'usage_per_unit', usagePerUnit: '2.5000' }),
    { itemCode: 'completion_tokens', pricing: { mode: 'usage_per_unit', usagePerUnit: '0.0000' } },
    { itemCode: 'prompt_cached_tokens', pricing: { mode: 'usage_per_unit', usagePerUnit: '1.0000' } },
    { itemCode: 'prompt_write_cached_tokens', pricing: { mode: 'usage_per_unit', usagePerUnit: '4.0000' } },
  ]);
  assert.deepEqual(buildItemsFromProviderModel({ id: 'empty' }), []);
  assert.equal(buildItemsFromProviderModel({ id: 'micro', cost: { input: 0.00002 } }, 1.5)[0].pricing.usagePerUnit, '0.00003');
  const variants = [{ variantCode: 'five_min', pricing: { mode: 'flat_fee', flatFee: '3' } }];
  const untouched = { itemCode: 'prompt_cached_tokens', pricing: { mode: 'flat_fee', flatFee: '4' } };
  const original = [
    { itemCode: 'prompt_write_cached_tokens', pricing: { mode: 'flat_fee', flatFee: '1' }, promptWriteCacheVariants: variants },
    untouched,
  ];
  const before = structuredClone(original);
  const merged = mergeItemsWithProviderCost(original, { id: 'model-a', cost: { input: 1.25, cache_write: 2 } }, 2);
  assert.deepEqual(merged, [
    { ...original[0], pricing: { mode: 'usage_per_unit', usagePerUnit: '4.0000', flatFee: '', usageTiered: null } },
    untouched,
    item({ mode: 'usage_per_unit', usagePerUnit: '2.5000' }),
  ]);
  assert.equal(merged[0].promptWriteCacheVariants, variants);
  assert.equal(merged[1], untouched);
  assert.deepEqual(original, before);
});

test('price picker and matching share exact upstream IDs and distinguish developer from reseller quotes', () => {
  const old = { id: 'gemini-4-carbon', display_name: 'Carbon', cost: { input: 99, cache_write: 88 } };
  const reseller = { id: old.id, cost: { input: 5, output: 20 } };
  const library = { providers: { reseller: { models: [reseller] }, google: { name: 'Google', models: [old, { id: 'no-price' }] } } };
  const reference = [{ model: old.id, provider: 'google', input: 2, output: 10, cache_read: 0.1 },
    { model: 'gemini-4-neon', provider: 'google', input: 3, output: 15, cache_read: 0.15 }];
  const catalog = buildChannelPriceCatalog(library, reference);
  assert.equal(normalizeProviderKeyFromChannelType('gemini'), 'google');
  assert.equal(normalizeProviderKeyFromChannelType('openai_responses'), 'openai');
  assert.equal(normalizeProviderKeyFromChannelType(null), '');
  assert.deepEqual([...catalog.providers.get('google').models.keys()], [old.id, 'gemini-4-neon']);
  const matchedReference = catalog.matchGlobal(old.id);
  assert.equal(matchedReference.kind, 'matched');
  assert.equal(getProviderModelLabel(matchedReference.model), 'Carbon (gemini-4-carbon)');
  assert.deepEqual(matchedReference.model.cost, { input: 2, output: 10, cache_read: 0.1 });
  assert.equal(catalog.findInProvider('reseller', old.id), reseller);
  assert.equal(catalog.matchGlobal('mm').kind, 'missing');
  assert.equal(catalog.matchGlobal('gemini-4-carbon-high').kind, 'missing');
  assert.equal(catalog.findInProvider('google', 'no-price'), undefined);
  assert.equal(buildChannelPriceCatalog(library).findInProvider('google', old.id), old);
});
test('global bulk matching ignores transport provider and rejects ambiguous IDs', () => {
  const shared = { id: 'deepseek-v4.1-flash', cost: { input: 0.15, output: 0.6 } };
  const catalog = buildChannelPriceCatalog({ providers: { deepseek: { models: [shared] }, anthropic: { models: [] } } });
  assert.deepEqual(catalog.matchGlobal(shared.id), { kind: 'matched', model: shared });
  const ambiguous = buildChannelPriceCatalog({ providers: { a: { models: [shared] }, b: { models: [{ ...shared, cost: { input: 9, output: 9 } }] } } });
  assert.deepEqual(ambiguous.matchGlobal(shared.id), { kind: 'ambiguous', modelId: shared.id, providerIds: ['a', 'b'] });
  const missing = buildChannelPriceCatalog({ providers: {} }).matchGlobal(shared.id);
  assert.deepEqual(missing, { kind: 'missing', modelId: shared.id });
});

test('LinkAI uses the versioned developer name and saves the channel ID, not a reseller rate or the rolling ID', () => {
  const id = 'deepseek-v4.1-flash';
  const rolling = { id: 'deepseek-flash', name: 'DeepSeek V4.1 Flash', cost: { input: 0.3, output: 1.2 } };
  const reseller = { id, cost: { input: 7, output: 9 } };
  const library = { providers: {
    other: { models: [reseller] }, plan: { models: [{ id, cost: { input: 0, output: 0 } }] },
    deepseek: { models: [rolling, { id: 'deepseek-v4-flash', name: 'DeepSeek V4 Flash', cost: { input: 5 } }] },
  } };
  const ref = { model: rolling.id, provider: 'deepseek', input: 0.15, output: 0.6, cache_read: 0.003 };
  const catalog = buildChannelPriceCatalog(library, [ref]);
  const { additions } = planBulkPriceFill([id], [], 1, catalog.matchGlobal);
  const [saved] = mapFormDataToSaveInputs({ prices: additions });
  assert.equal(saved.modelId, id);
  assert.deepEqual(saved.price.items.map((row) => Number(row.pricing.usagePerUnit)), [0.15, 0.6, 0.003]);
  assert.equal(matchChannelPriceModel(catalog, id).model.id, id);
  assert.equal(matchChannelPriceModel(catalog, id, 'other').model, reseller);
  assert.equal(matchChannelPriceModel(catalog, id, 'deepseek').model.cost.input, 0.15);
  const duplicate = { ...rolling, id: 'deepseek-second-flash', cost: { input: 12 } };
  const conflicting = { providers: { ...library.providers, deepseek: { models: [rolling, duplicate] } } };
  assert.equal(buildChannelPriceCatalog(conflicting, [ref]).matchGlobal(id).kind, 'ambiguous');
  assert.equal(catalog.matchGlobal(`${id}-1214`).kind, 'missing');
  assert.equal(buildChannelPriceCatalog(library).matchGlobal(id).model.cost.input, 0.3);
  assert.equal(buildChannelPriceCatalog(library, [ref], [{ model: id, retained: false }]).matchGlobal(id).kind, 'missing');
  assert.equal(buildChannelPriceCatalog(library, [ref], [{ model: rolling.id, retained: false }]).matchGlobal(id).kind, 'ambiguous');
  rolling.name = 'DeepSeek V4.2 Flash';
  assert.equal(buildChannelPriceCatalog(library, [ref]).matchGlobal(id).kind, 'ambiguous');
  const unrelated = { providers: { other: { models: [{ id: 'other-flash', name: 'Other V4.1 Flash', cost: { input: 5 } }] } } };
  assert.equal(buildChannelPriceCatalog(unrelated).matchGlobal('other-v4.1-flash').kind, 'missing');
  const exact = { id, cost: { input: 0.2, output: 0.8 } };
  library.providers.deepseek.models.push(exact);
  assert.equal(buildChannelPriceCatalog(library).matchGlobal(id).model, exact);
});

test('reference rows take precedence over catalog candidates and duplicate reference IDs stay ambiguous', () => {
  const modelId = 'canonical-model';
  const catalog = buildChannelPriceCatalog({ providers: {
    a: { models: [{ id: modelId, cost: { input: 100 } }] },
    b: { models: [{ id: modelId, cost: { input: 200 } }] },
  } }, [{ model: modelId, provider: 'a', input: 3, output: 4 }]);
  assert.deepEqual(catalog.matchGlobal(modelId), {
    kind: 'matched',
    model: { id: modelId, cost: { input: 3, output: 4 } },
  });
  assert.deepEqual(catalog.findInProvider('a', modelId).cost, { input: 3, output: 4 });

  const duplicate = buildChannelPriceCatalog({ providers: {} }, [
    { model: modelId, provider: 'a', input: 3, output: 4 },
    { model: modelId, provider: 'b', input: 3, output: 4 },
  ]);
  assert.deepEqual(duplicate.matchGlobal(modelId), { kind: 'ambiguous', modelId, providerIds: ['a', 'b'] });
});

test('reference rows with no quoted rate are ignored instead of creating zero-priced items', () => {
  const catalog = buildChannelPriceCatalog({ providers: {} }, [{ model: 'unpriced', provider: 'a', input: undefined, output: undefined }]);
  assert.deepEqual(catalog.matchGlobal('unpriced'), { kind: 'missing', modelId: 'unpriced' });
  assert.deepEqual(planBulkPriceFill(['unpriced'], [], 1, catalog.matchGlobal), {
    additions: [], updates: [], unchanged: 0, missing: ['unpriced'], ambiguous: [],
  });
});

test('bulk fill matches exact IDs globally across transport providers and preserves custom items', () => {
  const reference = [
    { model: 'gemini-4-carbon', provider: 'google', input: 2, output: 10, cache_read: 0.1 },
    { model: 'gemini-4-neon', provider: 'google', input: 3, output: 15, cache_read: 0 },
    { model: 'deepseek-v4.1-flash', provider: 'deepseek', input: 0.15, output: 0.6 },
  ];
  const { matchGlobal } = buildChannelPriceCatalog({ providers: {} }, reference);
  const models = ['gemini-4-carbon', 'gemini-4-neon', 'gemini-4-neon', 'deepseek-v4.1-flash', 'mm'];
  const empty = planBulkPriceFill(models, [], 2, matchGlobal);
  assert.deepEqual(empty.missing, ['mm']);
  const saves = mapFormDataToSaveInputs({ prices: empty.additions });
  assert.deepEqual(saves.map((r) => [r.modelId, ...r.price.items.map((x) => [x.itemCode, x.pricing.usagePerUnit])]), [
    ['gemini-4-carbon', ['prompt_tokens','4.0000'], ['completion_tokens','20.0000'], ['prompt_cached_tokens','0.2000']],
    ['gemini-4-neon', ['prompt_tokens','6.0000'], ['completion_tokens','30.0000'], ['prompt_cached_tokens','0.0000']],
    ['deepseek-v4.1-flash', ['prompt_tokens','0.3000'], ['completion_tokens','1.2000']],
  ]);
  const carbon = empty.additions[0];
  const custom = item({ mode: 'flat_fee', flatFee: '99' });
  const edited = { ...carbon, price: { ...carbon.price, items: [custom] } };
  const draft = [edited, empty.additions[1]];
  const partial = planBulkPriceFill(models, draft, 2, matchGlobal);
  assert.deepEqual(partial.additions, [{ modelId: 'deepseek-v4.1-flash', price: { items: [item({ mode: 'usage_per_unit', usagePerUnit: '0.3000' }), { itemCode: 'completion_tokens', pricing: { mode: 'usage_per_unit', usagePerUnit: '1.2000' } }] } }]);
  assert.deepEqual(partial.updates, [{ index: 0, items: [custom, ...carbon.price.items.slice(1)] }]);
  assert.equal(partial.unchanged, 1);
  assert.deepEqual(edited.price.items, [custom]);
});

test('global price fill stops on conflicting provider quotes and reports truly missing IDs', () => {
  const modelId = 'shared-model';
  const catalog = buildChannelPriceCatalog({ providers: {
    deepseek: { models: [{ id: modelId, cost: { input: 1 } }] },
    anthropic: { models: [{ id: modelId, cost: { input: 2 } }] },
  } });
  const result = planBulkPriceFill([modelId, 'unknown-model'], [], 1, catalog.matchGlobal);
  assert.deepEqual(result.additions, []);
  assert.deepEqual(result.missing, ['unknown-model']);
  assert.deepEqual(result.ambiguous, [{ modelId, providerIds: ['anthropic', 'deepseek'] }]);
});

test('new empty rates remain invalid, explicit zero survives matching and saving', () => {
  const empty = createEmptyPriceItem();
  assert.equal(empty.pricing.usagePerUnit, '');
  assert.equal(createPriceFormSchema(t).safeParse(draft([empty])).success, false);
  const catalog = buildChannelPriceCatalog({ providers: { deepseek: { models: [{ id: 'model-a', cost: { input: 1, output: 2 } }] } } });
  const filled = planBulkPriceFill(['model-a'], draft([empty]).prices, 1, catalog.matchGlobal);
  assert.equal(filled.updates[0].items[0].pricing.usagePerUnit, '1.0000');
  const zero = item({ mode: 'usage_per_unit', usagePerUnit: '0' });
  const deliberate = draft([zero]);
  const matched = planBulkPriceFill(['model-a'], deliberate.prices, 1, catalog.matchGlobal);
  assert.equal(matched.updates[0].items[0], zero);
  assert.equal(createPriceFormSchema(t).safeParse(deliberate).success, true);
  assert.equal(mapFormDataToSaveInputs(deliberate)[0].price.items[0].pricing.usagePerUnit, '0');
});

test('card and bulk matching require unique exact IDs unless provider is explicit', () => {
  const unique = { id: 'deepseek-model', cost: { input: 1 } };
  const shared = { id: 'shared', cost: { input: 2 } };
  const catalog = buildChannelPriceCatalog({ providers: {
    deepseek: { models: [unique, shared] }, anthropic: { models: [{ ...shared, cost: { input: 3 } }] },
  } });
  assert.deepEqual(matchChannelPriceModel(catalog, unique.id), catalog.matchGlobal(unique.id));
  assert.equal(matchChannelPriceModel(catalog, shared.id).kind, 'ambiguous');
  assert.equal(matchChannelPriceModel(catalog, 'no-price').kind, 'missing');
  assert.equal(matchChannelPriceModel(catalog, shared.id, 'anthropic').model.cost.input, 3);
  assert.equal(matchChannelPriceModel(catalog, unique.id, 'anthropic').kind, 'missing');
  assert.equal(createPriceFormSchema(t).safeParse({ prices: [{ modelId: shared.id, price: { items: [createEmptyPriceItem()] } }] }).success, false);
});


test('a rejected reference cannot silently fall back to a stale bundled rate', () => {
  const id = 'gpt-conflict';
  const library = { providers: { openai: { models: [{ id, cost: { input: 1, output: 2 } }] } } };
  const blocked = buildChannelPriceCatalog(library, [], [{ model: id, retained: false }]);
  assert.equal(blocked.matchGlobal(id).kind, 'missing');
  assert.equal(blocked.findInProvider('openai', id), undefined);
  assert.deepEqual(planBulkPriceFill([id], [], 1, blocked.matchGlobal).additions, []);
  const kept = buildChannelPriceCatalog(library, [{ model: id, provider: 'openai', input: 8, output: 40 }], [{ model: id, retained: true }]);
  assert.equal(kept.matchGlobal(id).model.cost.input, 8);
});

test('exact context bands survive matching, manual replacement, and channel price round trips', () => {
  const model = { id: 'gpt-6.3-astra', cost: {
    input: 8, output: 40, cache_read: 0.4, cache_write: 10,
    tiers: [{ input: 16, output: 60, cache_read: 0.8, cache_write: 20,
      tier: { type: 'context', size: 272000 } }],
  } };
  const items = buildItemsFromProviderModel(model, 1.25);
  assert.deepEqual(items.map(({ itemCode, pricing }) => [itemCode, pricing]), [
    ['prompt_tokens', { mode: 'usage_context', usageTiered: { tiers: [
      { upTo: 272000, pricePerUnit: '10.0000' }, { upTo: null, pricePerUnit: '20.0000' },
    ] } }],
    ['completion_tokens', { mode: 'usage_context', usageTiered: { tiers: [
      { upTo: 272000, pricePerUnit: '50.0000' }, { upTo: null, pricePerUnit: '75.0000' },
    ] } }],
    ['prompt_cached_tokens', { mode: 'usage_context', usageTiered: { tiers: [
      { upTo: 272000, pricePerUnit: '0.5000' }, { upTo: null, pricePerUnit: '1.0000' },
    ] } }],
    ['prompt_write_cached_tokens', { mode: 'usage_context', usageTiered: { tiers: [
      { upTo: 272000, pricePerUnit: '12.5000' }, { upTo: null, pricePerUnit: '25.0000' },
    ] } }],
  ]);
  const catalog = buildChannelPriceCatalog({ providers: { openai: { models: [model] } } });
  const result = planBulkPriceFill([model.id], [], 1, catalog.matchGlobal);
  assert.equal(result.additions[0].modelId, model.id);
  const serverInput = mapFormDataToSaveInputs({ prices: result.additions });
  assert.equal(serverInput[0].price.items[0].pricing.mode, 'usage_context');
  assert.deepEqual(mapFormDataToSaveInputs(mapSaveInputsToFormData(serverInput)), serverInput);
  const replaced = mergeItemsWithProviderCost([createEmptyPriceItem()], model, 1.25);
  assert.deepEqual(mapFormDataToSaveInputs(draft(replaced)), mapFormDataToSaveInputs(draft(items)));
  assert.equal(createPriceFormSchema(t).safeParse(draft(replaced)).success, true);
  const legacy = item({ mode: 'usage_volume', usageTiered: { tiers: [{ upTo: null, pricePerUnit: '0' }] } });
  const preserved = planBulkPriceFill([model.id], [{ modelId: model.id, price: { items: [legacy] } }], 1, catalog.matchGlobal);
  assert.equal(preserved.updates[0].items[0], legacy);
  assert.equal(createPriceFormSchema(t).safeParse({ prices: result.additions }).success, true);
  assert.equal(serverInput[0].price.items[0].pricing.usageTiered.tiers[0].upTo, 272000);
  assert.equal(serverInput[0].price.items[0].pricing.usageTiered.tiers[1].upTo, null);
});

test('bulk price fill never flattens incomplete, unknown, or ambiguous context tiers', () => {
  const incomplete = { id: 'incomplete-band', cost: { input: 8, output: 40, cache_read: 0.4, tiers: [
    { input: 16, output: 60, tier: { type: 'context', size: 272000 } },
  ] } };
  assert.deepEqual(buildItemsFromProviderModel(incomplete).map((r) => r.itemCode), ['prompt_tokens', 'completion_tokens']);
  const unknown = { id: 'unknown-band', cost: { input: 8, output: 40, context_over_200k: { input: 16, output: 60 } } };
  assert.deepEqual(buildItemsFromProviderModel(unknown), []);
  assert.equal(buildChannelPriceCatalog({ providers: { openai: { models: [unknown] } } }).matchGlobal(unknown.id).kind, 'missing');
  const outputTiered = { id: 'output-priced', cost: { input: 8, output: 40, tiers: [
    { input: 10, output: 60, tier: { type: 'output', size: 272000 } },
  ] } };
  assert.deepEqual(buildItemsFromProviderModel(outputTiered), []);
  const duplicate = { id: 'duplicate-boundary', cost: { input: 8, output: 40, tiers: [
    { input: 16, output: 60, tier: { type: 'context', size: 272000 } },
    { input: 16, output: 60, tier: { type: 'context', size: 272000 } },
  ] } };
  assert.deepEqual(buildItemsFromProviderModel(duplicate), []);
});

test('price snapshots compare full groups and revisions independent of row order', () => {
  const prices = [{ id: 'A', modelID: 'a', referenceID: 'a-v1' }, { id: 'B', modelID: 'b', referenceID: 'b-v1' }];
  const baseline = snapshotChannelModelPrices(prices);
  assert.equal(sameChannelModelPriceSnapshot(baseline, snapshotChannelModelPrices([...prices].reverse())), true);
  assert.equal(sameChannelModelPriceSnapshot(baseline, snapshotChannelModelPrices(prices.slice(0, 1))), false);
  assert.equal(sameChannelModelPriceSnapshot(baseline.slice(0, 1), baseline), false);
  assert.equal(sameChannelModelPriceSnapshot(baseline, snapshotChannelModelPrices([{ ...prices[0], referenceID: 'a-v2' }, prices[1]])), false);
  assert.equal(sameChannelModelPriceSnapshot([], []), true);
});

test('high-precision multipliers such as 0.117 scale tiered and flat quotes without truncation', () => {
  assert.equal(isBulkPriceFillEnabled({ loaded: true, loading: false, multiplier: 0.117, modelCount: 1 }), true);
  assert.equal(isBulkPriceFillEnabled({ loaded: true, loading: false, multiplier: 0.1175, modelCount: 1 }), true);
  const catalog = buildChannelPriceCatalog({ providers: {} }, [
    {
      model: 'gpt-6.3-astra',
      provider: 'openai',
      input: 8,
      output: 40,
      cache_read: 0.8,
      tiers: [{ input: 16, output: 60, cache_read: 1.6, tier: { type: 'context', size: 272000 } }],
    },
    { model: 'fine-flat', provider: 'openai', input: 1.25, output: 5 },
  ]);
  const filled = planBulkPriceFill(['gpt-6.3-astra', 'fine-flat'], [], 0.117, catalog.matchGlobal);
  assert.equal(createPriceFormSchema(t).safeParse({ prices: filled.additions }).success, true);
  const saved = mapFormDataToSaveInputs({ prices: filled.additions });
  assert.deepEqual(saved[0].price.items[0].pricing.usageTiered.tiers, [
    { upTo: 272000, pricePerUnit: '0.9360' },
    { upTo: null, pricePerUnit: '1.8720' },
  ]);
  assert.deepEqual(saved[0].price.items[1].pricing.usageTiered.tiers, [
    { upTo: 272000, pricePerUnit: '4.6800' },
    { upTo: null, pricePerUnit: '7.0200' },
  ]);
  assert.deepEqual(saved[0].price.items[2].pricing.usageTiered.tiers, [
    { upTo: 272000, pricePerUnit: '0.0936' },
    { upTo: null, pricePerUnit: '0.1872' },
  ]);
  assert.equal(saved[1].price.items[0].pricing.usagePerUnit, '0.14625');
  assert.equal(saved[1].price.items[1].pricing.usagePerUnit, '0.5850');
});
