import { createFileRoute, Navigate } from '@tanstack/react-router';
import { RouteGuard } from '@/components/route-guard';
import { isBenchEnabled } from '@/config/bench';
import BenchWorksPage from '@/features/axo-bench/works-page';

export const Route = createFileRoute('/_authenticated/bench-works/')({
  validateSearch: (search: Record<string, unknown>): { run?: string; channel?: string; model?: string } => ({
    ...(typeof search.run === 'string' && search.run ? { run: search.run } : {}),
    ...(typeof search.channel === 'string' && search.channel ? { channel: search.channel } : {}),
    ...(typeof search.model === 'string' && search.model ? { model: search.model } : {}),
  }),
  component: BenchWorksRoute,
});

function BenchWorksRoute() {
  const { run, channel, model } = Route.useSearch();
  if (!isBenchEnabled()) return <Navigate to='/' replace />;
  return (
    <RouteGuard requiredScopes={['read_channels']} scopeLevel='system' requireOwner>
      <BenchWorksPage initialRunId={run} initialChannelId={channel} initialModel={model} />
    </RouteGuard>
  );
}
