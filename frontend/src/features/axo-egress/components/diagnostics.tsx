import { useTranslation } from 'react-i18next';
import { Badge } from '@/components/ui/badge';
import type { EgressStatus } from '../data/egress';
import { TransportStats } from './transport-stats';

const checkCodes: Record<string, true> = { profile_or_config_invalid: true, binding_invalid: true, credentials_missing: true, exit_unconfigured: true, scoped_only: true };
const severityOrder = { error: 0, warning: 1, ok: 2 };

export function EgressDiagnostics({ status }: { status: EgressStatus }) {
  const { t } = useTranslation();
  const issues = status.checks.filter((check) => check.severity !== 'ok').sort((left, right) => severityOrder[left.severity] - severityOrder[right.severity]);

  return (
    <section className='min-w-0 space-y-4 [overflow-wrap:anywhere]' data-testid='egress-diagnostics'>
      <h2 className='text-2xl font-semibold'>{t('axoEgress.tabs.diagnostics')}</h2>

      {issues.length > 0 && (
        <ul className='bg-card divide-y rounded-lg border' aria-label={t('axoEgress.diagnostics.configChecks')}>
          {issues.map((check, index) => (
            <li key={`${check.code}:${index}`} data-testid='egress-config-check' className='flex items-start gap-2 px-3 py-2 text-sm'>
              <Badge variant={check.severity === 'error' ? 'destructive' : 'outline'}>{t(`axoEgress.severity.${check.severity}`)}</Badge>
              <div className='min-w-0'>
                {check.channel_name && <span className='mr-2 font-medium'>{check.channel_name}{check.credential_label ? ` · ${check.credential_label}` : ''}</span>}
                {t(Object.hasOwn(checkCodes, check.code) ? `axoEgress.diagnostics.action.${check.code}` : 'axoEgress.check.unknown')}
              </div>
            </li>
          ))}
        </ul>
      )}

      <section className='min-w-0 space-y-3' aria-labelledby='egress-transports-heading'>
        <h3 id='egress-transports-heading' className='text-lg font-semibold'>{t('axoEgress.runtime.title')}</h3>
        <TransportStats items={status.transports} />
      </section>
    </section>
  );
}
