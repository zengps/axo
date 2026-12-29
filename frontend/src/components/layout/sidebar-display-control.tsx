import { useState } from 'react';
import { SlidersHorizontal } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { DisplayForm } from '@/features/settings/display/display-form';
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from '@/components/ui/dialog';

export function SidebarDisplayControl() {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  const label = t('sidebarDisplay.customize');

  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger asChild>
        <button
          type='button'
          data-testid='sidebar-display-customize'
          aria-label={label}
          title={label}
          className='relative inline-flex size-6 shrink-0 cursor-pointer items-center justify-center rounded-full border border-sidebar-border bg-sidebar text-sidebar-foreground/70 outline-none after:absolute after:-inset-1 hover:border-sidebar-foreground/40 hover:bg-sidebar-accent hover:text-sidebar-accent-foreground focus-visible:ring-2 focus-visible:ring-sidebar-ring'
        >
          <SlidersHorizontal aria-hidden='true' className='size-3.5' />
        </button>
      </DialogTrigger>
      <DialogContent
        data-testid='sidebar-display-dialog'
        className='grid max-h-[calc(100dvh-1rem)] min-h-0 grid-rows-[auto_minmax(0,1fr)] gap-0 overflow-hidden p-0 sm:max-w-[min(64rem,calc(100%-2rem))]'
      >
        <DialogHeader className='shrink-0 border-b px-4 py-4 pr-12 sm:px-6'>
          <DialogTitle className='text-base'>{t('sidebarDisplay.title')}</DialogTitle>
          <DialogDescription className='text-xs'>{t('sidebarDisplay.description')}</DialogDescription>
        </DialogHeader>
        <DisplayForm key={open ? 'open' : 'closed'} scrollable onSaved={() => setOpen(false)} />
      </DialogContent>
    </Dialog>
  );
}
