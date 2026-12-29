import { createFileRoute, redirect } from '@tanstack/react-router';
import { RouteGuard } from '@/components/route-guard';
import SystemManagement from '@/features/system';

type SystemTabKey = 'brand' | 'storage' | 'retry' | 'webhook' | 'about' | 'general' | 'backup' | 'model-prices';

function ProtectedSystem() {
  const search = Route.useSearch();

  return (
    <RouteGuard requiredScopes={['read_settings']} scopeLevel="system">
      <SystemManagement initialTab={search.tab as SystemTabKey | undefined} />
    </RouteGuard>
  );
}

export const Route = createFileRoute('/_authenticated/system/')({
  // Proxy presets moved to their own page; keep old /system?tab=proxy links working.
  beforeLoad: ({ location }) => {
    if (new URLSearchParams(location.searchStr).get('tab') === 'proxy') {
      throw redirect({ to: '/proxy-presets', replace: true });
    }
  },
  component: ProtectedSystem,
  validateSearch: (search: { tab?: SystemTabKey }) => search,
});
