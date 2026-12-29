import { targetKey, type ChannelView, type CredentialView, type Target } from '../data/monitor';

export type PickerSortMode = 'enabled-first' | 'name' | 'selected-first';
export type PickerStatusFilter = 'all' | 'enabled' | 'disabled';

export interface TargetOption {
  target: Target;
  key: string;
  credential: CredentialView;
  search: string;
}

export interface ChannelTargetGroup {
  channel: ChannelView;
  options: TargetOption[];
}

export interface TargetSection {
  key: 'selected' | 'enabled' | 'disabled' | 'all';
  groups: ChannelTargetGroup[];
}

export function buildTargetGroups(channels: readonly ChannelView[]): ChannelTargetGroup[] {
  return channels.map((channel) => {
    const seen = new Set<string>();
    const options = channel.models.flatMap((model) =>
      channel.credentials.flatMap((credential) => {
        const target: Target = { channel_id: channel.id, model, credential_id: credential.id };
        const key = targetKey(target);
        if (seen.has(key)) return [];
        seen.add(key);
        return [
          {
            target,
            key,
            credential,
            search: `${channel.name} ${channel.type} ${model}`.toLocaleLowerCase(),
          },
        ];
      })
    );
    return { channel, options };
  });
}

export function filterAndPartitionTargetGroups({
  groups,
  selectedKeys,
  query,
  statusFilter,
  onlySelected,
  sortMode,
  pinnedChannelIDs,
}: {
  groups: readonly ChannelTargetGroup[];
  selectedKeys: ReadonlySet<string>;
  query: string;
  statusFilter: PickerStatusFilter;
  onlySelected: boolean;
  sortMode: PickerSortMode;
  pinnedChannelIDs?: ReadonlySet<number>;
}): {
  counts: { all: number; enabled: number; disabled: number };
  visibleGroups: ChannelTargetGroup[];
  sections: TargetSection[];
} {
  const searchTerms = query.trim().toLocaleLowerCase().split(/\s+/).filter(Boolean);

  // Match search first so status counts reflect the current search query honestly.
  const searchMatched = groups
    .map((group) => ({
      ...group,
      options: group.options.filter(
        (option) =>
          (!onlySelected || selectedKeys.has(option.key)) &&
          searchTerms.every((term) => option.search.includes(term))
      ),
    }))
    .filter(
      (group) =>
        group.options.length > 0 ||
        (!onlySelected &&
          group.channel.models.length * group.channel.credentials.length === 0 &&
          searchTerms.every((term) =>
            `${group.channel.name} ${group.channel.type}`.toLocaleLowerCase().includes(term)
          ))
    );

  let enabledCount = 0;
  for (const group of searchMatched) {
    if (group.channel.enabled) enabledCount += 1;
  }
  const counts = {
    all: searchMatched.length,
    enabled: enabledCount,
    disabled: searchMatched.length - enabledCount,
  };

  const filtered = searchMatched.filter((group) => {
    if (statusFilter === 'enabled') return group.channel.enabled;
    if (statusFilter === 'disabled') return !group.channel.enabled;
    return true;
  });

  // Preserve the backend's canonical natural family-name order within each partition.
  const sections: TargetSection[] = [];
  if (sortMode === 'name') {
    if (filtered.length > 0) sections.push({ key: 'all', groups: filtered });
  } else if (sortMode === 'enabled-first') {
    const enabledGroups = filtered.filter((group) => group.channel.enabled);
    const disabledGroups = filtered.filter((group) => !group.channel.enabled);
    if (enabledGroups.length > 0) sections.push({ key: 'enabled', groups: enabledGroups });
    if (disabledGroups.length > 0) sections.push({ key: 'disabled', groups: disabledGroups });
  } else {
    const pinned = pinnedChannelIDs ?? new Set<number>();
    const selectedGroups: ChannelTargetGroup[] = [];
    const enabledGroups: ChannelTargetGroup[] = [];
    const disabledGroups: ChannelTargetGroup[] = [];
    for (const group of filtered) {
      if (pinned.has(group.channel.id)) {
        selectedGroups.push(group);
      } else if (group.channel.enabled) {
        enabledGroups.push(group);
      } else {
        disabledGroups.push(group);
      }
    }
    if (selectedGroups.length > 0) sections.push({ key: 'selected', groups: selectedGroups });
    if (enabledGroups.length > 0) sections.push({ key: 'enabled', groups: enabledGroups });
    if (disabledGroups.length > 0) sections.push({ key: 'disabled', groups: disabledGroups });
  }

  const visibleGroups = sections.flatMap((section) => section.groups);
  return { counts, visibleGroups, sections };
}

export function reorderTargets(targets: readonly Target[], activeKey: string, overKey: string): Target[] {
  if (!activeKey || !overKey || activeKey === overKey) return [...targets];
  const from = targets.findIndex((item) => targetKey(item) === activeKey);
  const to = targets.findIndex((item) => targetKey(item) === overKey);
  if (from < 0 || to < 0 || from === to) return [...targets];
  const next = [...targets];
  const [moved] = next.splice(from, 1);
  next.splice(to, 0, moved);
  return next;
}
