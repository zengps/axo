import { createFileRoute, Navigate } from '@tanstack/react-router';
import { RouteGuard } from '@/components/route-guard';
import { isBenchEnabled } from '@/config/bench';
import BenchPage from '@/features/axo-bench';

export const Route = createFileRoute('/_authenticated/keepalive/')({
  component: KeepaliveRoute,
});

function KeepaliveRoute() {
  if (!isBenchEnabled()) return <Navigate to='/' replace />;
  return (
    <RouteGuard requiredScopes={['read_channels']} scopeLevel='system' requireOwner>
      <BenchPage keepalive />
    </RouteGuard>
  );
}
