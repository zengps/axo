import { createFileRoute } from '@tanstack/react-router';
import { RouteGuard } from '@/components/route-guard';
import ProxyPresetsPage from '@/features/system/proxy-presets';

export const Route = createFileRoute('/_authenticated/proxy-presets/')({
  component: () => (
    <RouteGuard requiredScopes={['read_settings']} scopeLevel='system'>
      <ProxyPresetsPage />
    </RouteGuard>
  ),
});
