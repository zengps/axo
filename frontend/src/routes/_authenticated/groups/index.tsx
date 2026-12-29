import { createFileRoute } from '@tanstack/react-router';
import { RouteGuard } from '@/components/route-guard';
import GroupsPage from '@/features/axo-groups';

export const Route = createFileRoute('/_authenticated/groups/')({
  component: () => (
    <RouteGuard requiredScopes={['read_channels']} scopeLevel='system' requireOwner={true}>
      <GroupsPage />
    </RouteGuard>
  ),
});
