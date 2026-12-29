import { useState } from 'react';
import { Check, Copy } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';

export function MetadataValue({ label, value, copyable = true }: { label: string; value?: string; copyable?: boolean }) {
  const { t } = useTranslation();
  const [copied, setCopied] = useState(false);
  const [error, setError] = useState(false);
  return (
    <div className='min-w-0 max-w-full space-y-1 text-left'>
      <div className='flex min-w-0 items-center justify-between gap-2'>
        <span className='text-muted-foreground min-w-0 text-sm [overflow-wrap:anywhere]'>{label}</span>
        {copyable && value && <Button type='button' variant='ghost' size='icon' className='size-7 shrink-0 cursor-default' aria-label={`${t('axoEgress.metadata.copy')} ${label}`} onClick={async () => {
          try { await navigator.clipboard.writeText(value); setCopied(true); setError(false); }
          catch { setCopied(false); setError(true); }
        }}>{copied ? <Check className='size-3.5' /> : <Copy className='size-3.5' />}</Button>}
      </div>
      <p className='min-w-0 select-text font-mono text-sm leading-relaxed whitespace-pre-wrap [overflow-wrap:anywhere]'>{value || t('axoEgress.profile.unmeasured')}</p>
      {error && <p role='alert' className='text-destructive text-sm'>{t('axoEgress.metadata.copyFailed')}</p>}
    </div>
  );
}
