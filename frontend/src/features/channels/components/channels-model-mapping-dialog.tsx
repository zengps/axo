import { useEffect, useMemo, useState, useCallback } from 'react';
import type { KeyboardEvent } from 'react';
import { useForm } from 'react-hook-form';
import { Plus, X, Lightbulb, List } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Checkbox } from '@/components/ui/checkbox';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Form, FormControl, FormField, FormItem } from '@/components/ui/form';
import { Input } from '@/components/ui/input';
import { Select, SelectContent, SelectItem, SelectSeparator, SelectTrigger, SelectValue } from '@/components/ui/select';
import { TagsAutocompleteInput } from '@/components/ui/tags-autocomplete-input';
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '@/components/ui/tooltip';
import { callNames } from '../data/call-names';
import { useChannelCallNameSources, useUpdateChannelSettings } from '../data/channels';
import type { Channel, ModelMapping } from '../data/schema';
import { mappingIssue, mappingPatch, mappingValues, modelOptions, unusedAliases, type MappingValues } from '../utils/model-selection';

interface Props {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  currentRow: Channel;
}

function TargetSelect({ value, options, onChange }: { value: string; options: string[]; onChange: (model: string) => void }) {
  const { t } = useTranslation();
  const label = t('channels.dialogs.settings.modelMapping.targetModel');
  const missing = !!value && !options.includes(value);
  return (
    <Select value={value} disabled={!options.length} onValueChange={(next) => { if (options.includes(next)) onChange(next); }}>
      <SelectTrigger className='min-w-0 w-full' aria-label={label} aria-invalid={missing} data-testid='model-mapping-target-picker'>
        <SelectValue placeholder={label}><span className='truncate' title={value}>{value}</span></SelectValue>
      </SelectTrigger>
      <SelectContent align='start' className='w-[var(--radix-select-trigger-width)] min-w-0'>
        {options.map((model) => (
          <SelectItem key={model} value={model} className='[&>span:last-child]:min-w-0'>
            <span className='truncate' title={model}>{model}</span>
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

const extractAliasFromModelPath = (modelPath: string): string => {
  if (!modelPath) {
    return '';
  }
  const segments = modelPath.split('/');
  return segments[segments.length - 1]?.trim() ?? '';
};

const extractAllPrefixes = (models: string[]): string[] => {
  if (!models || models.length === 0) {
    return [];
  }

  const prefixes = new Set<string>();
  models.forEach((model) => {
    const segments = model.split('/');
    for (let i = 1; i < segments.length; i++) {
      const prefix = segments.slice(0, i).join('/');
      if (prefix) {
        prefixes.add(prefix);
      }
    }
  });

  return Array.from(prefixes).sort();
};

function AliasInput({ value, onChange, options, autoFocus }: {
  value: string;
  onChange: (value: string) => void;
  options: string[];
  autoFocus?: boolean;
}) {
  const { t } = useTranslation();
  const label = t('channels.dialogs.settings.modelMapping.originalModel');
  const [manualInput, setManualInput] = useState(false);

  if (manualInput) {
    const listLabel = t('channels.dialogs.settings.modelMapping.selectExistingAlias');
    return (
      <div className='flex min-w-0 flex-1 items-center gap-2'>
        <Input
          aria-label={label}
          placeholder={label}
          autoFocus
          value={value}
          onChange={(e) => onChange(e.target.value)}
          className='flex-1'
          data-testid='model-mapping-alias-input'
        />
        <Button
          type='button'
          variant='outline'
          size='icon'
          aria-label={listLabel}
          title={listLabel}
          onClick={() => setManualInput(false)}
          data-testid='model-mapping-alias-select-toggle'
        >
          <List />
        </Button>
      </div>
    );
  }

  // A custom value belongs on the trigger, not in the list of known aliases.
  let manualOption = '__manual__';
  while (manualOption === value || options.includes(manualOption)) manualOption += '_';

  return (
    <Select
      value={value}
      onValueChange={(next) => {
        if (next === manualOption) setManualInput(true);
        else if (options.includes(next)) onChange(next);
      }}
    >
      <SelectTrigger autoFocus={autoFocus} aria-label={label} className='w-full min-w-0' data-testid='model-mapping-alias-picker'>
        <SelectValue placeholder={label}><span className='truncate' title={value}>{value}</span></SelectValue>
      </SelectTrigger>
      <SelectContent align='start' className='w-[var(--radix-select-trigger-width)] min-w-0'>
        <SelectItem value={manualOption} data-testid='model-mapping-alias-manual-option'>
          {t('channels.dialogs.settings.modelMapping.manualInput')}
        </SelectItem>
        {options.length > 0 && <SelectSeparator />}
        {options.map((name) => (
          <SelectItem key={name} value={name} className='[&>span:last-child]:min-w-0'>
            <span className='truncate' title={name}>{name}</span>
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

export function ChannelsModelMappingDialog({ open, onOpenChange, currentRow }: Props) {
  const { t } = useTranslation();
  const updateChannel = useUpdateChannelSettings();
  const [initialValues, setInitialValues] = useState(() => mappingValues(currentRow));
  const form = useForm<MappingValues>({ defaultValues: initialValues });
  const modelMappings = form.watch('modelMappings');
  const [newMapping, setNewMapping] = useState({ from: '', to: '' });
  const [editingIndex, setEditingIndex] = useState<number | null>(null);
  const [editingDraft, setEditingDraft] = useState<ModelMapping | null>(null);
  const [editingError, setEditingError] = useState<string | null>(null);
  const sources = useChannelCallNameSources(open);
  const aliasDirectory = useMemo(() => sources.isSuccess
    ? callNames(sources.data.filter((row) => row.id !== currentRow.id), []) : [], [sources.isSuccess, sources.data, currentRow.id]);
  const aliases = useMemo(() => unusedAliases(aliasDirectory, modelMappings), [aliasDirectory, modelMappings]);
  const targets = useMemo(() => modelOptions(currentRow.supportedModels), [currentRow.supportedModels]);
  const prefixSuggestions = useMemo(() => extractAllPrefixes(targets), [targets]);
  const [addError, setAddError] = useState<string | null>(null);

  const handleAutoExtractAllPrefixes = useCallback(() => {
    if (prefixSuggestions.length === 0) {
      toast.warning(
        t('channels.dialogs.settings.autoTrimedModelPrefixes.noPrefixesFound', {
          defaultValue: 'No prefixes found in supported models',
        })
      );
      return;
    }

    const currentPrefixes = form.getValues('autoTrimedModelPrefixes') || [];
    const currentPrefixesSet = new Set(currentPrefixes);
    const newPrefixes = prefixSuggestions.filter((prefix) => !currentPrefixesSet.has(prefix));

    if (newPrefixes.length === 0) {
      toast.warning(
        t('channels.dialogs.settings.autoTrimedModelPrefixes.allPrefixesAlreadyAdded', {
          defaultValue: 'All prefixes have already been added',
        })
      );
      return;
    }

    form.setValue('autoTrimedModelPrefixes', [...currentPrefixes, ...newPrefixes]);
    toast.success(
      t('channels.dialogs.settings.autoTrimedModelPrefixes.prefixesAdded', {
        count: newPrefixes.length,
        defaultValue: `${newPrefixes.length} prefix(es) added successfully`,
      })
    );
  }, [form, prefixSuggestions, t]);

  const handleClearAllPrefixes = useCallback(() => {
    const currentPrefixes = form.getValues('autoTrimedModelPrefixes') || [];
    if (currentPrefixes.length === 0) {
      toast.warning(
        t('channels.dialogs.settings.autoTrimedModelPrefixes.noPrefixesToClear', {
          defaultValue: 'No prefixes to clear',
        })
      );
      return;
    }

    form.setValue('autoTrimedModelPrefixes', []);
    toast.success(
      t('channels.dialogs.settings.autoTrimedModelPrefixes.prefixesCleared', {
        count: currentPrefixes.length,
        defaultValue: `${currentPrefixes.length} prefix(es) cleared successfully`,
      })
    );
  }, [form, t]);

  const exitInlineEditing = () => {
    setEditingIndex(null);
    setEditingDraft(null);
    setEditingError(null);
  };

  const sanitizeMapping = (mapping: ModelMapping): ModelMapping => ({
    from: mapping.from.trim(),
    to: mapping.to.trim(),
  });

  // A background channel-detail refresh must not wipe a draft or change its save baseline.
  useEffect(() => {
    if (open) return;
    const next = mappingValues(currentRow);
    setInitialValues(next);
    form.reset(next);
    setNewMapping({ from: '', to: '' });
    setAddError(null);
    exitInlineEditing();
  }, [currentRow, open, form]);

  const aliasSuggestion = useMemo(() => {
    const modelPath = newMapping.to;
    if (!modelPath) {
      return '';
    }

    return extractAliasFromModelPath(modelPath);
  }, [newMapping.to]);

  const applyAliasSuggestion = () => {
    if (!aliasSuggestion) {
      return;
    }
    setAddError(null);
    setNewMapping((prev) => ({ ...prev, from: aliasSuggestion }));
  };

  const startEditing = (index: number) => {
    if (editingIndex !== null) return;
    setEditingIndex(index);
    setEditingDraft(modelMappings[index]);
    setEditingError(null);
  };

  const handleInlineEditFieldChange = (key: keyof ModelMapping, value: string) => {
    if (!editingDraft) {
      return;
    }
    setEditingDraft({
      ...editingDraft,
      [key]: value,
    });
    // Clear error when user makes changes
    setEditingError(null);
  };

  const saveEditingDraft = () => {
    if (editingIndex === null || !editingDraft) {
      return;
    }
    const validationError = mappingIssue(editingDraft, modelMappings, targets, editingIndex);
    if (validationError) {
      setEditingError(t(`channels.dialogs.settings.modelMapping.${validationError}`));
      return;
    }
    const sanitizedDraft = sanitizeMapping(editingDraft);
    const updatedMappings = modelMappings.map((mapping, idx) => (idx === editingIndex ? sanitizedDraft : mapping));
    form.setValue('modelMappings', updatedMappings);
    setAddError(null);
    exitInlineEditing();
  };

  const handleInlineEditKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.defaultPrevented || event.nativeEvent.isComposing || !(event.target instanceof HTMLInputElement)) return;
    if (event.key === 'Enter') {
      event.preventDefault();
      saveEditingDraft();
    }
    if (event.key === 'Escape') {
      event.preventDefault();
      exitInlineEditing();
    }
  };

  const onSubmit = async (values: MappingValues) => {
    if (editingDraft || newMapping.from.trim() || newMapping.to.trim()) {
      toast.warning(t('channels.messages.pendingMappingWarning'));
      return;
    }

    try {
      await updateChannel.mutateAsync({
        id: currentRow.id,
        patch: (latest) => {
          const patch = mappingPatch(initialValues, values, latest);
          if (patch === null) throw new Error(`${t('channels.dialogs.settings.modelMapping.title')} · ${t('channels.dialogs.effort.detailsFailed')}`);
          return patch;
        },
      });
      toast.success(t('channels.messages.updateSuccess'));
      onOpenChange(false);
    } catch {
      // The settings mutation reports errors; keep the draft available for correction.
    }
  };

  const resetNewMapping = () => {
    setNewMapping({ from: '', to: '' });
    setAddError(null);
  };

  const addMapping = () => {
    const issue = mappingIssue(newMapping, modelMappings, targets);
    if (issue) {
      setAddError(t(`channels.dialogs.settings.modelMapping.${issue}`));
      return;
    }
    form.setValue('modelMappings', [...modelMappings, sanitizeMapping(newMapping)]);
    resetNewMapping();
  };

  const removeMapping = (index: number) => {
    form.setValue('modelMappings', modelMappings.filter((_, i) => i !== index));
    setAddError(null);
    if (editingIndex !== null) {
      if (editingIndex === index) {
        exitInlineEditing();
      } else if (editingIndex > index) {
        setEditingIndex(editingIndex - 1);
      }
    }
  };

  return (
    <TooltipProvider>
      <Dialog open={open} onOpenChange={onOpenChange}>
        <DialogContent className='max-h-[90vh] overflow-y-auto sm:max-w-[800px]' onEscapeKeyDown={(event) => {
          if (editingDraft) {
            event.preventDefault();
            exitInlineEditing();
          }
        }}>
          <DialogHeader>
            <DialogTitle>{t('channels.dialogs.settings.modelMapping.title')}</DialogTitle>
            <DialogDescription>{t('channels.dialogs.settings.modelMapping.description', { name: currentRow.name })}</DialogDescription>
          </DialogHeader>

          <Form {...form}>
            <form onSubmit={form.handleSubmit(onSubmit)}>
              <div className='space-y-6'>
              <Card>
                <CardHeader>
                  <CardTitle className='text-lg'>{t('channels.dialogs.settings.modelMapping.hideOriginalModels.label')}</CardTitle>
                  <CardDescription>{t('channels.dialogs.settings.modelMapping.hideOriginalModels.description')}</CardDescription>
                </CardHeader>
                <CardContent>
                  <div className='flex items-start gap-3'>
                    <Checkbox
                      id='hideOriginalModels'
                      checked={form.watch('hideOriginalModels') || false}
                      onCheckedChange={(checked) => form.setValue('hideOriginalModels', checked === true)}
                    />
                    <label
                      htmlFor='hideOriginalModels'
                      className='cursor-pointer text-sm leading-none font-medium peer-disabled:cursor-not-allowed peer-disabled:opacity-70'
                    >
                      {t('channels.dialogs.settings.modelMapping.hideOriginalModels.label')}
                    </label>
                  </div>
                </CardContent>
              </Card>
              <Card>
                <CardHeader>
                  <CardTitle className='text-lg'>{t('channels.dialogs.settings.extraModelPrefix.title')}</CardTitle>
                  <CardDescription>{t('channels.dialogs.settings.extraModelPrefix.description')}</CardDescription>
                </CardHeader>
                <CardContent>
                  <Input
                    placeholder={t('channels.dialogs.settings.extraModelPrefix.placeholder')}
                    value={form.watch('extraModelPrefix') || ''}
                    onChange={(e) => form.setValue('extraModelPrefix', e.target.value)}
                  />
                  {form.formState.errors.extraModelPrefix?.message && (
                    <p className='text-destructive mt-2 text-sm'>{form.formState.errors.extraModelPrefix.message.toString()}</p>
                  )}
                </CardContent>
              </Card>

              <Card>
                <CardHeader>
                  <CardTitle className='text-lg'>{t('channels.dialogs.settings.autoTrimedModelPrefixes.title')}</CardTitle>
                  <CardDescription>{t('channels.dialogs.settings.autoTrimedModelPrefixes.description')}</CardDescription>
                </CardHeader>
                <CardContent>
                  <div className='space-y-2'>
                    {/* 添加新前缀 */}
                    <FormField
                      control={form.control}
                      name='autoTrimedModelPrefixes'
                      render={({ field }) => (
                        <FormItem>
                          <FormControl>
                            <TagsAutocompleteInput
                              value={field.value || []}
                              onChange={field.onChange}
                              placeholder={t('channels.dialogs.settings.autoTrimedModelPrefixes.placeholder')}
                              suggestions={prefixSuggestions}
                              className='h-auto min-h-9 py-1'
                            />
                          </FormControl>
                        </FormItem>
                      )}
                    />

                    {/* 自动提取所有前缀 */}
                    {prefixSuggestions.length > 0 && (
                      <div className='flex items-center gap-2 pt-2'>
                        <Button type='button' variant='outline' size='sm' onClick={handleAutoExtractAllPrefixes} className='text-xs'>
                          {t('channels.dialogs.settings.autoTrimedModelPrefixes.autoExtractAll', {
                            defaultValue: 'Auto-extract all prefixes',
                          })}
                        </Button>
                        <Button type='button' variant='outline' size='sm' onClick={handleClearAllPrefixes} className='text-xs'>
                          {t('channels.dialogs.settings.autoTrimedModelPrefixes.clearAll', {
                            defaultValue: 'Clear all',
                          })}
                        </Button>
                        <span className='text-muted-foreground text-xs'>
                          {t('channels.dialogs.settings.autoTrimedModelPrefixes.prefixesDetected', {
                            count: prefixSuggestions.length,
                            defaultValue: `Detected ${prefixSuggestions.length} prefix(es)`,
                          })}
                        </span>
                      </div>
                    )}
                  </div>
                </CardContent>
              </Card>

              <Card>
                <CardHeader>
                  <CardTitle className='text-lg'>{t('channels.dialogs.settings.lowercaseModelId.title')}</CardTitle>
                  <CardDescription>{t('channels.dialogs.settings.lowercaseModelId.description')}</CardDescription>
                </CardHeader>
                <CardContent>
                  <div className='flex items-start gap-3'>
                    <Checkbox
                      id='lowercaseModelId'
                      checked={form.watch('lowercaseModelId') || false}
                      onCheckedChange={(checked) => form.setValue('lowercaseModelId', checked === true)}
                    />
                    <label
                      htmlFor='lowercaseModelId'
                      className='cursor-pointer text-sm leading-none font-medium peer-disabled:cursor-not-allowed peer-disabled:opacity-70'
                    >
                      {t('channels.dialogs.settings.lowercaseModelId.label')}
                    </label>
                  </div>
                </CardContent>
              </Card>

              <Card>
                <CardHeader>
                  <CardTitle className='text-lg'>{t('channels.dialogs.settings.modelMapping.title')}</CardTitle>
                  <CardDescription>{t('channels.dialogs.settings.modelMapping.description')}</CardDescription>
                </CardHeader>
                <CardContent className='space-y-4'>
                  <div className='flex flex-wrap items-center gap-6 pb-2'>
                    <div className='flex items-center gap-2'>
                      <Checkbox
                        id='hideMappedModels'
                        checked={form.watch('hideMappedModels') || false}
                        onCheckedChange={(checked) => form.setValue('hideMappedModels', checked === true)}
                      />
                      <label
                        htmlFor='hideMappedModels'
                        className='cursor-pointer text-sm font-medium leading-none peer-disabled:cursor-not-allowed peer-disabled:opacity-70'
                      >
                        {t('channels.dialogs.settings.modelMapping.hideMappedModels.label')}
                      </label>
                    </div>
                  </div>

                  <div className='grid grid-cols-1 gap-2 md:grid-cols-[minmax(0,1fr)_auto_minmax(0,1fr)_auto_auto] md:items-center'>
                    <div className='flex min-w-0 items-center gap-2' onKeyDown={(event) => {
                      if (event.key === 'Enter' && !event.defaultPrevented && !event.nativeEvent.isComposing && event.target instanceof HTMLInputElement) {
                        event.preventDefault();
                        addMapping();
                      }
                    }}>
                      <AliasInput
                        key={modelMappings.length}
                        value={newMapping.from}
                        options={aliases}
                        onChange={(from) => { setAddError(null); setNewMapping((prev) => ({ ...prev, from })); }}
                      />
                      {aliasSuggestion && newMapping.to && (
                        <Tooltip>
                          <TooltipTrigger asChild>
                            <Button
                              type='button'
                              variant='outline'
                              size='icon'
                              onClick={applyAliasSuggestion}
                              disabled={newMapping.from.trim() === aliasSuggestion || modelMappings.some(({ from }) => from.trim() === aliasSuggestion)}
                              aria-label={t('channels.dialogs.settings.modelMapping.useSuggestion', {
                                alias: aliasSuggestion,
                                defaultValue: `Use ${aliasSuggestion}`,
                              })}
                            >
                              <Lightbulb className='h-4 w-4' />
                            </Button>
                          </TooltipTrigger>
                          <TooltipContent>
                            <p>
                              {t('channels.dialogs.settings.modelMapping.useSuggestion', {
                                alias: aliasSuggestion,
                                defaultValue: `Use ${aliasSuggestion}`,
                              })}
                            </p>
                          </TooltipContent>
                        </Tooltip>
                      )}
                    </div>
                    <span className='text-muted-foreground hidden justify-center md:flex'>→</span>
                    <TargetSelect value={newMapping.to} options={targets}
                      onChange={(to) => { setAddError(null); setNewMapping((prev) => ({ ...prev, to })); }} />
                    <Button
                      type='button'
                      onClick={addMapping}
                      size='sm'
                      disabled={!newMapping.from.trim() || !newMapping.to.trim()}
                      data-testid='add-model-mapping-button'
                      aria-label={t('channels.dialogs.settings.modelMapping.addMappingButton', {
                        defaultValue: 'Add mapping',
                      })}
                    >
                      <Plus size={16} />
                    </Button>
                    {(newMapping.from.trim() || newMapping.to.trim()) && (
                      <Button type='button' variant='outline' size='sm' onClick={resetNewMapping} aria-label={t('common.buttons.cancel')}>
                        <X size={16} />
                      </Button>
                    )}
                  </div>

                  {sources.isError && <p role='alert' className='text-destructive text-sm'>{t('channels.filters.callNamesFailed')}</p>}
                  {!targets.length && <p className='text-muted-foreground text-sm'>{t('channels.endpoints.modelProtocols.noModelsAvailable')}</p>}
                  {addError && <p role='alert' className='text-destructive text-sm'>{addError}</p>}

                  <div className='space-y-2'>
                    {modelMappings.length === 0 ? (
                      <p className='text-muted-foreground py-4 text-center text-sm'>
                        {t('channels.dialogs.settings.modelMapping.noMappings')}
                      </p>
                    ) : (
                      modelMappings.map((mapping, index) => {
                        const isEditing = editingIndex === index;
                        return (
                          <div key={index} className='rounded-lg border p-3'>
                            {isEditing ? (
                              <div className='space-y-2'>
                                <div
                                  className='grid grid-cols-1 items-center gap-2 md:grid-cols-[minmax(0,1fr)_auto_minmax(0,1fr)_auto]'
                                  onKeyDown={handleInlineEditKeyDown}
                                >
                                  <AliasInput
                                    value={editingDraft?.from ?? ''}
                                    options={unusedAliases(aliasDirectory, modelMappings, index)}
                                    onChange={(from) => handleInlineEditFieldChange('from', from)}
                                    autoFocus
                                  />
                                  <span className='text-muted-foreground hidden justify-center md:flex'>→</span>
                                  <TargetSelect value={editingDraft?.to ?? ''} options={targets}
                                    onChange={(value) => handleInlineEditFieldChange('to', value)} />
                                  <div className='flex gap-2 md:justify-end'>
                                    <Button
                                      type='button'
                                      size='sm'
                                      onClick={saveEditingDraft}
                                      disabled={!editingDraft?.from.trim() || !editingDraft?.to.trim()}
                                    >
                                      {t('common.buttons.save')}
                                    </Button>
                                    <Button type='button' variant='ghost' size='sm' onClick={exitInlineEditing}>
                                      {t('common.buttons.cancel')}
                                    </Button>
                                  </div>
                                </div>
                                {editingError && <p role='alert' className='text-destructive text-sm'>{editingError}</p>}
                                {!editingError && editingDraft?.to && !targets.includes(editingDraft.to) && (
                                  <p className='text-destructive text-sm'>{t('channels.dialogs.settings.modelMapping.targetInvalid')}</p>
                                )}
                              </div>
                            ) : (
                              <div className='flex items-center justify-between'>
                                <div
                                  className='focus-within:outline-ring flex flex-1 cursor-pointer items-center gap-2 rounded p-1 focus-within:outline focus-within:outline-2 focus-within:outline-offset-2'
                                  onDoubleClick={() => startEditing(index)}
                                  onKeyDown={(e) => {
                                    if (e.key === 'Enter' || e.key === ' ') {
                                      e.preventDefault();
                                      startEditing(index);
                                    }
                                  }}
                                  tabIndex={0}
                                  role='button'
                                  aria-label={t('channels.dialogs.settings.modelMapping.editHint', {
                                    defaultValue: 'Double-click to edit',
                                  })}
                                  title={t('channels.dialogs.settings.modelMapping.editHint', {
                                    defaultValue: 'Double-click to edit',
                                  })}
                                >
                                  <Badge variant='outline' className='min-w-0 whitespace-normal break-all'>{mapping.from}</Badge>
                                  <span className='text-muted-foreground'>→</span>
                                  <Badge variant='outline' className='min-w-0 whitespace-normal break-all'>{mapping.to}</Badge>
                                </div>
                                <Button
                                  type='button'
                                  variant='ghost'
                                  size='sm'
                                  onClick={() => removeMapping(index)}
                                  className='text-destructive hover:text-destructive'
                                >
                                  <X size={16} />
                                </Button>
                              </div>
                            )}
                          </div>
                        );
                      })
                    )}
                  </div>
                </CardContent>
              </Card>
            </div>

              <DialogFooter className='mt-6'>
                <Button type='button' variant='outline' onClick={() => onOpenChange(false)}>
                  {t('common.buttons.cancel')}
                </Button>
                <Button type='submit' disabled={updateChannel.isPending || editingIndex !== null}>
                  {updateChannel.isPending ? t('common.buttons.saving') : t('common.buttons.save')}
                </Button>
              </DialogFooter>
            </form>
          </Form>
        </DialogContent>
      </Dialog>
    </TooltipProvider>
  );
}
