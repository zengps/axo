import { useTranslation } from 'react-i18next';
import { Badge } from '@/components/ui/badge';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import type { EgressTransport } from '../data/egress';
import { EgressExit } from './shared';

function metric(value: number | undefined): string {
  return value == null ? '—' : `${(value / 1000).toFixed(2)} s`;
}

function count(value: number): string {
  return value.toLocaleString();
}

export function TransportStats({ items }: { items: EgressTransport[] }) {
  const { t } = useTranslation();

  return (
    <div className='bg-card min-w-0 overflow-x-auto rounded-xl border' data-testid='egress-transport-table'>
      <Table className='min-w-[72rem]'>
        <TableHeader className='cursor-default'>
          <TableRow>
            <TableHead>{t('axoEgress.runtime.model')}</TableHead>
            <TableHead>{t('axoEgress.runtime.exit')}</TableHead>
            <TableHead>{t('axoEgress.runtime.installation')}</TableHead>
            <TableHead>{t('axoEgress.runtime.session')}</TableHead>
            <TableHead>{t('axoEgress.runtime.sent')}</TableHead>
            <TableHead>{t('axoEgress.runtime.recorded')}</TableHead>
            <TableHead>{t('axoEgress.runtime.sessions')}</TableHead>
            <TableHead>{t('axoEgress.runtime.failed')}</TableHead>
            <TableHead>{t('axoEgress.runtime.avgDuration')}</TableHead>
            <TableHead>{t('axoEgress.runtime.avgFirstToken')}</TableHead>
            <TableHead>{t('axoEgress.runtime.lastExchange')}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {items.length === 0 && <TableRow><TableCell colSpan={11} className='text-muted-foreground h-16 whitespace-normal'>{t('axoEgress.diagnostics.noTransportHint')}</TableCell></TableRow>}
          {items.map((item) => {
            const kind = item.kind === 'claude-code' || item.kind === 'codex-cli' || item.kind === 'plain' ? item.kind : 'other';
            const path = item.stack === 'inference' || item.stack === 'auxiliary' ? item.stack : 'other';
            const outcome = item.latest_outcome ? t(`axoEgress.diagnostics.outcome.${item.latest_outcome}`, { defaultValue: item.latest_outcome }) : '';
            return (
              <TableRow key={`${item.stack}:${item.channel_id}:${item.generation}`} data-testid='egress-transport' data-channel-id={item.channel_id} data-kind={item.kind}>
                <TableCell className='min-w-40 align-top whitespace-normal'>
                  <p className='font-semibold'>{item.channel_name}</p>
                  <p className='text-muted-foreground text-xs'>{t(`axoEgress.diagnostics.kind.${kind}`)} · {t(`axoEgress.diagnostics.path.${path}`)}</p>
                  {item.in_flight > 0 && <Badge variant='outline' className='mt-1'>{t('axoEgress.runtime.inFlight', { count: item.in_flight })}</Badge>}
                </TableCell>
                <TableCell className='align-top'><EgressExit value={item.proxy} /></TableCell>
                <TableCell className='align-top font-mono text-xs'>{item.installation_id || '—'}</TableCell>
                <TableCell className='align-top font-mono text-xs'>{item.session || '—'}</TableCell>
                <TableCell className='align-top tabular-nums'>{count(item.sent)}</TableCell>
                <TableCell className='align-top tabular-nums'>{count(item.recorded)}</TableCell>
                <TableCell className='align-top tabular-nums'>{count(item.sessions)}</TableCell>
                <TableCell className='align-top tabular-nums'>{count(item.failed)}</TableCell>
                <TableCell className='align-top tabular-nums'>{metric(item.avg_duration_ms)}</TableCell>
                <TableCell className='align-top tabular-nums'>{metric(item.avg_first_token_ms)}</TableCell>
                <TableCell className='min-w-44 align-top text-xs'>
                  {item.latest_at ? <>
                    <p>{[item.latest_status, outcome].filter(Boolean).join(' · ')}</p>
                    <time className='text-muted-foreground' dateTime={item.latest_at}>{new Date(item.latest_at).toLocaleString()}</time>
                  </> : t('axoEgress.runtime.notObserved')}
                </TableCell>
              </TableRow>
            );
          })}
        </TableBody>
      </Table>
    </div>
  );
}
