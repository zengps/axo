import { createRoot } from 'react-dom/client';
import { useEffect, useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { Toaster } from 'sonner';
import i18n from '@/lib/i18n';
import '@/index.css';
import ChannelsProvider, { useChannels } from '@/features/channels/context/channels-context';
import { ChannelsModelPriceDialog } from '@/features/channels/components/channels-model-price-dialog';
import { useProjectStore } from '@/stores/projectStore';
import { channelSchema } from '@/features/channels/data/schema';

const client = new QueryClient({ defaultOptions: { queries: { retry: false, refetchOnWindowFocus: false }, mutations: { retry: false } } });
const channel = (id: string) => channelSchema.parse({ id, name: id, type: 'anthropic', status: 'disabled', baseURL: '', createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T00:00:00Z', defaultTestModel: 'model-a', supportedModels: ['model-a', 'model-b', 'deepseek-model', 'ambiguous', 'unpriced'] });
function Fixture() {
  const { setOpen, setCurrentRow } = useChannels();
  const [ready, setReady] = useState(true);
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (!event.altKey) return;
      if (event.key === 'r') void client.invalidateQueries({ queryKey: ['channelModelPrices'] });
      if (event.key === 'b') { setReady(false); setCurrentRow(channel('channel-b')); }
      if (event.key === '1' || event.key === '2') useProjectStore.getState().setSelectedProjectId('project-' + event.key);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [setCurrentRow]);
  const open = (id: string) => { setCurrentRow(channel(id)); setReady(true); setOpen('price'); };
  return <>
    <nav className='flex gap-3 p-4'>
      <span>Fixture shortcuts: Alt+R refresh prices; Alt+B gate B details; Alt+1/2 switch project.</span>
      <button onClick={() => open('channel-a')}>Open A</button>
      <button onClick={() => open('channel-b')}>Open B</button>
      <button onClick={() => { useProjectStore.getState().setSelectedProjectId('project-1'); }}>Project 1</button>
      <button onClick={() => { useProjectStore.getState().setSelectedProjectId('project-2'); }}>Project 2</button>
      <button onClick={() => { setReady(false); setCurrentRow(channel('channel-b')); }}>Gate B</button>
      <button onClick={() => setReady(true)}>Details ready</button>
      <button onClick={() => { client.setQueryData(['channelModelPrices', 'project-1', 'channel-a'], [{ id: 'A', modelID: 'model-a', referenceID: 'v1', price: { items: [{ itemCode: 'prompt_tokens', pricing: { mode: 'usage_per_unit', usagePerUnit: '1' } }] } }]); }}>Seed stale A</button>
    </nav>
    <ChannelsModelPriceDialog detailsReady={ready} />
    <Toaster />
  </>;
}
await i18n.changeLanguage('en');
useProjectStore.getState().setSelectedProjectId('project-1');
createRoot(document.getElementById('root')!).render(<QueryClientProvider client={client}><ChannelsProvider><Fixture /></ChannelsProvider></QueryClientProvider>);
