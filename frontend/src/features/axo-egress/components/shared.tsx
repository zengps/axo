import type { ReactNode } from 'react';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { cn } from '@/lib/utils';
import { useTranslation } from 'react-i18next';
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert';
import { Button } from '@/components/ui/button';
import { errorMessage } from '../data/egress';

export function ErrorNotice({ error, onRetry }: { error: unknown; onRetry?: () => void }) {
  const { t } = useTranslation();
  return (
    <Alert variant='destructive'>
      <AlertTitle>{t('axoEgress.requestFailed')}</AlertTitle>
      <AlertDescription className='break-words'>
        {errorMessage(error)}
        {onRetry && <Button type='button' size='sm' variant='outline' className='cursor-default' onClick={onRetry}>{t('axoEgress.retry')}</Button>}
      </AlertDescription>
    </Alert>
  );
}

// Do not expose proxy credentials in summary cards; the account editor retains the full editable value.
export function proxyLabel(value: string): string {
  try {
    const url = new URL(value);
    if (url.username || url.password) {
      url.username = '***';
      url.password = '';
    }
    return url.toString();
  } catch {
    return value.replace(/\/\/[^/]*@/, '//***@');
  }
}

export function EgressHint({ content, children, className }: { content?: ReactNode; children: ReactNode; className?: string }) {
  if (!content) return <span className={cn('min-w-0 cursor-default', className)}>{children}</span>;
  return <Tooltip>
    <TooltipTrigger asChild><span tabIndex={0} className={cn('min-w-0 cursor-default', className)}>{children}</span></TooltipTrigger>
    <TooltipContent sideOffset={7} collisionPadding={12} className='max-w-[min(28rem,calc(100vw-2rem))] whitespace-pre-wrap [overflow-wrap:anywhere]'>{content}</TooltipContent>
  </Tooltip>;
}

export function ProxyDisplay({ value, className }: { value: string; className?: string }) {
  const { t } = useTranslation();
  const displayClass = cn('block min-w-0 max-w-full text-left whitespace-normal [overflow-wrap:anywhere]', className);
  if (value === 'scoped_only') return <span className={displayClass}>{t('axoEgress.source.scoped_only')}</span>;
  if (!value || value === 'direct' || value === 'unconfigured') return <span className={displayClass}>{t(value === 'direct' ? 'axoEgress.source.direct' : 'axoEgress.source.unconfigured')}</span>;
  const full = proxyLabel(value);
  let short = full;
  try { short = new URL(value).host; } catch { /* Preserve the redacted non-URL value. */ }
  return <EgressHint content={full} className={cn(displayClass, 'font-mono')}>{short}</EgressHint>;
}

export function EgressExit({ value, source, label }: { value?: string; source?: string; label?: string }) {
  const { t } = useTranslation();
  const visibleSource = source && source !== 'channel' && source !== 'scoped_only' ? t(`axoEgress.source.${source}`, { defaultValue: source }) : undefined;
  return (
    <div data-egress-exit='' className='min-w-0 space-y-0.5 text-left'>
      {(label || visibleSource) && <p className='text-muted-foreground text-sm [overflow-wrap:anywhere]'>
        {label}{label && visibleSource && ' · '}{visibleSource}
      </p>}
      <ProxyDisplay value={value || 'unconfigured'} className='text-base' />
    </div>
  );
}

export const egressControlsClassName = 'cursor-default [&_button]:cursor-default [&_a]:cursor-default [&_[role=button]]:cursor-default [&_[role=tab]]:cursor-default [&_summary]:cursor-default [&_[data-drag-area]]:cursor-default [&_select]:cursor-default';

export const selectClassName = 'border-input bg-background text-foreground focus-visible:ring-ring h-10 w-full min-w-0 cursor-default rounded-md border px-3 text-base font-medium focus-visible:outline-none focus-visible:ring-2 disabled:opacity-50';
