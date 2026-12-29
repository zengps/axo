import { ArrowRight, LockKeyhole } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Badge } from '@/components/ui/badge';
import type { RequestExecution } from '../data/schema';

/** Source and effective value always refer to the same execution, never today's channel settings. */
export function ReasoningEffortBadge({ execution, inbound }: {
  execution?: Pick<Partial<RequestExecution>, 'reasoningEffort' | 'reasoningEffortSource'>;
  inbound?: string | null;
}) {
  const { t } = useTranslation();
  const effective = execution?.reasoningEffort;
  const value = effective || inbound;
  if (!value) return null;
  const source = effective ? execution?.reasoningEffortSource : null;
  const fixed = source === 'fixed';
  const passthrough = source === 'passthrough';
  const hint = t(fixed ? 'requests.effort.fixed' : passthrough ? 'requests.effort.passthrough' : effective ? 'requests.effort.unknown' : 'requests.effort.inbound', { value });
  return (
    <Badge variant='outline' title={hint} aria-label={hint} tabIndex={0}
      className={fixed ? 'border-violet-200 bg-violet-50 text-violet-700 dark:border-violet-800/60 dark:bg-violet-900/20 dark:text-violet-300' : 'border-sky-200 bg-sky-100 text-sky-800 dark:border-sky-800 dark:bg-sky-900/20 dark:text-sky-300'}>
      {fixed ? <LockKeyhole aria-hidden='true' /> : passthrough ? <ArrowRight aria-hidden='true' /> : null}
      {value}
    </Badge>
  );
}
