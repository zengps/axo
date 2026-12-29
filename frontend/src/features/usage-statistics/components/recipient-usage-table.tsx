import { useTranslation } from 'react-i18next';
import { Loader2 } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Table, TableBody, TableCell, TableFooter, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import type { RecipientUsageStats } from '../data/usage-stats';

interface RecipientUsageTableProps {
  data?: RecipientUsageStats[];
  isLoading: boolean;
  isFetching: boolean;
  error: Error | null;
  onRetry: () => void;
  currencyCode: string;
  locale: string;
}

export function RecipientUsageTable({ data, isLoading, isFetching, error, onRetry, currencyCode, locale }: RecipientUsageTableProps) {
  const { t } = useTranslation();
  const numbers = new Intl.NumberFormat(locale);
  const currency = new Intl.NumberFormat(locale, { style: 'currency', currency: currencyCode, minimumFractionDigits: 2, maximumFractionDigits: 2 });
  const totals = (data ?? []).reduce(
    (total, row) => ({
      requestCount: total.requestCount + row.requestCount,
      totalTokens: total.totalTokens + row.totalTokens,
      totalCost: total.totalCost + row.totalCost,
    }),
    { requestCount: 0, totalTokens: 0, totalCost: 0 }
  );

  return (
    <Card className='shrink-0' aria-busy={isFetching}>
      <CardHeader>
        <CardTitle>{t('usageStats.recipient.title')}</CardTitle>
        <CardDescription>{t('usageStats.recipient.description')}</CardDescription>
        <p className='text-muted-foreground text-xs'>{t('usageStats.recipient.attribution')}</p>
      </CardHeader>
      <CardContent className='overflow-x-auto'>
        {error ? (
          <div role='alert' className='space-y-2'>
            <p className='text-destructive'>{t('usageStats.recipient.error')} {error.message}</p>
            <Button variant='outline' onClick={onRetry}>{t('common.buttons.retry')}</Button>
          </div>
        ) : isLoading ? (
          <div role='status' className='text-muted-foreground flex items-center gap-2 py-6'>
            <Loader2 className='h-4 w-4 animate-spin' />
            {t('usageStats.recipient.loading')}
          </div>
        ) : !data?.length ? (
          <p className='text-muted-foreground py-6 text-center'>{t('usageStats.recipient.empty')}</p>
        ) : (
          <>
            {isFetching && <p role='status' className='text-muted-foreground mb-2 text-sm'>{t('usageStats.recipient.loading')}</p>}
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t('usageStats.recipient.label')}</TableHead>
                  <TableHead className='text-right'>{t('usageStats.recipient.requests')}</TableHead>
                  <TableHead className='text-right'>{t('usageStats.recipient.tokens')}</TableHead>
                  <TableHead className='text-right'>{t('usageStats.recipient.cost')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {data.map((row) => (
                  <TableRow key={row.recipientLabel === null ? 'unassigned' : `recipient:${row.recipientLabel}`}>
                    <TableCell className='max-w-64 whitespace-normal break-words font-medium'>
                      {row.recipientLabel ?? t('usageStats.recipient.unassigned')}
                    </TableCell>
                    <TableCell className='text-right tabular-nums'>{numbers.format(row.requestCount)}</TableCell>
                    <TableCell className='text-right tabular-nums'>{numbers.format(row.totalTokens)}</TableCell>
                    <TableCell className='text-right tabular-nums'>{currency.format(row.totalCost)}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
              <TableFooter>
                <TableRow>
                  <TableCell>{t('usageStats.recipient.total')}</TableCell>
                  <TableCell className='text-right tabular-nums'>{numbers.format(totals.requestCount)}</TableCell>
                  <TableCell className='text-right tabular-nums'>{numbers.format(totals.totalTokens)}</TableCell>
                  <TableCell className='text-right tabular-nums'>{currency.format(totals.totalCost)}</TableCell>
                </TableRow>
              </TableFooter>
            </Table>
          </>
        )}
      </CardContent>
    </Card>
  );
}
