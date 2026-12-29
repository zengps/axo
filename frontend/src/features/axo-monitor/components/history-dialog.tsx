import { useId, useState } from 'react';
import { RefreshCw } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Label } from '@/components/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import { targetKey, useMonitorHistory, type Catalog, type Sample, type Target, type TaskView } from '../data/monitor';
import { formatLatency, formatTime, modeLabel, useMonitorText } from '../lib/labels';
import { ErrorNotice, SampleDialog, sampleOutcome, targetLabel } from './shared';

export function HistoryDialog({ task, catalog, initialTarget, onClose }: {
  task: TaskView;
  catalog?: Catalog;
  initialTarget?: Target;
  onClose: () => void;
}) {
  const { text, locale } = useMonitorText();
  const id = useId();
  const [selected, setSelected] = useState<Target | undefined>(initialTarget);
  const [sample, setSample] = useState<Sample | null>(null);
  const history = useMonitorHistory(task.id, selected);
  // An old selected target can still have retained samples after task configuration changes.
  const targets = [...task.targets];
  if (selected && !targets.some((target) => targetKey(target) === targetKey(selected))) targets.push(selected);
  const samples = history.data?.pages.flatMap((page) => page.samples) ?? [];
  const seenSampleIds = new Set<string>();
  const uniqueSamples: Sample[] = [];
  for (const item of samples) {
    if (!seenSampleIds.has(item.id)) {
      seenSampleIds.add(item.id);
      uniqueSamples.push(item);
    }
  }
  const total = history.data?.pages[0]?.total ?? 0;

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className='min-w-0 p-4 sm:max-w-[calc(100vw-4rem)] lg:max-w-7xl'>
        <DialogHeader>
          <DialogTitle className='break-words'>{text('24-hour probe history', '24 小时探针历史')} · {task.name}</DialogTitle>
          <DialogDescription>{text('Newest first. All retained rolling 24-hour samples are available, including removed targets. Choose Details for the full reply, error and captured question/answer; load more for older samples.', '按最新优先排列。可查看全部滚动 24 小时保留样本，含已移除目标。点击详情查看完整回复、错误及已捕获的问题／答案；加载更多查看更早样本。')}</DialogDescription>
        </DialogHeader>
        <div className='flex flex-wrap items-end gap-3'>
          <div className='min-w-0 w-full space-y-2 sm:w-auto sm:flex-1'>
            <Label htmlFor={`${id}-scope`}>{text('History scope', '历史范围')}</Label>
            <Select value={selected ? targetKey(selected) : 'all'} onValueChange={(value) => setSelected(value === 'all' ? undefined : targets.find((target) => targetKey(target) === value))}>
              <SelectTrigger id={`${id}-scope`} className='h-auto min-h-9 w-full whitespace-normal text-left [&_span]:min-w-0 [&_span]:break-words'><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value='all'>{text('All targets (including removed targets)', '全部目标（含已移除目标）')}</SelectItem>
                {targets.map((target) => <SelectItem className='max-w-full whitespace-normal break-words' key={targetKey(target)} value={targetKey(target)}>{targetLabel(target, catalog, task)}</SelectItem>)}
              </SelectContent>
            </Select>
          </div>
          <Button type='button' variant='outline' disabled={history.isFetching} onClick={() => { void history.refetch(); }}><RefreshCw />{text('Refresh', '刷新')}</Button>
        </div>
        {history.error && <ErrorNotice error={history.error} onRetry={() => { void history.refetch(); }} />}
        {history.isLoading && <p role='status' className='py-6 text-center text-sm text-muted-foreground'>{text('Loading probe history…', '正在加载探针历史…')}</p>}
        {history.data && <>
          <p className='text-sm text-muted-foreground'>{text('Loaded', '已加载')} {uniqueSamples.length.toLocaleString(locale)} / {total.toLocaleString(locale)} {text('samples in the last 24 hours', '条最近 24 小时样本')}</p>
          <div className='min-w-0 max-w-full max-h-[55dvh] overflow-auto rounded-md border'>
            <Table>
              <TableHeader className='sticky top-0 z-10 bg-background'>
                <TableRow>
                  <TableHead>{text('Timestamp', '时间')}</TableHead>
                  <TableHead>{text('Target', '目标')}</TableHead>
                  <TableHead>{text('Mode', '模式')}</TableHead>
                  <TableHead>{text('Source', '来源')}</TableHead>
                  <TableHead>{text('Outcome', '结果')}</TableHead>
                  <TableHead>{text('Latency', '延迟')}</TableHead>
                  <TableHead>{text('Details', '详情')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {uniqueSamples.length === 0 && <TableRow><TableCell colSpan={7} className='py-8 text-center text-muted-foreground'>{text('No probes for this scope in the last 24 hours.', '此范围在最近 24 小时内没有探针样本。')}</TableCell></TableRow>}
                {uniqueSamples.map((item) => <TableRow key={item.id}>
                  <TableCell className='align-top'><time dateTime={new Date(item.probed_at).toISOString()}>{formatTime(item.probed_at, locale)}</time></TableCell>
                  <TableCell className='min-w-44 max-w-64 whitespace-normal break-words align-top'>
                    <p className='font-medium'>{item.channel_name}</p>
                    <p className='text-muted-foreground font-mono text-xs break-all'>{item.target.model}</p>
                  </TableCell>
                  <TableCell className='max-w-52 whitespace-normal align-top'>
                    <p>{modeLabel(item.mode, text)}</p>
                    {item.mode === 'iq' && (item.question_title || item.question) && (
                      <p className='text-muted-foreground line-clamp-1 text-xs break-words' title={item.question || item.question_title}>
                        {item.question_title || item.question}
                      </p>
                    )}
                  </TableCell>
                  <TableCell className='align-top'>{item.source === 'manual' ? text('Manual', '手动') : item.source === 'scheduled' ? text('Scheduled', '定时') : item.source}</TableCell>
                  <TableCell className='whitespace-normal align-top'>{sampleOutcome(item, text)}</TableCell>
                  <TableCell className='align-top'>{formatLatency(item.latency_ms, locale)}</TableCell>
                  <TableCell className='align-top'><Button type='button' size='sm' variant='outline' aria-label={`${text('View sample details', '查看样本详情')}: ${formatTime(item.probed_at, locale)} · ${item.target.model}`} onClick={() => setSample(item)}>{text('Details', '详情')}</Button></TableCell>
                </TableRow>)}
              </TableBody>
            </Table>
          </div>
          {history.hasNextPage && <Button type='button' variant='outline' disabled={history.isFetching} onClick={() => { void history.fetchNextPage(); }}>
            {history.isFetchingNextPage ? text('Loading more…', '正在加载更多…') : text('Load 200 more samples', '再加载 200 条样本')}
          </Button>}
        </>}
        <DialogFooter><Button type='button' variant='outline' onClick={onClose}>{text('Close', '关闭')}</Button></DialogFooter>
      </DialogContent>
      {sample && <SampleDialog sample={sample} onClose={() => setSample(null)} />}
    </Dialog>
  );
}
