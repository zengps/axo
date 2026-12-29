import { ChevronDown } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';
import { errorMessage } from '../data/groups';
import type { RecentRoutingRequest } from '../data/groups';

export function RecentRouting({ requests, selectedRequestId, onSelect, loading, error }: {
  requests: RecentRoutingRequest[];
  selectedRequestId?: number;
  onSelect: (request: RecentRoutingRequest) => void;
  loading: boolean;
  error?: unknown;
}) {
  const { t } = useTranslation();
  return (
    <div className='min-w-0 space-y-3'>
      <div className='flex items-center justify-between gap-2'>
        <div><h3 className='text-sm font-medium'>{t('axoGroups.recent.title')}</h3><p className='text-muted-foreground mt-0.5 text-xs'>{t('axoGroups.recent.shortHint')}</p></div>
        <span className='text-muted-foreground shrink-0 text-xs'>{requests.length} / 12</span>
      </div>
      {loading && <p role='status' className='text-muted-foreground text-sm'>{t('axoGroups.recent.loading')}</p>}
      {!!error && <p role='alert' className='break-words rounded-lg border border-destructive/40 p-3 text-sm text-destructive'>{t('axoGroups.recent.error')} {errorMessage(error)}</p>}
      {!loading && !error && requests.length === 0 && <p className='text-muted-foreground rounded-lg border border-dashed p-4 text-sm'>{t('axoGroups.recent.empty')}</p>}
      <div className='divide-y overflow-hidden rounded-lg border'>
        {requests.map((request) => (
          <details key={request.request_id} className='group/request min-w-0'>
            <summary className='flex cursor-pointer list-none items-center gap-3 px-3 py-2.5 text-sm hover:bg-muted/50 [&::-webkit-details-marker]:hidden'>
              <span className='text-muted-foreground shrink-0 text-xs'>{t('axoGroups.recent.request', { id: request.request_id })}</span>
              <span className='min-w-0 flex-1 truncate'>{request.executions.length ? request.executions.at(-1)?.channel_name || t('axoGroups.member.unknown') : t('axoGroups.recent.notSelected')}</span>
              <time dateTime={request.created_at} title={new Date(request.created_at).toLocaleString()} className='text-muted-foreground hidden shrink-0 text-xs sm:inline'>{new Date(request.created_at).toLocaleTimeString()}</time>
              <span className='text-muted-foreground shrink-0 text-xs'>{t(`axoGroups.requestStatus.${request.status}`, { defaultValue: request.status })}</span>
              <ChevronDown className='text-muted-foreground size-4 shrink-0 transition-transform group-open/request:rotate-180' aria-hidden='true' />
            </summary>
            <div className='space-y-2 border-t bg-muted/20 px-3 py-3 text-xs'>
              <div className='flex flex-wrap gap-x-4 gap-y-1'><span>{request.api_key_name || '—'}</span><span>{request.stream ? t('axoGroups.scope.stream') : t('axoGroups.scope.nonStream')}</span><span>{request.trace_id ? `Trace · ${request.trace_id}` : request.thread_id ? `Thread · ${request.thread_id}` : t('axoGroups.recent.noSession')}</span></div>
              <p className='break-words'>{request.executions.length === 0 ? t('axoGroups.recent.notSelected') : request.executions.map((execution) => `${execution.channel_name || t('axoGroups.member.unknown')} · ${t(`axoGroups.requestStatus.${execution.status}`, { defaultValue: execution.status })}`).join(' → ')}</p>
              <Button type='button' size='sm' variant={selectedRequestId === request.request_id ? 'secondary' : 'outline'} disabled={!request.api_path || !request.api_key_id || (!request.trace_id && !request.thread_id)} onClick={() => onSelect(request)} aria-label={t('axoGroups.recent.sessionAction', { id: request.request_id, action: t(selectedRequestId === request.request_id ? 'axoGroups.recent.selected' : 'axoGroups.recent.useSession') })} className='h-7 text-xs'>{selectedRequestId === request.request_id ? t('axoGroups.recent.selected') : t('axoGroups.recent.useSession')}</Button>
            </div>
          </details>
        ))}
      </div>
    </div>
  );
}
