import { createFileRoute, redirect } from '@tanstack/react-router';
import { RouteGuard } from '@/components/route-guard';
import EgressPage from '@/features/axo-egress';

export const Route = createFileRoute('/_authenticated/egress/')({
  beforeLoad: ({ location }) => {
    const anchor = location.hash.replace(/^#/, '');
    if (new URLSearchParams(location.searchStr).get('tab') === 'ports' || ['ports', 'exit-ports', 'exit-ports-title'].includes(anchor)) {
      throw redirect({ to: '/proxy-presets', replace: true });
    }
  },
  component: () => (
    <RouteGuard requiredScopes={['read_channels']} scopeLevel='system' requireOwner={true}>
      <EgressPage />
    </RouteGuard>
  ),
});
