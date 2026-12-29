import { Main } from '@/components/layout/main';
import { ProxyPresetsSettings } from '@/features/system/components/proxy-presets-settings';
import { ProxyIPStatsPanel } from '@/features/system/components/proxy-ip-stats-panel';
import { ProxyTrafficPanel } from '@/features/system/components/proxy-traffic-panel';

// Keep Main non-fixed: the whole page scrolls, so the presets and the traffic panel below both stay reachable.
export default function ProxyPresetsPage() {
  return (
    <Main className='min-w-0 space-y-6'>
      <div className='shadow-soft border-border bg-card rounded-2xl border p-4 sm:p-6'>
        <ProxyPresetsSettings />
      </div>
      <ProxyTrafficPanel />
      <ProxyIPStatsPanel />
    </Main>
  );
}
