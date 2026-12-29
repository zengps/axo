import type { Channel, ModelMapping } from '../data/schema';

// A draft is display state, never a source of additional directory entries.
export function modelOptions(ids: readonly string[]): string[] {
  const options = new Set<string>();
  for (const id of ids) {
    const name = id.trim();
    if (name) options.add(name);
  }
  return [...options];
}

export function unusedAliases(names: readonly string[], mappings: readonly ModelMapping[], editingIndex?: number) {
  const taken = new Set<string>();
  mappings.forEach(({ from }, index) => {
    if (editingIndex !== index) taken.add(from.trim());
  });
  return modelOptions(names).filter((name) => !taken.has(name));
}

export function mappingIssue(draft: ModelMapping, mappings: readonly ModelMapping[], targets: readonly string[], editingIndex?: number) {
  const from = draft.from.trim();
  const to = draft.to.trim();
  if (!from || !to) return 'validationRequired';
  if (!targets.includes(to)) return 'targetInvalid';
  if (mappings.some((mapping, index) => index !== editingIndex && mapping.from.trim() === from)) return 'duplicateAlias';
  return null;
}

export interface MappingValues {
  extraModelPrefix: string;
  modelMappings: ModelMapping[];
  autoTrimedModelPrefixes: string[];
  hideOriginalModels: boolean;
  hideMappedModels: boolean;
  lowercaseModelId: boolean;
}

export function mappingValues({ settings }: Pick<Channel, 'settings'>): MappingValues {
  return {
    extraModelPrefix: settings?.extraModelPrefix ?? '',
    modelMappings: settings?.modelMappings ?? [],
    autoTrimedModelPrefixes: settings?.autoTrimedModelPrefixes ?? [],
    hideOriginalModels: settings?.hideOriginalModels ?? false,
    hideMappedModels: settings?.hideMappedModels ?? false,
    lowercaseModelId: settings?.lowercaseModelId ?? false,
  };
}

// Preserve untouched rows (including legacy targets) and concurrent edits to other settings.
export function mappingPatch(before: MappingValues, draft: MappingValues, latest: Pick<Channel, 'settings' | 'supportedModels'>) {
  const current = mappingValues(latest);
  const changed = (Object.keys(draft) as (keyof MappingValues)[]).filter((key) => JSON.stringify(before[key]) !== JSON.stringify(draft[key]));
  if (changed.some((key) => JSON.stringify(current[key]) !== JSON.stringify(before[key]))) return null;
  if (changed.includes('modelMappings')) {
    const targets = new Set(modelOptions(latest.supportedModels));
    for (const { from, to } of draft.modelMappings) {
      if (!targets.has(to) && !before.modelMappings.some((row) => row.from === from && row.to === to)) return null;
    }
  }
  return changed.length ? Object.fromEntries(changed.map((key) => [key, draft[key]])) as Partial<MappingValues> : undefined;
}
