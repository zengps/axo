import { createFileRoute, Navigate } from '@tanstack/react-router';
import { RouteGuard } from '@/components/route-guard';
import { isBenchEnabled } from '@/config/bench';
import BenchPage from '@/features/axo-bench';

export const Route = createFileRoute('/_authenticated/bench/')({
  validateSearch: (search: Record<string, unknown>): { run?: string; view?: 'gallery' } => ({
    ...(typeof search.run === 'string' && search.run ? { run: search.run } : {}),
    ...(search.view === 'gallery' ? { view: 'gallery' } : {}),
  }),
  component: BenchRoute,
});

function BenchRoute() {
  const { run, view } = Route.useSearch();
  if (!isBenchEnabled()) return <Navigate to='/' replace />;
  return (
    <RouteGuard requiredScopes={['read_channels']} scopeLevel='system' requireOwner>
      {view === 'gallery' ? (
        <Navigate to='/bench-works' search={run ? { run } : {}} replace />
      ) : (
        <BenchPage runId={run} />
      )}
    </RouteGuard>
  );
}
