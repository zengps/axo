import { useLayoutEffect, useRef, useState } from 'react';
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { cn } from '@/lib/utils';
import { probeNoticeReason } from '@/lib/probe-notice';
import type { Catalog, Row, Sample, Target, TaskView } from '../data/monitor';
import { errorMessage, formatLatency, formatTime, modeLabel, useMonitorText } from '../lib/labels';

export function ErrorNotice({ error, onRetry }: { error: unknown; onRetry?: () => void }) {
  const { text } = useMonitorText();
  return (
    <Alert variant='destructive'>
      <AlertTitle>{text('Request failed', '请求失败')}</AlertTitle>
      <AlertDescription className='whitespace-pre-wrap break-words'>
        {errorMessage(error)}
        {onRetry && <Button type='button' size='sm' variant='outline' onClick={onRetry}>{text('Retry', '重试')}</Button>}
      </AlertDescription>
    </Alert>
  );
}

export function resolveTargetParts(target: Target, catalog?: Catalog, task?: TaskView): { channelName: string; model: string } {
  const channel = catalog?.channels.find((item) => item.id === target.channel_id);
  const row = task?.rows.find((item) => item.target.channel_id === target.channel_id
    && item.target.model === target.model && item.target.credential_id === target.credential_id);
  const channelName = (channel?.name ?? row?.channel_name ?? '—').trim() || '—';
  return { channelName, model: target.model };
}

export function targetLabel(target: Target, catalog?: Catalog, task?: TaskView): string {
  const { channelName, model } = resolveTargetParts(target, catalog, task);
  return `${channelName} · ${model}`;
}

export function sampleOutcome(sample: Sample, text: (english: string, chinese: string) => string): string {
  if (!sample.ok) return probeNoticeReason(sample.error) !== null ? text('Probe not applicable', '探针不适用') : text('Failed', '失败');
  if (sample.mode !== 'iq') return text('Response OK', '响应成功');
  if (sample.iq_correct === true) return text('Response OK · answer correct', '响应成功 · 答案正确');
  if (sample.iq_correct === false) return text('Response OK · answer incorrect', '响应成功 · 答案错误');
  return text('Response OK · answer not checked', '响应成功 · 答案未校验');
}

export function AnswerCheckBadge({ sample }: { sample: Sample }) {
  const { text } = useMonitorText();
  if (sample.mode !== 'iq') return <span className='text-muted-foreground'>—</span>;
  return (
    <Badge variant={sample.iq_correct === true ? 'secondary' : sample.iq_correct === false ? 'destructive' : 'outline'}>
      {sample.iq_correct === true ? text('Correct', '正确')
        : sample.iq_correct === false ? text('Incorrect', '错误') : text('Not checked', '未校验')}
    </Badge>
  );
}

export function SampleDetails({ sample }: { sample: Sample }) {
  const { text, locale } = useMonitorText();
  const notice = !sample.ok ? probeNoticeReason(sample.error) : null;
  return (
    <div className='space-y-3 text-sm'>
      <div className='flex flex-wrap items-center gap-2'>
        <Badge variant={sample.ok ? 'secondary' : notice !== null ? 'outline' : 'destructive'}>{sample.ok ? 'OK' : sampleOutcome(sample, text)}</Badge>
        <Badge variant='outline'>{modeLabel(sample.mode, text)}</Badge>
        <Badge variant='outline'>{sample.source === 'manual' ? text('Manual', '手动') : sample.source === 'scheduled' ? text('Scheduled', '定时') : sample.source}</Badge>
        <time dateTime={new Date(sample.probed_at).toISOString()}>{formatTime(sample.probed_at, locale)}</time>
        <span>{formatLatency(sample.latency_ms, locale)}</span>
        {sample.mode === 'iq' && <AnswerCheckBadge sample={sample} />}
      </div>
      <details>
        <summary className='cursor-pointer font-semibold'>{text('Full reply', '完整回复')}</summary>
        <pre className='mt-2 max-h-64 overflow-auto whitespace-pre-wrap break-words rounded-md bg-muted p-3 font-sans'>{sample.reply || text('(No reply)', '（无回复）')}</pre>
      </details>
      {sample.error && <div>
        <p className={cn('mb-1 font-semibold', notice === null && 'text-destructive')}>{notice === null ? text('Error', '错误') : text('Provider notice', '站方提示')}</p>
        <pre className={cn('max-h-64 overflow-auto whitespace-pre-wrap break-words rounded-md border p-3 font-sans', notice === null && 'border-destructive/30 text-destructive')}>{notice ?? sample.error}</pre>
      </div>}
      {sample.mode === 'iq' && <details>
        <summary className='cursor-pointer font-semibold'>{text('Probed question / expected answer', '本次探测题目／预期答案')}</summary>
        <dl className='mt-2 grid gap-2 rounded-md border p-3'>
          {sample.question_title && <div><dt className='font-semibold'>{text('Title', '标题')}</dt><dd className='whitespace-pre-wrap break-words'>{sample.question_title}</dd></div>}
          <div><dt className='font-semibold'>{text('Question', '问题')}</dt><dd className='whitespace-pre-wrap break-words'>{sample.question || '—'}</dd></div>
          <div><dt className='font-semibold'>{text('Expected answer', '预期答案')}</dt><dd className='whitespace-pre-wrap break-words'>{sample.expected_answer || '—'}</dd></div>
          <div><dt className='font-semibold'>{text('Extracted answer', '提取的答案')}</dt><dd className='whitespace-pre-wrap break-words'>{sample.iq_answer || '—'}</dd></div>
        </dl>
      </details>}
    </div>
  );
}

export function SampleDialog({ sample, onClose }: { sample: Sample; onClose: () => void }) {
  const { text } = useMonitorText();
  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className='min-w-0 sm:max-w-3xl'>
        <DialogHeader>
          <DialogTitle>{text('Probe result', '探针结果')}</DialogTitle>
          <DialogDescription className='flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 break-words'>
            <span className='font-medium text-foreground'>{sample.channel_name}</span>
            <span className='rounded bg-muted px-1.5 py-0.5 font-mono text-xs break-all'>{sample.target.model}</span>
          </DialogDescription>
        </DialogHeader>
        <SampleDetails sample={sample} />
        <Button type='button' variant='outline' onClick={onClose}>{text('Close', '关闭')}</Button>
      </DialogContent>
    </Dialog>
  );
}

const recentTileSize = 24;
const recentTileGap = 4;
const recentTileLimit = 10;

export function RecentSamples({ row, onSample }: { row: Row; onSample: (sample: Sample) => void }) {
  const { text, locale } = useMonitorText();
  const recent = row.history.recent;
  const samples = recent.length ? recent : row.latest ? [row.latest] : [];
  const strip = useRef<HTMLDivElement>(null);
  const [capacity, setCapacity] = useState(recentTileLimit);
  const hasSamples = samples.length > 0;
  useLayoutEffect(() => {
    const element = strip.current;
    if (!element) return;
    const fit = (width: number) => setCapacity(Math.min(recentTileLimit, Math.floor((width + recentTileGap) / (recentTileSize + recentTileGap))));
    fit(element.getBoundingClientRect().width);
    const observer = new ResizeObserver(([entry]) => fit(entry.contentRect.width));
    observer.observe(element);
    return () => observer.disconnect();
  }, [hasSamples]);
  if (!hasSamples) return null;
  return (
    <div className='flex min-w-0 items-start gap-2' role='group' aria-label={text('Recent probe samples, newest on the right', '最近探测结果，最新在右')}>
      <span className='flex h-6 shrink-0 items-center text-[11px] text-muted-foreground'>{text('Recent', '最近')}</span>
      <div ref={strip} className='flex min-w-0 flex-1 flex-nowrap overflow-clip' style={{ gap: recentTileGap }} data-testid='monitor-recent-strip'>
        {samples.slice(Math.max(0, samples.length - capacity)).map((sample) => {
          const failed = !sample.ok;
          const inconclusive = failed && probeNoticeReason(sample.error) !== null;
          const incorrect = sample.mode === 'iq' && sample.iq_correct === false;
          const details = `${formatTime(sample.probed_at, locale)} · ${modeLabel(sample.mode, text)} · ${sampleOutcome(sample, text)} · ${formatLatency(sample.latency_ms, locale)}`;
          return (
            <Button key={sample.id} type='button' size='icon' variant='ghost' onClick={() => onSample(sample)}
              aria-label={details} title={details}
              style={{ width: recentTileSize, height: recentTileSize }}
              className={cn('shrink-0 rounded-sm border p-0 text-xs focus-visible:ring-inset',
                inconclusive ? 'border-muted-foreground/30 bg-muted text-muted-foreground' :
                failed ? 'border-destructive/50 bg-destructive/20 text-destructive hover:bg-destructive/30'
                  : incorrect ? 'border-amber-500/50 bg-amber-500/20 text-amber-700 hover:bg-amber-500/30 dark:text-amber-300'
                    : 'border-emerald-500/50 bg-emerald-500/20 text-emerald-700 hover:bg-emerald-500/30 dark:text-emerald-300')}
            >
              {inconclusive ? '—' : failed ? '!' : incorrect ? '×' : '✓'}
            </Button>
          );
        })}
      </div>
    </div>
  );
}
