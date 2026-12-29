import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { z } from 'zod';
import { useFieldArray, useForm, useWatch } from 'react-hook-form';
import { zodResolver } from '@hookform/resolvers/zod';
import { useVirtualizer } from '@tanstack/react-virtual';
import { IconDownload, IconPlus, IconUpload } from '@tabler/icons-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { AutoCompleteSelect } from '@/components/auto-complete-select';
import { Button } from '@/components/ui/button';
import { Card, CardContent } from '@/components/ui/card';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Form, FormLabel } from '@/components/ui/form';
import { Input } from '@/components/ui/input';
import { type ProviderModel } from '@/features/models/data/providers.schema';
import { useProvidersData } from '@/features/models/data/providers';
import { useReferencePriceCatalog } from '@/features/system/data/reference-prices';
import { useGeneralSettings } from '@/features/system/data/system';
import { useSelectedProjectId } from '@/stores/projectStore';
import { useChannels } from '../context/channels-context';
import { useChannelModelPrices, useSaveChannelModelPrices } from '../data/channels';
import { saveChannelModelPriceInputSchema, type SaveChannelModelPriceInput } from '../data/schema';
import {
  buildAvailableModelsByIndex,
  buildChannelPriceCatalog,
  buildItemsFromProviderModel,
  createPriceFormSchema,
  createEmptyPriceItem,
  getProviderModelLabel,
  mergeItemsWithProviderCost,
  mapFormDataToSaveInputs,
  mapSaveInputsToFormData,
  mapServerPricesToFormData,
  matchChannelPriceModel,
  sameChannelModelPriceSnapshot,
  snapshotChannelModelPrices,
  normalizeProviderKeyFromChannelType,
  isBulkPriceFillEnabled,
  canUseReferencePricesWhileProvidersLoad,
  planBulkPriceFill,
  priceItemCodes,
  promptWriteCacheVariantCodes,
  type PriceFormData,
  type ChannelModelPriceSnapshot,
} from '../utils/model-price-editor';
import { ChannelModelPriceCard } from './channel-model-price-card';

type PriceDraft = {
  data: PriceFormData;
  baselineData: PriceFormData;
  baseline: ChannelModelPriceSnapshot[];
  stale: boolean;
};

export function ChannelsModelPriceDialog({ detailsReady = true }: { detailsReady?: boolean }) {
  const { t } = useTranslation();
  const { open, setOpen, currentRow } = useChannels();
  const { data: settings } = useGeneralSettings();
  const isOpen = open === 'price' && detailsReady;
  const projectId = useSelectedProjectId();
  const pricesQuery = useChannelModelPrices(isOpen ? currentRow?.id ?? '' : '', projectId);
  const { data: currentPrices, isLoading } = pricesQuery;
  const sessionKey = isOpen && currentRow ? JSON.stringify([projectId, currentRow.id]) : '';
  const sessionRef = useRef({ key: sessionKey, channelId: currentRow?.id ?? '', open: isOpen });
  if (sessionRef.current.key !== sessionKey || sessionRef.current.open !== isOpen) {
    sessionRef.current = { key: sessionKey, channelId: currentRow?.id ?? '', open: isOpen };
  }
  const draftsRef = useRef(new Map<string, PriceDraft>());
  const activeDraftRef = useRef<{ key: string; draft: PriceDraft } | null>(null);
  const [readySession, setReadySession] = useState<object | null>(null);
  const [draftStale, setDraftStale] = useState(false);
  const draftReady = Boolean(sessionKey) && readySession === sessionRef.current;
  const savePrices = useSaveChannelModelPrices();
  const [dialogContent, setDialogContent] = useState<HTMLDivElement | null>(null);

  const formSchema = useMemo(() => createPriceFormSchema(t), [t]);
  const form = useForm<PriceFormData>({
    resolver: zodResolver(formSchema),
    mode: 'onChange',
    defaultValues: {
      prices: [],
    },
  });

  const { control, getValues, reset, setValue, clearErrors } = form;

  const { fields, append, remove } = useFieldArray({
    control,
    name: 'prices',
  });

  const priceListRef = useRef<HTMLDivElement>(null);
  const rowVirtualizer = useVirtualizer({
    count: fields.length,
    getScrollElement: () => priceListRef.current,
    estimateSize: () => 300,
    overscan: 6,
    getItemKey: (index) => fields[index]?.id ?? index,
  });

  // Appended cards must scroll into view only AFTER fields render (virtualizer count
  // updates), otherwise scrollToIndex clamps to the previous last card.
  const pendingScrollToNewCardRef = useRef(false);
  useEffect(() => {
    if (pendingScrollToNewCardRef.current && fields.length > 0) {
      pendingScrollToNewCardRef.current = false;
      rowVirtualizer.scrollToIndex(fields.length - 1, { align: 'auto' });
    }
  }, [fields.length, rowVirtualizer]);

  const supportedModels = useMemo(() => currentRow?.supportedModels || [], [currentRow?.supportedModels]);
  const watchedPrices = useWatch({
    control,
    name: 'prices',
    // deep-equal guard: identical values (e.g. deleting an empty card) must not
    // trigger re-renders of the dialog or invalidate the availableModels cache.
    compute: (value) => value,
  });
  // Cache per-card available model lists by (selected modelIds, supportedModels) signature.
  // Editing a price field or deleting an empty card changes `watchedPrices` but not the
  // signature, so the memoized arrays keep their references and every ChannelModelPriceCard memo holds.
  const availableModelsCache = useRef<{ key: string; value: string[][] }>({ key: '', value: [] });
  const availableModelsByIndex = useMemo(() => {
    const key = `${(watchedPrices || []).map((p) => p?.modelId || '').join('\u0000')}\u0001${supportedModels.join('\u0000')}`;
    if (availableModelsCache.current.key === key) return availableModelsCache.current.value;
    const value = buildAvailableModelsByIndex(watchedPrices || [], supportedModels);
    availableModelsCache.current = { key, value };
    return value;
  }, [supportedModels, watchedPrices]);

  const providers = useProvidersData();
  const { catalog: reference, isOwner } = useReferencePriceCatalog(isOpen);
  const snapshot = isOwner ? reference.data : undefined;
  const providersLoading = providers.isPlaceholderData && providers.isFetching;
  const useReferenceOnlyCatalog = canUseReferencePricesWhileProvidersLoad({
    isOwner,
    hasReferences: Boolean(snapshot?.prices.length),
    providersLoading,
  });
  const priceCatalog = useMemo(
    () => buildChannelPriceCatalog(
      useReferenceOnlyCatalog ? { providers: {} } : providers.data,
      snapshot?.prices,
      snapshot?.issues
    ),
    [providers.data, snapshot, useReferenceOnlyCatalog]
  );
  // A snapshot can fill exact IDs immediately. Versioned names may still
  // need the developer's live catalog entry before we can resolve them.
  const loadingCatalog = (isOwner && reference.isPending) ||
    (providersLoading && (!useReferenceOnlyCatalog || supportedModels.some((id) => priceCatalog.matchGlobal(id).kind === 'missing')));
  const providerOptions = useMemo(() => Array.from(priceCatalog.providers, ([value, { label }]) => ({ value, label })), [priceCatalog]);

  const defaultProviderId = normalizeProviderKeyFromChannelType(currentRow?.type);
  const [providerChoice, setProviderChoice] = useState<string | null>(null);
  const selectedProviderId = providerChoice ?? (priceCatalog.providers.has(defaultProviderId) ? defaultProviderId : '');
  const [selectedModelId, setSelectedModelId] = useState('');
  const [multiplierText, setMultiplierText] = useState('1');
  const multiplier = multiplierText.trim() ? Number(multiplierText) : NaN;
  const canEdit = draftReady && !savePrices.isPending;
  const canBulkFill = isBulkPriceFillEnabled({ loaded: canEdit, loading: loadingCatalog, multiplier, modelCount: supportedModels.length });
  const canFill = canEdit && !loadingCatalog && Number.isFinite(multiplier) && multiplier >= 0;

  useEffect(() => {
    setProviderChoice(null);
    setSelectedModelId('');
    setMultiplierText('1');
  }, [sessionKey]);

  const providerModelOptions = useMemo(() => {
    const group = priceCatalog.providers.get(selectedProviderId);
    return group ? Array.from(group.models.values(), (model) => ({ value: model.id, label: getProviderModelLabel(model) })) : [];
  }, [priceCatalog, selectedProviderId]);

  useEffect(() => {
    const previous = activeDraftRef.current;
    if (previous) previous.draft.data = getValues();
    activeDraftRef.current = null;
    setReadySession(null);
    setDraftStale(false);
    if (!sessionKey) return;

    const session = sessionRef.current;
    const saved = draftsRef.current.get(sessionKey);
    if (saved) {
      reset(saved.data);
      activeDraftRef.current = { key: sessionKey, draft: saved };
      setDraftStale(saved.stale);
    } else reset({ prices: [] });

    // Always use this opening's server read, never React Query's cached array.
    void pricesQuery.refetch({ cancelRefetch: false }).then((result) => {
      if (sessionRef.current !== session || !result.isSuccess || !result.data) return;
      const baseline = snapshotChannelModelPrices(result.data);
      const serverData = mapServerPricesToFormData(result.data);
      if (saved && JSON.stringify(saved.data) !== JSON.stringify(saved.baselineData)) {
        saved.stale ||= !sameChannelModelPriceSnapshot(saved.baseline, baseline);
        setDraftStale(saved.stale);
      } else {
        const draft = { data: serverData, baselineData: serverData, baseline, stale: false };
        draftsRef.current.set(sessionKey, draft);
        activeDraftRef.current = { key: sessionKey, draft };
        reset(serverData);
        setDraftStale(false);
      }
      setReadySession(session);
    });
  }, [sessionKey, getValues, reset, pricesQuery.refetch]);

  useEffect(() => {
    const active = activeDraftRef.current;
    if (!draftReady || !active || !currentPrices || pricesQuery.isFetching || pricesQuery.isError) return;
    const baseline = snapshotChannelModelPrices(currentPrices);
    if (sameChannelModelPriceSnapshot(active.draft.baseline, baseline)) return;
    if (JSON.stringify(getValues()) !== JSON.stringify(active.draft.baselineData)) {
      active.draft.stale = true;
      setDraftStale(true);
    } else {
      const data = mapServerPricesToFormData(currentPrices);
      active.draft = { data, baselineData: data, baseline, stale: false };
      draftsRef.current.set(active.key, active.draft);
      reset(data);
      setDraftStale(false);
    }
  }, [draftReady, currentPrices, pricesQuery.isFetching, pricesQuery.isError, getValues, reset]);

  const fileInputRef = useRef<HTMLInputElement>(null);

  const handleClose = useCallback(() => {
    sessionRef.current = { key: '', channelId: '', open: false };
    setOpen(null);
  }, [setOpen]);

  const reloadPrices = useCallback(async () => {
    const active = activeDraftRef.current;
    if (active && JSON.stringify(getValues()) !== JSON.stringify(active.draft.baselineData) && !window.confirm(t('price.reloadConfirm'))) return;
    const session = { ...sessionRef.current };
    sessionRef.current = session;
    setReadySession(null);
    const result = await pricesQuery.refetch();
    if (sessionRef.current !== session || !result.isSuccess || !result.data) return;
    const data = mapServerPricesToFormData(result.data);
    const draft = { data, baselineData: data, baseline: snapshotChannelModelPrices(result.data), stale: false };
    draftsRef.current.set(session.key, draft);
    activeDraftRef.current = { key: session.key, draft };
    reset(data);
    setDraftStale(false);
    setReadySession(session);
  }, [getValues, pricesQuery.refetch, reset, t]);

  const handleExport = useCallback(() => {
    if (!currentRow || !currentPrices || currentPrices.length === 0) {
      toast.error(t('price.export.empty'));
      return;
    }

    const payload = currentPrices.map((p) => ({
      modelId: p.modelID,
      price: p.price,
    }));
    const blob = new Blob([`${JSON.stringify(payload, null, 2)}\n`], { type: 'application/json' });
    const url = URL.createObjectURL(blob);
    const anchor = document.createElement('a');
    const safeName = currentRow.name.trim().replace(/[^\p{L}\p{N}._-]+/gu, '-').replace(/^-+|-+$/g, '') || 'channel';
    anchor.href = url;
    anchor.download = `${safeName}-model-prices.json`;
    document.body.appendChild(anchor);
    anchor.click();
    anchor.remove();
    URL.revokeObjectURL(url);
    toast.success(t('price.export.success', { name: currentRow.name }));
  }, [currentPrices, currentRow, t]);

  const handleImportFile = useCallback(
    async (file: File | undefined) => {
      if (!file) return;

      // Capture the session object before the async file read, and compare by
      // reference afterwards: any close/reopen/channel switch replaces the
      // object (even with identical values), which invalidates stale imports.
      const startedSession = sessionRef.current;
      if (!draftReady || !startedSession.open || !startedSession.channelId) return;
      if (file.size > 1024 * 1024) {
        toast.error(t('price.import.fileTooLarge'));
        return;
      }

      let raw: string;
      try {
        raw = await file.text();
      } catch {
        toast.error(t('price.import.invalidFile'));
        return;
      }

      // Discard the import if the dialog closed, reopened, or the channel
      // switched while the file was being read, so stale data never lands in
      // another channel or a fresh session.
      if (sessionRef.current !== startedSession) return;

      let parsed: SaveChannelModelPriceInput[];
      try {
        parsed = z.array(saveChannelModelPriceInputSchema).min(1).parse(JSON.parse(raw));
      } catch {
        toast.error(t('price.import.invalidFile'));
        return;
      }

      // Reject duplicate model IDs up front: the backend refuses them at save time.
      const seen = new Set<string>();
      for (const p of parsed) {
        if (seen.has(p.modelId)) {
          toast.error(t('price.import.duplicateModel', { modelId: p.modelId }));
          return;
        }
        seen.add(p.modelId);
      }

      // Skip models the channel does not support, so no unusable pricing records can be persisted.
      const supported = new Set(currentRow?.supportedModels || []);
      const filtered = parsed.filter((p) => supported.has(p.modelId));
      const skipped = parsed.length - filtered.length;
      if (filtered.length === 0) {
        toast.error(t('price.import.noSupportedModels'));
        return;
      }

      reset(mapSaveInputsToFormData(filtered));
      rowVirtualizer.scrollToIndex(0, { align: 'start' });
      if (skipped > 0) {
        toast.success(t('price.import.successSkipped', { count: filtered.length, skipped }));
      } else {
        toast.success(t('price.import.success', { count: filtered.length }));
      }
    },
    [currentRow, draftReady, reset, rowVirtualizer, t]
  );

  const onSubmitError = useCallback(
    (errors: Record<string, any>) => {
      // Virtualized list: the first invalid card may be outside the rendered range,
      // so scroll it into view before surfacing the error message.
      const priceErrors = errors?.prices;
      if (Array.isArray(priceErrors)) {
        const firstIndex = priceErrors.findIndex(
          (e) => e && typeof e === 'object' && Object.keys(e).length > 0
        );
        if (firstIndex >= 0) {
          rowVirtualizer.scrollToIndex(firstIndex, { align: 'start' });
        }
      }
      const messages: string[] = [];
      const collectErrors = (obj: any, path: string = '') => {
        if (!obj) return;
        if (obj.message && typeof obj.message === 'string') {
          messages.push(obj.message);
        }
        for (const key of Object.keys(obj)) {
          if (key === 'message' || key === 'type' || key === 'ref') continue;
          const val = obj[key];
          if (val && typeof val === 'object') {
            collectErrors(val, path ? `${path}.${key}` : key);
          }
        }
      };
      collectErrors(errors);
      if (messages.length > 0) {
        toast.error(messages[0]);
      }
    },
    [rowVirtualizer]
  );

  const onSubmit = useCallback(
    async (data: PriceFormData) => {
      const session = sessionRef.current;
      const active = activeDraftRef.current;
      if (!currentRow || !draftReady || !active || active.key !== session.key) return;
      if (draftStale || active.draft.stale || pricesQuery.isError) {
        toast.error(t('price.stale'));
        return;
      }

      try {
        const input = mapFormDataToSaveInputs(data);

        await savePrices.mutateAsync({
          channelId: currentRow.id,
          projectId,
          expectedPrices: active.draft.baseline,
          input,
        });
        if (sessionRef.current === session) {
          draftsRef.current.delete(session.key);
          activeDraftRef.current = null;
          handleClose();
        }
      } catch (error) {
        if (error instanceof Error && error.message.includes('CHANNEL_MODEL_PRICES_STALE')) {
          active.draft.stale = true;
          if (sessionRef.current === session) setDraftStale(true);
        }
      }
    },
    [currentRow, draftReady, draftStale, pricesQuery.isError, projectId, handleClose, savePrices, t]
  );

  const addPrice = useCallback(() => {
    // New card is appended at the end; scroll into view once it renders.
    pendingScrollToNewCardRef.current = true;
    append({
      modelId: '',
      price: {
        items: [createEmptyPriceItem()],
      },
    });
  }, [append]);

  const removePrice = useCallback((index: number) => remove(index), [remove]);

  const applyProviderModelToIndex = useCallback(
    (priceIndex: number, providerModel: ProviderModel) => {
      const currentItems = getValues(`prices.${priceIndex}.price.items`) || [];
      const merged = mergeItemsWithProviderCost(currentItems, providerModel, multiplier);
      setValue(`prices.${priceIndex}.price.items`, merged, { shouldDirty: true, shouldValidate: true });
    },
    [getValues, setValue, multiplier]
  );

  const applyProviderModelById = useCallback(
    (modelId: string, providerId?: string) => {
      if (!canFill) return;
      const match = matchChannelPriceModel(priceCatalog, modelId, providerId);
      if (match.kind !== 'matched') {
        toast.error(match.kind === 'ambiguous'
          ? t('price.apply.ambiguous', { modelId, providers: match.providerIds.join(', '), defaultValue: `Ambiguous quotes for ${modelId}: ${match.providerIds.join(', ')}` })
          : t('price.apply.notFound', { modelId }));
        return;
      }
      const model = match.model;

      const prices = getValues('prices') || [];
      const existingIndex = prices.findIndex((p) => p?.modelId === modelId);
      if (existingIndex >= 0) {
        applyProviderModelToIndex(existingIndex, model);
        toast.success(t('price.apply.applied', { modelId }));
        return;
      }

      pendingScrollToNewCardRef.current = true;
      append({ modelId, price: { items: buildItemsFromProviderModel(model, multiplier) } });
      toast.success(t('price.apply.added', { modelId }));
    },
    [append, applyProviderModelToIndex, canFill, getValues, priceCatalog, t, multiplier]
  );

  const onModelSelected = useCallback(
    (priceIndex: number, modelId: string) => {
      if (!modelId || !canEdit) return false;
      const row = getValues(`prices.${priceIndex}`);
      const { price } = row;
      const hasRates = price.items.some(
        ({ pricing, promptWriteCacheVariants }) =>
          pricing.flatFee?.trim() ||
          pricing.usagePerUnit?.trim() ||
          pricing.usageTiered?.tiers.some(({ pricePerUnit }) => pricePerUnit.trim()) ||
          promptWriteCacheVariants?.length
      );
      // Changing the model moves the existing quote. Only an empty quote can be filled automatically.
      if (price.schedule || hasRates || !canFill) return true;
      const match = matchChannelPriceModel(priceCatalog, modelId, providerChoice);
      if (match.kind !== 'matched') {
        toast.warning(match.kind === 'ambiguous'
          ? t('price.apply.ambiguous', { modelId, providers: match.providerIds.join(', ') })
          : t('price.apply.notFound', { modelId }));
        return true;
      }
      const { updates } = planBulkPriceFill([modelId], [{ ...row, modelId }], multiplier, () => match);
      if (updates[0]) {
        setValue(`prices.${priceIndex}.price.items`, updates[0].items, { shouldDirty: true, shouldValidate: true });
      }
      toast.success(t('price.apply.applied', { modelId }));
      return true;
    },
    [canEdit, canFill, getValues, multiplier, priceCatalog, providerChoice, setValue, t]
  );

  const fillSupportedModels = () => {
    if (!canBulkFill) return;
    const { additions, updates, unchanged, missing, ambiguous } = planBulkPriceFill(
      supportedModels,
      getValues('prices') ?? [],
      multiplier,
      priceCatalog.matchGlobal,
    );
    for (const { index, items } of updates) {
      setValue(`prices.${index}.price.items`, items, { shouldDirty: true, shouldValidate: true });
    }
    if (additions.length) {
      pendingScrollToNewCardRef.current = true;
      append(additions);
    }
    if (additions.length || updates.length || unchanged) {
      toast.success(t('price.apply.bulkSuccess', { applied: updates.length, added: additions.length, unchanged }));
    }
    if (ambiguous.length) {
      const models = ambiguous.slice(0, 5).map(({ modelId, providerIds }) => `${modelId} (${providerIds.join(', ')})`).join(', ');
      toast.warning(t('price.apply.bulkAmbiguous', { ambiguous: ambiguous.length, models, defaultValue: `${ambiguous.length} models have ambiguous quotes: ${models}` }));
    }
    if (missing.length) {
      const models = missing.slice(0, 5).join(', ') + (missing.length > 5 ? '…' : '');
      toast.warning(t('price.apply.bulkMissed', { missed: missing.length, models }));
    }
  };

  const addItem = useCallback(
    (index: number) => {
      const currentItems = getValues(`prices.${index}.price.items`);
      const existingCodes = new Set(currentItems.map((item) => item.itemCode));
      const nextCode = priceItemCodes.find((code) => !existingCodes.has(code));

      if (nextCode) {
        setValue(`prices.${index}.price.items`, [
          ...currentItems,
          createEmptyPriceItem(nextCode),
        ]);
      }
    },
    [getValues, setValue]
  );

  const removeItem = useCallback(
    (priceIndex: number, itemIndex: number) => {
      const currentItems = getValues(`prices.${priceIndex}.price.items`);
      if (currentItems.length > 1) {
        // Clear all itemCode errors for this price before removal to avoid stale index errors
        currentItems.forEach((_, i) => {
          clearErrors(`prices.${priceIndex}.price.items.${i}.itemCode`);
        });
        setValue(
          `prices.${priceIndex}.price.items`,
          currentItems.filter((_, i) => i !== itemIndex)
        );
      }
    },
    [clearErrors, getValues, setValue]
  );

  const addVariant = useCallback(
    (priceIndex: number, itemIndex: number) => {
      const currentVariants = getValues(`prices.${priceIndex}.price.items.${itemIndex}.promptWriteCacheVariants`) || [];

      const existingCodes = new Set((currentVariants as Array<{ variantCode?: string }>).map((v) => v.variantCode).filter(Boolean));
      const nextCode = promptWriteCacheVariantCodes.find((code) => !existingCodes.has(code));
      if (!nextCode) return;

      setValue(`prices.${priceIndex}.price.items.${itemIndex}.promptWriteCacheVariants`, [
        ...currentVariants,
        {
          variantCode: nextCode,
          pricing: { mode: 'usage_per_unit', usagePerUnit: '' },
        },
      ]);
    },
    [getValues, setValue]
  );

  const removeVariant = useCallback(
    (priceIndex: number, itemIndex: number, variantIndex: number) => {
      const currentVariants = getValues(`prices.${priceIndex}.price.items.${itemIndex}.promptWriteCacheVariants`) || [];
      // Clear all variantCode errors for this item before removal to avoid stale index errors
      currentVariants.forEach((_, i) => {
        clearErrors(`prices.${priceIndex}.price.items.${itemIndex}.promptWriteCacheVariants.${i}.variantCode`);
      });
      setValue(
        `prices.${priceIndex}.price.items.${itemIndex}.promptWriteCacheVariants`,
        currentVariants.filter((_, i) => i !== variantIndex)
      );
    },
    [clearErrors, getValues, setValue]
  );

  const duplicatePrice = useCallback(
    (index: number) => {
      const priceData = getValues(`prices.${index}.price`);
      // New card is appended at the end; scroll into view once it renders.
      pendingScrollToNewCardRef.current = true;
      append({
        modelId: '',
        price: structuredClone(priceData),
      });
      toast.success(t('common.success.duplicated'));
    },
    [getValues, append, t]
  );

  return (
    <Dialog open={isOpen} onOpenChange={handleClose}>
      <DialogContent
        ref={setDialogContent}
        className='flex h-[85vh] max-h-[800px] flex-col overflow-hidden sm:max-w-4xl'
      >
        <DialogHeader>
          <DialogTitle>{t('price.title')}</DialogTitle>
          <DialogDescription>
            {t('price.description', { name: currentRow?.name })} {t('price.draftHint')}
          </DialogDescription>
        </DialogHeader>

        <Form {...form}>
          <form onSubmit={(event) => {
            const session = sessionRef.current;
            void form.handleSubmit((data) => {
              if (sessionRef.current === session) return onSubmit(data);
            }, onSubmitError)(event);
          }} className='flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden'>
            {(draftStale || pricesQuery.isError || !draftReady) && (
              <div role='alert' className='mb-3 shrink-0 text-sm'>
                {t(draftStale ? 'price.stale' : pricesQuery.isError ? 'price.loadUnavailable' : 'price.loadingFresh')}
                {(draftStale || pricesQuery.isError) && (
                  <Button type='button' variant='link' onClick={() => void reloadPrices()} disabled={pricesQuery.isFetching || savePrices.isPending}>
                    {t('price.reload')}
                  </Button>
                )}
              </div>
            )}
            <fieldset disabled={!canEdit} className='flex min-h-0 flex-1 flex-col overflow-hidden'>
            <Card className='mb-4 max-h-[15vh] shrink-0 overflow-y-auto md:max-h-none md:overflow-visible'>
              <CardContent className='pt-0 md:pt-4'>
                <div className='mb-3 text-xs text-muted-foreground'>
                  {t('price.apply.usdHint')}
                </div>
                {isOwner && reference.isError && (
                  <p role='alert' className='mb-3 text-sm'>
                    {t('price.apply.referenceUnavailable')}{' '}
                    <Button type='button' variant='link' size='sm' onClick={() => void reference.refetch()}>{t('common.refresh')}</Button>
                  </p>
                )}
                <div className='grid grid-cols-1 gap-3 md:grid-cols-[minmax(0,1fr)_minmax(0,2fr)_80px_auto] md:items-end'>
                  <div className='min-w-0'>
                    <FormLabel className='text-sm'>{t('price.apply.provider')}</FormLabel>
                    <AutoCompleteSelect
                      selectedValue={selectedProviderId}
                      onSelectedValueChange={(value) => {
                        setProviderChoice(value);
                        setSelectedModelId('');
                      }}
                      items={providerOptions}
                      placeholder={t('price.apply.providerPlaceholder')}
                      emptyMessage={t('price.apply.empty')}
                      portalContainer={dialogContent}
                      inputClassName='h-8'
                    />
                  </div>
                  <div className='min-w-0'>
                    <FormLabel className='text-sm'>{t('price.apply.model')}</FormLabel>
                    <AutoCompleteSelect
                      selectedValue={selectedModelId}
                      onSelectedValueChange={(value) => {
                        setSelectedModelId(value);
                        if (value) applyProviderModelById(value, providerChoice ?? undefined);
                      }}
                      items={providerModelOptions}
                      isLoading={loadingCatalog || !currentPrices}
                      placeholder={t('price.apply.modelPlaceholder')}
                      emptyMessage={t('price.apply.empty')}
                      portalContainer={dialogContent}
                      inputClassName='h-8'
                    />
                  </div>
                  <div className='min-w-0'>
                    <FormLabel className='text-sm'>{t('price.apply.multiplier')}</FormLabel>
                    <Input
                      type='number'
                      value={multiplierText}
                      onChange={(e) => setMultiplierText(e.target.value)}
                      className='h-8'
                      step='any'
                      min='0'
                    />
                  </div>
                  <div className='flex gap-2'>
                    <Button
                      type='button'
                      variant='outline'
                      data-testid='channel-price-match'
                      onClick={fillSupportedModels}
                      disabled={!canBulkFill}
                      title={t('price.apply.bulk')}
                    >
                      {t('price.apply.bulk')}
                    </Button>
                  </div>
                </div>
              </CardContent>
            </Card>
            <div ref={priceListRef} className='min-h-0 min-w-0 flex-1 overflow-y-auto overflow-x-hidden pt-4 pr-4'>
              {fields.length === 0 && currentPrices && !isLoading && (
                <div className='text-muted-foreground flex flex-col items-center justify-center py-12'>
                  <p>{t('price.noPrices')}</p>
                </div>
              )}
              <div style={{ height: rowVirtualizer.getTotalSize(), position: 'relative' }}>
                {rowVirtualizer.getVirtualItems().map((vi) => {
                  const index = vi.index;
                  const field = fields[index];
                  if (!field) return null;
                  return (
                    <div
                      key={vi.key}
                      data-index={index}
                      ref={rowVirtualizer.measureElement}
                      className='absolute top-0 left-0 w-full pb-4'
                      style={{ transform: `translateY(${vi.start}px)` }}
                    >
                      <ChannelModelPriceCard
                        availableModels={availableModelsByIndex[index] || supportedModels}
                        control={control}
                        t={t}
                        priceIndex={index}
                        currencyCode={settings?.currencyCode}
                        defaultTimezone={settings?.timezone || 'UTC'}
                        onAddItem={addItem}
                        onModelSelected={onModelSelected}
                        onDuplicatePrice={duplicatePrice}
                        onRemoveItem={removeItem}
                        onRemovePrice={removePrice}
                        onAddVariant={addVariant}
                        onRemoveVariant={removeVariant}
                      />
                    </div>
                  );
                })}
              </div>
            </div>
            </fieldset>

            <DialogFooter className='mt-6 shrink-0 gap-2 sm:justify-between'>
              <div className='flex flex-wrap items-center gap-2'>
                <Button type='button' variant='outline' onClick={addPrice} disabled={!canEdit}>
                  <IconPlus className='mr-2 h-4 w-4' />
                  {t('price.addPrice')}
                </Button>
                <Button type='button' variant='outline' onClick={handleExport} disabled={!currentPrices}>
                  <IconDownload className='mr-2 h-4 w-4' />
                  {t('price.export.button')}
                </Button>
                <Button
                  type='button'
                  variant='outline'
                  onClick={() => fileInputRef.current?.click()}
                  disabled={!canEdit}
                  title={!canEdit ? t('price.import.disabledLoading') : undefined}
                >
                  <IconUpload className='mr-2 h-4 w-4' />
                  {t('price.import.button')}
                </Button>
                <input
                  ref={fileInputRef}
                  className='hidden'
                  type='file'
                  accept='.json,application/json'
                  onChange={(event) => {
                    const file = event.target.files?.[0];
                    event.target.value = '';
                    void handleImportFile(file);
                  }}
                />
              </div>
              <div className='flex gap-2'>
                <Button type='button' variant='ghost' onClick={handleClose}>
                  {t('common.buttons.cancel')}
                </Button>
                <Button type='submit' disabled={!draftReady || draftStale || pricesQuery.isError || pricesQuery.isFetching || savePrices.isPending}>
                  {t('common.buttons.save')}
                </Button>
              </div>
            </DialogFooter>
          </form>
        </Form>
      </DialogContent>
    </Dialog>
  );
}
