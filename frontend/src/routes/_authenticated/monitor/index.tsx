import { createFileRoute, Navigate } from '@tanstack/react-router';
import { useMonitorEnabled } from '@/features/auth/data/initialization';
import MonitorPage from '@/features/axo-monitor';

function MonitorRoute() {
  const enabled = useMonitorEnabled();
  if (enabled === undefined) return null;
  return enabled ? <MonitorPage /> : <Navigate to='/' replace />;
}

export const Route = createFileRoute('/_authenticated/monitor/')({
  component: MonitorRoute,
});
