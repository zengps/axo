import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import i18n from '@/lib/i18n';
import '@/index.css';
import { ChannelHealthCell } from '@/features/channels/components/channel-health-cell';
import { SampleDetails } from '@/features/axo-monitor/components/shared';
import { useChannelMonitorHealth, type Sample } from '@/features/axo-monitor/data/monitor';
import ChannelsProvider, { useChannels } from '@/features/channels/context/channels-context';
import { ChannelsAPIKeyManagementDialog } from '@/features/channels/components/channels-api-key-management-dialog';
import { channelSchema } from '@/features/channels/data/schema';
import { channel, points, sample, timestamp } from './data.mjs';

const fixtureChannel = channelSchema.parse(channel);
const queryClient = new QueryClient({
  defaultOptions: { queries: { retry: false, refetchOnWindowFocus: false }, mutations: { retry: false } },
});

function Health() {
  const health = useChannelMonitorHealth(true);
  return (
    <section className='space-y-4' aria-label='渠道健康'>
      {health.error && <p role='alert'>{String(health.error)}</p>}
      <div data-testid='health-empty'><ChannelHealthCell points={[]} /></div>
      <div data-testid='health-mixed'>
        <ChannelHealthCell
          now={timestamp}
          points={[
            { timestamp: timestamp / 1000 - 120, totalRequestCount: 3, successRequestCount: 2 },
            { timestamp: timestamp / 1000 - 60, totalRequestCount: 0, successRequestCount: 0 },
          ]}
          keepalives={[{ id: 'recent', ok: true, probed_at: timestamp, model: 'fixture-model', latency_ms: 500 }]}
        />
      </div>
      {[7001, 7002, 7003].map((id) => (
        <div key={id} data-testid={`health-${id}`}>
          <ChannelHealthCell points={points} monitor={health.data?.[id]} />
        </div>
      ))}
    </section>
  );
}

function Keys() {
  const { open, setOpen, setCurrentRow } = useChannels();
  return <>
    {/* Only the input row is supplied by the harness; results come from real hooks and clicks. */}
    <button type='button' onClick={() => { setCurrentRow(fixtureChannel); setOpen('keyManagement'); }}>
      打开密钥管理夹具
    </button>
    <ChannelsAPIKeyManagementDialog open={open === 'keyManagement'} onOpenChange={(value) => setOpen(value ? 'keyManagement' : null)} />
  </>;
}

await i18n.changeLanguage('zh');
createRoot(document.getElementById('root')!).render(
  <QueryClientProvider client={queryClient}>
    <main className='space-y-6 p-8'>
      <Health />
      <section data-testid='sample-notice'><SampleDetails sample={sample as Sample} /></section>
      <section data-testid='sample-failure'><SampleDetails sample={{ ...sample, error: '上游返回 HTTP 503' } as Sample} /></section>
      <section data-testid='sample-success'><SampleDetails sample={{ ...sample, ok: true, error: '', reply: '合成成功响应' } as Sample} /></section>
      <ChannelsProvider><Keys /></ChannelsProvider>
    </main>
  </QueryClientProvider>,
);
