import { useTranslation } from 'react-i18next';
import { formatUserName } from '@/lib/utils';
import { Badge } from '@/components/ui/badge';
import type { Request } from '../data/schema';

export function RequestCaller({ request, detailed = false }: { request: Pick<Request, 'source' | 'apiKey'>; detailed?: boolean }) {
  const { t } = useTranslation();
  if (request.source !== 'api') {
    return <Badge variant='secondary'>{t(`requests.source.${request.source}`)}</Badge>;
  }

  const creatorName = formatUserName(request.apiKey?.user?.firstName, request.apiKey?.user?.lastName);
  const recipientLabel = request.apiKey?.recipientLabel;
  const keyName = request.apiKey?.name;
  // The legacy email field is the account username. This identifies omp's creator, never its recipient.
  const dedicatedCreator = !recipientLabel && keyName === 'omp' ? request.apiKey?.user?.email?.trim() : undefined;
  const displayName = recipientLabel || dedicatedCreator;
  const attribution = recipientLabel
    ? t('requests.caller.recipient', { label: recipientLabel })
    : t('requests.caller.unassigned');
  const creator = creatorName ? t('requests.caller.creator', { name: creatorName }) : '';
  const hint = recipientLabel
    ? t('requests.caller.recipientHint')
    : dedicatedCreator
      ? t('requests.caller.dedicatedKeyHint', { name: dedicatedCreator })
      : t('requests.caller.unassignedHint');
  const tooltip = [attribution, keyName, creator, hint].filter(Boolean).join('\n');
  return (
    <div className='min-w-0 max-w-64' title={tooltip}>
      <div className='flex min-w-0 items-center gap-1 text-sm'>
        {displayName && <span className='max-w-32 truncate font-medium'>{displayName}</span>}
        {displayName && keyName && <span className='text-muted-foreground shrink-0'>·</span>}
        {keyName && <span className={`min-w-0 truncate ${displayName ? 'text-muted-foreground' : 'font-medium'}`}>{keyName}</span>}
        {!recipientLabel && !keyName && <span className='truncate text-muted-foreground'>{attribution}</span>}
      </div>
      {detailed && (
        <div className='text-muted-foreground mt-1 space-y-0.5 text-xs'>
          {creator && <p>{creator}</p>}
          <p>{hint}</p>
        </div>
      )}
    </div>
  );
}
