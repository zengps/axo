import { Copy } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { useCopyToClipboard } from '@/hooks/use-copy-to-clipboard';
import { Button } from '@/components/ui/button';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';

export function RequestUserAgent({ value }: { value?: string | null }) {
  const { t } = useTranslation();
  const { handleCopy } = useCopyToClipboard({ text: value ?? '' });

  if (!value) return <span className='text-muted-foreground text-xs'>—</span>;

  return (
    <div className='flex max-w-64 items-center gap-1'>
      <Tooltip>
        <TooltipTrigger asChild>
          <span className='min-w-0 truncate font-mono text-xs' tabIndex={0} title={value}>
            {value}
          </span>
        </TooltipTrigger>
        <TooltipContent className='max-w-md break-all'>
          <p className='mb-1 font-medium'>{t('requests.userAgent.inbound')}</p>
          <p>{value}</p>
        </TooltipContent>
      </Tooltip>
      <Button
        type='button'
        variant='ghost'
        size='icon-sm'
        className='h-6 w-6 shrink-0'
        onClick={handleCopy}
        aria-label={t('requests.userAgent.copy')}
      >
        <Copy className='h-3 w-3' />
      </Button>
    </div>
  );
}
