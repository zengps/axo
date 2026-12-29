import { useId, useMemo, useState } from 'react';
import { createPortal } from 'react-dom';
import {
  closestCenter,
  DndContext,
  DragOverlay,
  KeyboardSensor,
  MouseSensor,
  TouchSensor,
  useSensor,
  useSensors,
  type DragEndEvent,
  type DragStartEvent,
  type DropAnimation,
} from '@dnd-kit/core';
import { restrictToVerticalAxis } from '@dnd-kit/modifiers';
import { SortableContext, sortableKeyboardCoordinates, useSortable, verticalListSortingStrategy } from '@dnd-kit/sortable';
import { CSS } from '@dnd-kit/utilities';
import { Check, ChevronDown, Search, SlidersHorizontal, Trash2, X } from 'lucide-react';
import { cn } from '@/lib/utils';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { targetKey, type Catalog, type Target } from '../data/monitor';
import { useMonitorText } from '../lib/labels';
import {
  buildTargetGroups,
  filterAndPartitionTargetGroups,
  reorderTargets,
  type PickerSortMode,
  type PickerStatusFilter,
  type TargetSection,
} from '../lib/target-picker';
import { targetLabel } from './shared';

const DROP_ANIMATION: DropAnimation = {
  duration: 180,
  easing: 'cubic-bezier(0.22, 1, 0.36, 1)',
};
const MAX_TARGETS = 200;
const WIDE_CARD_THRESHOLD = 5;

function sectionMeta(key: TargetSection['key'], text: (english: string, chinese: string) => string) {
  switch (key) {
    case 'selected':
      return { label: text('Selected channels', '已选渠道'), dotClass: 'bg-sky-500' };
    case 'enabled':
      return { label: text('Enabled channels', '已启用渠道'), dotClass: 'bg-emerald-500' };
    case 'disabled':
      return { label: text('Disabled channels', '已停用渠道'), dotClass: 'bg-amber-500' };
    default:
      return { label: text('All channels', '全部渠道'), dotClass: 'bg-muted-foreground' };
  }
}

export function TargetPicker({
  bench = false,
  defaultOpen = false,
  catalog,
  targets,
  onChange,
  disabled,
}: {
  bench?: boolean;
  defaultOpen?: boolean;
  catalog: Catalog;
  targets: Target[];
  onChange: (targets: Target[]) => void;
  disabled: boolean;
}) {
  const { text } = useMonitorText();
  const id = useId();
  const [open, setOpen] = useState(defaultOpen);
  const [query, setQuery] = useState('');
  const [sortMode, setSortMode] = useState<PickerSortMode>('enabled-first');
  const [statusFilter, setStatusFilter] = useState<PickerStatusFilter>('all');
  const [onlySelected, setOnlySelected] = useState(false);
  const [activeKey, setActiveKey] = useState<string | null>(null);
  // Snapshot selected channel IDs when activating "selected-first" or opening the
  // picker so toggling checkboxes inside a card never makes it jump away mid-click.
  const [pinnedChannelIDs, setPinnedChannelIDs] = useState<Set<number>>(() => new Set());
  const sensors = useSensors(
    useSensor(MouseSensor, { activationConstraint: { distance: 4 } }),
    useSensor(TouchSensor, { activationConstraint: { delay: 180, tolerance: 6 } }),
    useSensor(KeyboardSensor, { coordinateGetter: sortableKeyboardCoordinates })
  );
  const selectedKeys = useMemo(() => new Set(targets.map(targetKey)), [targets]);
  const channels = useMemo(() => new Map(catalog.channels.map((channel) => [channel.id, channel])), [catalog.channels]);
  const availableGroups = useMemo(() => buildTargetGroups(catalog.channels), [catalog.channels]);
  const availableKeys = useMemo(
    () => new Set(availableGroups.flatMap((group) => group.options.map((option) => option.key))),
    [availableGroups]
  );

  const { counts, visibleGroups, sections } = useMemo(
    () =>
      filterAndPartitionTargetGroups({
        groups: availableGroups,
        selectedKeys,
        query,
        statusFilter,
        onlySelected,
        sortMode,
        pinnedChannelIDs,
      }),
    [availableGroups, selectedKeys, query, statusFilter, onlySelected, sortMode, pinnedChannelIDs]
  );

  const matchingOptions = useMemo(() => visibleGroups.flatMap((group) => group.options), [visibleGroups]);
  const additions = useMemo(
    () => matchingOptions.filter((option) => option.credential.enabled && !selectedKeys.has(option.key)),
    [matchingOptions, selectedKeys]
  );
  const visibleSelectedKeys = useMemo(
    () => new Set(matchingOptions.filter((option) => selectedKeys.has(option.key)).map((option) => option.key)),
    [matchingOptions, selectedKeys]
  );
  const tooMany = targets.length + additions.length > MAX_TARGETS;
  const missingCount = targets.filter((target) => !availableKeys.has(targetKey(target))).length;
  const showSectionHeaders = sections.length > 1;

  const snapshotPinned = () => setPinnedChannelIDs(new Set(targets.map((item) => item.channel_id)));
  const selectSortMode = (mode: PickerSortMode) => {
    setSortMode(mode);
    if (mode === 'selected-first') snapshotPinned();
  };
  const closePicker = () => {
    setOpen(false);
    document.getElementById(`${id}-choose`)?.focus();
  };
  const targetKeys = useMemo(() => targets.map(targetKey), [targets]);
  const activeIndex = activeKey ? targetKeys.indexOf(activeKey) : -1;
  const activeTarget = activeIndex >= 0 ? targets[activeIndex] : null;

  const handleDragStart = ({ active }: DragStartEvent) => {
    setActiveKey(String(active.id));
  };
  const handleDragEnd = ({ active, over }: DragEndEvent) => {
    setActiveKey(null);
    if (!over || active.id === over.id) return;
    onChange(reorderTargets(targets, String(active.id), String(over.id)));
  };
  const handleDragCancel = () => {
    setActiveKey(null);
  };
  return (
    <section
      aria-labelledby={`${id}-title`}
      className='space-y-3 rounded-lg border border-sky-200/70 bg-sky-50/30 p-3 dark:border-sky-900/60 dark:bg-sky-950/15'
    >
      <div className='flex flex-wrap items-center justify-between gap-2'>
        <h3 id={`${id}-title`} className='font-semibold'>
          {bench ? text('Channels and rotation order', '渠道与轮转顺序') : text('Targets and rotation order', '探针目标及轮转顺序')}
        </h3>
        <div className='flex items-center gap-2'>
          <Badge variant='outline' aria-live='polite'>
            {text('Selected', '已选')} {targets.length}/{MAX_TARGETS}
          </Badge>
          <Button
            id={`${id}-choose`}
            type='button'
            variant='outline'
            size='sm'
            disabled={disabled}
            aria-expanded={open}
            aria-controls={`${id}-panel`}
            onClick={() => {
              const nextOpen = !open;
              if (nextOpen) snapshotPinned();
              setOpen(nextOpen);
              if (nextOpen) requestAnimationFrame(() => document.getElementById(`${id}-search`)?.focus());
            }}
          >
            <SlidersHorizontal />
            {bench ? (open ? text('Collapse', '收起选择') : text('Add channels', '添加渠道')) : text('Choose targets', '选择目标')}
            <ChevronDown className={cn('transition-transform', open && 'rotate-180')} />
          </Button>
        </div>
      </div>
      <p className='text-muted-foreground text-xs'>
        {bench ? text(
          'Each run uses one channel and model. Turning off ordinary routing does not stop scheduled tests.',
          '每次运行一个渠道和模型。关闭普通路由不影响定时测试。'
        ) : text(
          'Each probe uses one explicit channel and model target. Disabled regular routing does not skip a selected monitor target or enable its routing.',
          '每次探针使用一个明确的渠道与模型目标。常规路由停用不会跳过已选监控目标，也不会启用其路由。'
        )}
      </p>
      <div
        id={`${id}-panel`}
        data-monitor-target-picker-open={open ? 'true' : undefined}
        hidden={!open}
        className='bg-background space-y-2.5 rounded-lg border p-3 shadow-sm'
        onKeyDown={(event) => {
          if (event.key === 'Escape') {
            event.preventDefault();
            event.stopPropagation();
            closePicker();
          }
        }}
      >
        <div className='flex flex-col gap-2 sm:flex-row sm:items-center'>
          <Label htmlFor={`${id}-search`} className='sr-only'>
            {text('Search channels or models', '搜索渠道或模型')}
          </Label>
          <div className='relative min-w-0 flex-1'>
            <Search aria-hidden='true' className='text-muted-foreground absolute top-2.5 left-3 size-4' />
            <Input
              id={`${id}-search`}
              className={cn('pl-9', query && 'pr-8')}
              value={query}
              disabled={disabled}
              placeholder={text('Search channels or models…', '搜索渠道或模型…')}
              onChange={(event) => setQuery(event.target.value)}
              onKeyDown={(event) => {
                if (event.key === 'Enter') event.preventDefault();
              }}
            />
            {query && (
              <button
                type='button'
                disabled={disabled}
                aria-label={text('Clear search', '清空搜索')}
                onClick={() => {
                  setQuery('');
                  document.getElementById(`${id}-search`)?.focus();
                }}
                className='text-muted-foreground hover:text-foreground absolute top-2 right-2 rounded p-0.5'
              >
                <X className='size-4' />
              </button>
            )}
          </div>
          <div
            role='group'
            aria-label={text('Channel sort order', '渠道排序方式')}
            className='bg-muted/50 inline-flex shrink-0 items-center gap-0.5 self-start rounded-md border p-0.5 sm:self-auto'
          >
            {(
              [
                ['enabled-first', text('Enabled first', '启用优先')],
                ['name', text('By name', '按名称')],
                ['selected-first', text('Selected first', '已选优先')],
              ] as const
            ).map(([mode, label]) => {
              const active = sortMode === mode;
              return (
                <Button
                  key={mode}
                  type='button'
                  variant='ghost'
                  size='sm'
                  disabled={disabled}
                  aria-pressed={active}
                  onClick={() => selectSortMode(mode)}
                  className={cn(
                    'h-7 px-2.5 text-xs',
                    active
                      ? 'bg-background text-foreground shadow-xs hover:bg-background'
                      : 'text-muted-foreground hover:text-foreground'
                  )}
                >
                  {label}
                </Button>
              );
            })}
          </div>
        </div>
        <div className='flex flex-wrap items-center gap-1.5'>
          <div
            role='group'
            aria-label={text('Channel status filter', '渠道状态筛选')}
            className='bg-muted/40 inline-flex items-center gap-0.5 rounded-md border p-0.5'
          >
            {(
              [
                ['all', text('All', '全部'), counts.all],
                ['enabled', text('Enabled', '已启用'), counts.enabled],
                ['disabled', text('Disabled', '停用'), counts.disabled],
              ] as const
            ).map(([value, label, count]) => {
              const active = statusFilter === value;
              return (
                <Button
                  key={value}
                  type='button'
                  variant='ghost'
                  size='sm'
                  disabled={disabled}
                  aria-pressed={active}
                  onClick={() => setStatusFilter(value)}
                  className={cn(
                    'h-7 gap-1 px-2 text-xs',
                    active
                      ? 'bg-background text-foreground shadow-xs hover:bg-background'
                      : 'text-muted-foreground hover:text-foreground'
                  )}
                >
                  <span>{label}</span>
                  <span className='text-muted-foreground tabular-nums'>{count}</span>
                </Button>
              );
            })}
          </div>
          <Button
            type='button'
            variant='outline'
            size='sm'
            aria-pressed={onlySelected}
            disabled={disabled}
            className={cn(
              'h-8 text-xs',
              onlySelected &&
                'border-sky-300 bg-sky-100 text-sky-800 hover:bg-sky-200 hover:text-sky-900 dark:border-sky-700 dark:bg-sky-950 dark:text-sky-200'
            )}
            onClick={() => setOnlySelected(!onlySelected)}
          >
            {text('Selected only', '只看已选')}
          </Button>
          <div className='ml-auto flex flex-wrap items-center gap-1.5'>
            <Button
              type='button'
              variant='outline'
              size='sm'
              className='h-8 text-xs'
              disabled={disabled || additions.length === 0 || tooMany}
              onClick={() => onChange([...targets, ...additions.map((option) => option.target)])}
            >
              {text('Select matches', '全选匹配')} ({additions.length})
            </Button>
            <Button
              type='button'
              variant='ghost'
              size='sm'
              className='h-8 text-xs'
              disabled={disabled || visibleSelectedKeys.size === 0}
              onClick={() => onChange(targets.filter((target) => !visibleSelectedKeys.has(targetKey(target))))}
            >
              {text('Clear matches', '取消匹配已选')} ({visibleSelectedKeys.size})
            </Button>
          </div>
        </div>
        {visibleGroups.length === 0 ? (
          <p className='text-muted-foreground rounded-md border border-dashed py-6 text-center text-sm'>
            {catalog.channels.length === 0
              ? text('No channels configured.', '暂无已配置的渠道。')
              : text('No matching targets.', '没有匹配的目标。')}
          </p>
        ) : (
          <div
            data-monitor-target-grid='true'
            className='bg-muted/15 max-h-[min(24rem,52vh)] space-y-3 overflow-y-auto overscroll-contain rounded-md border p-2'
          >
            {sections.map((section) => {
              const meta = sectionMeta(section.key, text);
              return (
                <div key={section.key} className='space-y-2'>
                  {showSectionHeaders && (
                    <div className='flex items-center gap-2 px-1 pt-0.5'>
                      <span aria-hidden='true' className={cn('size-2 shrink-0 rounded-full', meta.dotClass)} />
                      <span className='text-muted-foreground text-xs font-medium'>{meta.label}</span>
                      <span className='text-muted-foreground text-xs tabular-nums'>({section.groups.length})</span>
                      <span aria-hidden='true' className='bg-border h-px flex-1' />
                    </div>
                  )}
                  <div className={cn('grid gap-2', section.groups.length > 1 && 'sm:grid-cols-2')}>
                    {section.groups.map(({ channel, options }) => {
                      const channelAdditions = options.filter((option) => option.credential.enabled && !selectedKeys.has(option.key));
                      const channelSelected = options.filter((option) => selectedKeys.has(option.key)).length;
                      const channelTooMany = targets.length + channelAdditions.length > MAX_TARGETS;
                      const displayName = channel.name.trim() || channel.name;
                      const wideCard = options.length >= WIDE_CARD_THRESHOLD;
                      return (
                        <section
                          key={channel.id}
                          aria-label={displayName}
                          className={cn(
                            'bg-background flex min-w-0 flex-col rounded-md border transition-colors',
                            wideCard && 'sm:col-span-2',
                            channelSelected > 0
                              ? 'border-sky-300/90 bg-sky-50/30 dark:border-sky-800 dark:bg-sky-950/20'
                              : !channel.enabled && 'border-dashed bg-muted/20'
                          )}
                        >
                          <div className='bg-muted/35 flex items-center justify-between gap-2 border-b px-2.5 py-1.5'>
                            <div className='flex min-w-0 items-center gap-1.5'>
                              <span className='truncate text-sm font-medium' title={displayName}>
                                {displayName}
                              </span>
                              {!channel.enabled && (
                                <span className='shrink-0 rounded bg-amber-100/80 px-1.5 py-0.5 text-[11px] leading-none font-medium text-amber-800 dark:bg-amber-950/70 dark:text-amber-300'>
                                  {text('Off', '停用')}
                                </span>
                              )}
                            </div>
                            <div className='flex shrink-0 items-center gap-2'>
                              {options.length > 1 && (
                                <Label className='text-muted-foreground flex cursor-pointer items-center gap-1.5 text-xs font-normal'>
                                  <Checkbox
                                    checked={channelSelected === 0 ? false : channelAdditions.length === 0 ? true : 'indeterminate'}
                                    disabled={disabled || (channelSelected === 0 && (channelTooMany || channelAdditions.length === 0))}
                                    onCheckedChange={(checked) => {
                                      if (checked === true && !channelTooMany) {
                                        onChange([...targets, ...channelAdditions.map((option) => option.target)]);
                                      } else {
                                        const groupKeys = new Set(options.map((option) => option.key));
                                        onChange(targets.filter((target) => !groupKeys.has(targetKey(target))));
                                      }
                                    }}
                                  />
                                  <span>
                                    {channelTooMany && channelSelected > 0
                                      ? text('Clear', '取消')
                                      : text('All', '全选')}
                                  </span>
                                </Label>
                              )}
                              <span
                                className={cn(
                                  'text-xs tabular-nums',
                                  channelSelected > 0
                                    ? 'font-medium text-sky-700 dark:text-sky-300'
                                    : 'text-muted-foreground'
                                )}
                              >
                                {channelSelected}/{options.length}
                              </span>
                            </div>
                          </div>
                          {options.length === 0 ? (
                            <p className='text-muted-foreground px-2.5 py-2 text-xs'>
                              {text('No models are configured.', '该渠道未配置可用模型。')}
                            </p>
                          ) : (
                            <div
                              className={cn(
                                'p-1.5',
                                wideCard
                                  ? 'grid max-h-44 gap-1 overflow-y-auto overscroll-contain sm:grid-cols-2'
                                  : 'space-y-1'
                              )}
                            >
                              {options.map(({ target, key, credential }) => {
                                const selected = selectedKeys.has(key);
                                return (
                                  <Label
                                    key={key}
                                    className={cn(
                                      'hover:bg-muted/55 flex min-w-0 cursor-pointer items-center gap-2 rounded px-2 py-1.5 transition-colors',
                                      selected &&
                                        'bg-sky-100/75 text-sky-950 hover:bg-sky-100 dark:bg-sky-950/50 dark:text-sky-100 dark:hover:bg-sky-950/70'
                                    )}
                                  >
                                    <Checkbox
                                      checked={selected}
                                      disabled={disabled || (!selected && (!credential.enabled || targets.length >= MAX_TARGETS))}
                                      onCheckedChange={(checked) => {
                                        if (checked === true) {
                                          if (credential.enabled && !selected && targets.length < MAX_TARGETS) onChange([...targets, target]);
                                        } else onChange(targets.filter((item) => targetKey(item) !== key));
                                      }}
                                    />
                                    <span className='min-w-0 flex-1 text-xs leading-snug font-normal break-words sm:text-[13px]'>
                                      {target.model}
                                    </span>
                                    {!credential.enabled && <span className='shrink-0 rounded bg-muted px-1.5 py-0.5 text-[10px] text-muted-foreground'>{text('Credential disabled', '凭据已停用')}</span>}
                                  </Label>
                                );
                              })}
                            </div>
                          )}
                        </section>
                      );
                    })}
                  </div>
                </div>
              );
            })}
          </div>
        )}
        {tooMany && (
          <p role='status' className='text-xs text-amber-800 dark:text-amber-300'>
            {text(
              'Selecting all visible targets would exceed the 200-target limit. Narrow the search or select individual targets.',
              '全选当前可见目标将超过 200 个上限，请缩小搜索范围或逐个勾选。'
            )}
          </p>
        )}
        {targets.length >= MAX_TARGETS && (
          <p role='status' className='text-xs text-amber-800 dark:text-amber-300'>
            {text(
              'The 200-target limit has been reached. Remove a selection before adding another.',
              '已达 200 个目标上限，请先取消部分选择。'
            )}
          </p>
        )}
        {missingCount > 0 && (
          <p className='text-destructive text-xs'>
            {text(
              'Missing selections are kept in the rotation list below; remove them there.',
              '配置缺失的已选目标保留在下方轮转列表中，可在那里移除。'
            )}{' '}
            ({missingCount})
          </p>
        )}
        <div className='flex flex-wrap items-center justify-between gap-2 border-t pt-2.5'>
          <span className='text-muted-foreground text-xs tabular-nums' aria-live='polite'>
            {text(
              `Selected ${targets.length}/${MAX_TARGETS} · Showing ${visibleGroups.length} channels / ${matchingOptions.length} targets`,
              `已选 ${targets.length}/${MAX_TARGETS} · 当前显示 ${visibleGroups.length} 个渠道 / ${matchingOptions.length} 个目标`
            )}
          </span>
          <Button
            type='button'
            size='sm'
            disabled={disabled}
            className='bg-emerald-600 text-white hover:bg-emerald-700'
            onClick={closePicker}
          >
            <Check />
            {text('Done', '完成')}
          </Button>
        </div>
      </div>
      {targets.length === 0 ? (
        <p className='bg-background/70 text-muted-foreground rounded-md p-3 text-sm'>
          {text(
            'No targets selected. Choose at least one channel and model combination.',
            '尚未选择目标，请至少勾选一个渠道与模型组合。'
          )}
        </p>
      ) : (
        <>
          <div className='flex flex-wrap items-center justify-between gap-x-3 gap-y-1.5'>
            <p className='min-w-0 flex-1 text-muted-foreground text-xs'>
              {bench ? text('Drag a row to adjust the rotation order.', '按住目标行拖动排序，每次轮转一个目标。') : text(
                'Rotation follows this order. Drag any row to reorder; saving preserves the next retained target instead of restarting at the first.',
                '按以下顺序轮转，按住任意目标行即可拖动排序。保存会保留仍在列表中的下个目标，不从首项重来；运行中探针保留已捕获目标。'
              )}
            </p>
            <Button
              type='button'
              variant='ghost'
              size='sm'
              className='ml-auto shrink-0'
              disabled={disabled}
              onClick={() => {
                setPinnedChannelIDs(new Set());
                onChange([]);
              }}
            >
              {text('Clear all selected targets', '清空全部已选目标')} ({targets.length})
            </Button>
          </div>
          <DndContext
            id={`${id}-dnd`}
            sensors={sensors}
            collisionDetection={closestCenter}
            modifiers={[restrictToVerticalAxis]}
            onDragStart={handleDragStart}
            onDragEnd={handleDragEnd}
            onDragCancel={handleDragCancel}
          >
            <SortableContext items={targetKeys} strategy={verticalListSortingStrategy}>
              <ol
                data-monitor-selected-list='true'
                className='max-h-64 space-y-1.5 overflow-y-auto overscroll-contain pr-1'
              >
                {targets.map((target, index) => {
                  const key = targetKeys[index];
                  const targetChannel = channels.get(target.channel_id);
                  const missing = !availableKeys.has(key);
                  const channelName = (targetChannel?.name ?? '—').trim() || '—';
                  const channelDisabled = Boolean(targetChannel && !targetChannel.enabled);
                  const label = targetLabel(target, catalog);
                  return (
                    <SortableTargetRow
                      key={key}
                      id={key}
                      index={index}
                      channelName={channelName}
                      model={target.model}
                      label={label}
                      missing={missing}
                      channelDisabled={channelDisabled}
                      disabled={disabled}
                      text={text}
                      onRemove={() => onChange(targets.filter((_, position) => position !== index))}
                    />
                  );
                })}
              </ol>
            </SortableContext>
            {(() => {
              const overlayNode = (
                <DragOverlay zIndex={100} modifiers={[restrictToVerticalAxis]} dropAnimation={DROP_ANIMATION}>
                  {activeTarget ? (
                    <TargetRowSurface
                      index={activeIndex}
                      channelName={(channels.get(activeTarget.channel_id)?.name ?? '—').trim() || '—'}
                      model={activeTarget.model}
                      missing={!availableKeys.has(targetKey(activeTarget))}
                      channelDisabled={Boolean(channels.get(activeTarget.channel_id) && !channels.get(activeTarget.channel_id)?.enabled)}
                      text={text}
                      overlay
                    />
                  ) : null}
                </DragOverlay>
              );
              return typeof document !== 'undefined' ? createPortal(overlayNode, document.body) : overlayNode;
            })()}
          </DndContext>
        </>
      )}
    </section>
  );
}

function TargetRowSurface({
  index,
  channelName,
  model,
  missing,
  channelDisabled,
  text,
  overlay = false,
  placeholder = false,
  disabled = false,
  label,
  onRemove,
}: {
  index: number;
  channelName: string;
  model: string;
  missing: boolean;
  channelDisabled: boolean;
  text: (english: string, chinese: string) => string;
  overlay?: boolean;
  placeholder?: boolean;
  disabled?: boolean;
  label?: string;
  onRemove?: () => void;
}) {
  return (
    <div
      className={cn(
        'group/row relative flex min-w-0 cursor-default items-center gap-3 overflow-hidden rounded-lg border px-3 py-2 select-none transition-[border-color,background-color,box-shadow] duration-150 before:pointer-events-none before:absolute before:inset-y-1.5 before:left-0 before:w-0.5 before:rounded-r before:transition-colors',
        overlay
          ? 'scale-[1.01] border-sky-400/90 bg-background shadow-[0_14px_30px_-6px_rgba(15,23,42,0.22)] ring-2 ring-sky-400/25 before:bg-sky-500 dark:shadow-[0_16px_34px_-6px_rgba(0,0,0,0.6)]'
          : placeholder
            ? 'border-dashed border-sky-400/75 bg-sky-50/55 before:bg-transparent dark:bg-sky-950/30 [&>*]:opacity-25'
            : 'border-border/80 bg-background/95 before:bg-transparent hover:border-sky-300/85 hover:bg-background hover:shadow-[0_1px_4px_rgba(14,165,233,0.10)] hover:before:bg-sky-400 dark:hover:border-sky-700/80'
      )}
    >
      <span
        className={cn(
          'inline-flex h-5 min-w-6 shrink-0 items-center justify-center rounded-full px-1.5 text-[11px] font-medium tabular-nums transition-colors',
          overlay
            ? 'bg-sky-500 text-white'
            : 'bg-muted/75 text-muted-foreground group-hover/row:bg-sky-500/15 group-hover/row:text-sky-700 dark:group-hover/row:text-sky-300'
        )}
      >
        {index + 1}
      </span>
      <div className='flex min-w-0 flex-1 items-center gap-3'>
        <span
          className='min-w-0 flex-1 truncate text-sm font-medium text-foreground sm:w-44 sm:flex-none md:w-48'
          title={channelName}
        >
          {channelName}
        </span>
        <span
          className='inline-flex min-w-0 max-w-full items-center rounded-md bg-muted/60 px-2 py-0.5 font-mono text-xs text-muted-foreground'
          title={model}
        >
          <span className='truncate'>{model}</span>
        </span>
        {(missing || channelDisabled) && (
          <div className='ml-auto flex shrink-0 items-center gap-1.5'>
            {missing && (
              <span
                title={text('Missing configuration: replace or remove', '配置已缺失：请替换或移除')}
                className='inline-flex shrink-0 items-center rounded-full border border-destructive/25 bg-destructive/10 px-2 py-0.5 text-[11px] leading-none font-medium text-destructive'
              >
                {text('Missing', '配置已缺失')}
              </span>
            )}
            {channelDisabled && (
              <span className='inline-flex shrink-0 items-center rounded-full border border-amber-500/25 bg-amber-500/10 px-2 py-0.5 text-[11px] leading-none font-medium text-amber-700 dark:text-amber-300'>
                {text('Channel disabled', '渠道已停用')}
              </span>
            )}
          </div>
        )}
      </div>
      {onRemove ? (
        <Button
          type='button'
          variant='ghost'
          size='icon-sm'
          aria-label={`${text('Remove target', '移除目标')}: ${label ?? `${channelName} · ${model}`}`}
          disabled={disabled}
          onMouseDown={(event) => event.stopPropagation()}
          onTouchStart={(event) => event.stopPropagation()}
          onPointerDown={(event) => event.stopPropagation()}
          onClick={onRemove}
          className='size-7 shrink-0 text-muted-foreground/70 opacity-75 transition-[opacity,color,background-color] hover:bg-destructive/10 hover:text-destructive hover:opacity-100 group-hover/row:opacity-100 focus-visible:opacity-100'
        >
          <Trash2 className='size-3.5' />
        </Button>
      ) : (
        <span aria-hidden='true' className='size-7 shrink-0' />
      )}
    </div>
  );
}

function SortableTargetRow({
  id,
  index,
  channelName,
  model,
  label,
  missing,
  channelDisabled,
  disabled,
  text,
  onRemove,
}: {
  id: string;
  index: number;
  channelName: string;
  model: string;
  label: string;
  missing: boolean;
  channelDisabled: boolean;
  disabled: boolean;
  text: (english: string, chinese: string) => string;
  onRemove: () => void;
}) {
  const { attributes, listeners, setNodeRef, transform, transition, isDragging } = useSortable({ id, disabled });
  const style = {
    transform: CSS.Transform.toString(transform),
    transition: transition ?? 'transform 180ms cubic-bezier(0.22, 1, 0.36, 1)',
  };
  const nonDraggable = 'button, a, input, textarea, select, [role="button"], [role="link"]';
  const isInteractiveDescendant = (target: EventTarget | null, currentTarget: EventTarget | null) => {
    if (!(target instanceof Element)) return false;
    const hit = target.closest(nonDraggable);
    // Exclude currentTarget itself because dnd-kit's sortable attributes apply role="button" to the row.
    return Boolean(hit && hit !== currentTarget);
  };

  return (
    <li
      ref={setNodeRef}
      style={style}
      data-monitor-target-row='true'
      data-dragging={isDragging ? 'true' : undefined}
      className='list-none rounded-lg select-none focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-sky-400/60'
      {...attributes}
      aria-label={text(
        `Reorder target ${index + 1}: ${label}. Drag or press Space and arrow keys.`,
        `拖动排序第 ${index + 1} 项：${label}。按住拖动或按空格与方向键调整顺序。`
      )}
      onMouseDown={(event) => {
        if (disabled || isInteractiveDescendant(event.target, event.currentTarget)) return;
        listeners?.onMouseDown?.(event);
      }}
      onTouchStart={(event) => {
        if (disabled || isInteractiveDescendant(event.target, event.currentTarget)) return;
        listeners?.onTouchStart?.(event);
      }}
      onKeyDown={(event) => {
        if (disabled || event.target !== event.currentTarget) return;
        if (isDragging && event.key === 'Escape') {
          event.stopPropagation();
        }
        listeners?.onKeyDown?.(event);
      }}
    >
      <TargetRowSurface
        index={index}
        channelName={channelName}
        model={model}
        label={label}
        missing={missing}
        channelDisabled={channelDisabled}
        disabled={disabled}
        placeholder={isDragging}
        text={text}
        onRemove={onRemove}
      />
    </li>
  );
}
