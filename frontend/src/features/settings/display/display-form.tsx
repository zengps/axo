import { type ElementType, type FormEvent, useId, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { Circle, Eye, EyeOff, PanelLeft } from 'lucide-react';
import { useAvailableSidebarData } from '@/sidebar';
import { useSidebarPreferences } from '@/stores/sidebarPreferences';
import type { NavGroup } from '@/components/layout/types';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { cn } from '@/lib/utils';

interface DisplayRoute {
  title: string;
  url: string;
  icon?: ElementType;
}

interface DisplayGroup {
  title: string;
  routes: DisplayRoute[];
}

export function DisplayForm({ scrollable = false, onSaved }: { scrollable?: boolean; onSaved?: () => void }) {
  const { navGroups, userId } = useAvailableSidebarData();
  return <ScopedDisplayForm key={userId} userId={userId} navGroups={navGroups} scrollable={scrollable} onSaved={onSaved} />;
}

interface ScopedDisplayFormProps {
  userId: string | undefined;
  navGroups: NavGroup[];
  scrollable: boolean;
  onSaved?: () => void;
}

function getDisplayGroups(navGroups: NavGroup[]): DisplayGroup[] {
  return navGroups
    .map((group) => ({
      title: group.title,
      routes: group.items.flatMap((item) => {
        if (item.isDisabled) return [];
        if (item.items) {
          return item.items.flatMap((child) => {
            if (child.isDisabled || typeof child.url !== 'string') return [];
            return [{ title: child.title, url: child.url, icon: child.icon ?? item.icon }];
          });
        }
        return typeof item.url === 'string' ? [{ title: item.title, url: item.url, icon: item.icon }] : [];
      }),
    }))
    .filter((group) => group.routes.length > 0);
}

function SidebarPreview({ groups, draft, compact = false }: { groups: DisplayGroup[]; draft: string[]; compact?: boolean }) {
  const { t } = useTranslation();
  const content = (
    <div className='space-y-3' data-testid='sidebar-display-preview-content'>
      {groups.map((group) => {
        const visibleRoutes = group.routes.filter((route) => !draft.includes(route.url));
        if (visibleRoutes.length === 0) return null;
        return (
          <section key={group.title} className='space-y-1.5'>
            <h4 className='px-2 text-[10px] font-semibold tracking-wider text-muted-foreground uppercase'>{group.title}</h4>
            <div className='space-y-0.5'>
              {visibleRoutes.map((route) => {
                const Icon = route.icon ?? Circle;
                return (
                  <div key={route.url} className='flex min-w-0 items-center gap-2 rounded-md px-2 py-1.5 text-xs'>
                    <Icon aria-hidden='true' className='size-3.5 shrink-0 text-muted-foreground' />
                    <span className='truncate'>{route.title}</span>
                  </div>
                );
              })}
            </div>
          </section>
        );
      })}
      {!groups.some((group) => group.routes.some((route) => !draft.includes(route.url))) && (
        <p className='px-2 py-4 text-center text-xs text-muted-foreground'>{t('sidebarDisplay.previewEmpty')}</p>
      )}
    </div>
  );

  if (compact) {
    return (
      <details className='rounded-xl border bg-muted/20 @min-[620px]:hidden'>
        <summary className='flex cursor-pointer list-none items-center gap-2 px-3 py-2.5 text-sm font-medium [&::-webkit-details-marker]:hidden'>
          <PanelLeft aria-hidden='true' className='size-4 text-muted-foreground' />
          <span>{t('sidebarDisplay.preview')}</span>
          <span className='ml-auto text-xs text-muted-foreground'>{t('sidebarDisplay.previewHint')}</span>
        </summary>
        <div className='border-t px-2 py-3'>{content}</div>
      </details>
    );
  }

  return (
    <aside className='hidden self-start rounded-xl border bg-muted/25 p-3 @min-[620px]:block' aria-label={t('sidebarDisplay.preview')} data-testid='sidebar-display-preview'>
      <div className='mb-3 flex items-center gap-2 px-2'>
        <PanelLeft aria-hidden='true' className='size-4 text-muted-foreground' />
        <h3 className='text-sm font-semibold'>{t('sidebarDisplay.preview')}</h3>
      </div>
      {content}
    </aside>
  );
}

function ScopedDisplayForm({ userId, navGroups, scrollable, onSaved }: ScopedDisplayFormProps) {
  const { t } = useTranslation();
  const { hiddenRoutes, canPersist, saveHiddenRoutes } = useSidebarPreferences(userId);
  const [draft, setDraft] = useState<string[]>(() => [...hiddenRoutes]);
  const formId = useId();
  const groups = useMemo(() => getDisplayGroups(navGroups), [navGroups]);
  const allRoutes = useMemo(() => groups.flatMap((group) => group.routes), [groups]);
  const visibleCount = allRoutes.filter((route) => !draft.includes(route.url)).length;
  const hiddenCount = allRoutes.length - visibleCount;
  const hasChanges = draft.length !== hiddenRoutes.length || draft.some((route) => !hiddenRoutes.includes(route));

  function handleSave(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!canPersist || !hasChanges) return;
    if (saveHiddenRoutes(draft)) {
      toast.success(t('sidebarDisplay.saved'));
      onSaved?.();
    } else {
      toast.error(t('sidebarDisplay.saveFailed'));
    }
  }

  function handleReset() {
    setDraft([]);
  }

  const editor = (
    <div className='@container space-y-5'>
      <div className='flex flex-wrap items-end justify-between gap-x-4 gap-y-2'>
        <div>
          <p className='text-sm font-medium'>{t('sidebarDisplay.summary')}</p>
          <p className='text-xs text-muted-foreground'>
            {t('sidebarDisplay.counts', { visible: visibleCount, hidden: hiddenCount, total: allRoutes.length })}
          </p>
        </div>
        {!canPersist && <p className='text-xs text-destructive'>{t('sidebarDisplay.unavailable')}</p>}
      </div>

      <SidebarPreview groups={groups} draft={draft} compact />
      <div className='grid items-start gap-5 @min-[620px]:grid-cols-[minmax(0,1fr)_minmax(12rem,13.5rem)]'>
        <div className='min-w-0'>
          <div className='grid items-start gap-4 @min-[780px]:grid-cols-2'>
            {groups.map((group) => (
              <fieldset key={group.title} className='min-w-0 space-y-2'>
                <legend className='px-1 text-sm font-semibold'>{group.title}</legend>
                <div className='space-y-1.5'>
                  {group.routes.map((route, routeIndex) => {
                    const visible = !draft.includes(route.url);
                    const id = `${formId}-${route.url.replace(/[^a-zA-Z0-9_-]/g, '-')}-${routeIndex}`;
                    const Icon = route.icon ?? Circle;
                    return (
                      <label
                        key={`${route.url}-${routeIndex}`}
                        htmlFor={id}
                        className={cn(
                          'group flex min-h-12 cursor-pointer items-center gap-2.5 rounded-lg border px-2.5 py-1.5 transition-colors focus-within:ring-2 focus-within:ring-ring/50',
                          visible ? 'bg-background hover:bg-accent/50' : 'border-dashed bg-muted/45 text-muted-foreground hover:bg-muted/70'
                        )}
                      >
                        <span
                          aria-hidden='true'
                          className={cn('flex size-8 shrink-0 items-center justify-center rounded-md', visible ? 'bg-primary/10 text-primary' : 'bg-muted text-muted-foreground')}
                        >
                          <Icon className='size-4' />
                        </span>
                        <span className='min-w-0 flex-1'>
                          <span className='block truncate text-sm font-medium'>{route.title}</span>
                          <span className='flex items-center gap-1 text-xs text-muted-foreground'>
                            {visible ? <Eye aria-hidden='true' className='size-3' /> : <EyeOff aria-hidden='true' className='size-3' />}
                            {visible ? t('sidebarDisplay.visible') : t('sidebarDisplay.hidden')}
                          </span>
                        </span>
                        <Checkbox
                          id={id}
                          data-sidebar-route={route.url}
                          aria-label={route.title}
                          aria-checked={visible}
                          checked={visible}
                          onCheckedChange={(checked) => {
                            setDraft((routes) => (checked === true ? routes.filter((item) => item !== route.url) : [...routes, route.url]));
                          }}
                        />
                      </label>
                    );
                  })}
                </div>
              </fieldset>
            ))}
          </div>
        </div>
        <SidebarPreview groups={groups} draft={draft} />
      </div>
    </div>
  );

  const actions = (
    <div className={cn('flex flex-wrap items-center justify-end gap-2', scrollable && 'shrink-0 border-t bg-background px-4 py-3 sm:px-6')}>
      <p className='mr-auto max-w-lg text-xs text-muted-foreground'>{t('sidebarDisplay.scope')}</p>
      <Button type='button' variant='outline' data-testid='sidebar-display-reset' disabled={!canPersist || draft.length === 0} onClick={handleReset}>
        {t('sidebarDisplay.reset')}
      </Button>
      <Button type='submit' data-testid='sidebar-display-save' disabled={!canPersist || !hasChanges}>
        {t('sidebarDisplay.save')}
      </Button>
    </div>
  );

  return (
    <form onSubmit={handleSave} data-testid='sidebar-display-settings' className={scrollable ? 'flex min-h-0 flex-1 flex-col' : 'space-y-5'}>
      {scrollable ? <div className='min-h-0 flex-1 overflow-y-auto px-4 py-4 sm:px-6'>{editor}</div> : editor}
      {actions}
    </form>
  );
}
