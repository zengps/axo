import { Fingerprint, History, Replace, Route, SlidersHorizontal } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';
import type { ChannelConfig } from '../data/egress';
import { PersonaBadge } from './persona-badge';
import { EgressHint } from './shared';

export function BehaviorBadges({ config, nativeTurnRecoveryAvailable, ompTurnRecoveryAvailable, headerOverrideCount = 0, bodyOverrideCount = 0, className }: {
  config: ChannelConfig;
  nativeTurnRecoveryAvailable?: boolean;
  ompTurnRecoveryAvailable?: boolean;
  headerOverrideCount?: number;
  bodyOverrideCount?: number;
  className?: string;
}) {
  const { t } = useTranslation();
  const complete = config.persona === 'claude-code' || config.persona === 'codex-cli';
  const recoveryAvailable = ompTurnRecoveryAvailable || (nativeTurnRecoveryAvailable && !complete && config.isolation !== 'strict');
  const chip = 'inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-sm font-medium';
  return (
    <div data-channel-behavior='' className={cn('flex min-w-0 flex-wrap items-center gap-1.5', className)}>
      <PersonaBadge persona={config.persona} isolation={config.isolation} />
      <EgressHint content={t(complete ? 'axoEgress.behavior.antiLinkHint' : 'axoEgress.behavior.antiLinkOffHint')} className={`${chip} ${complete ? 'border-teal-500/30 bg-teal-500/10 text-teal-700 dark:text-teal-300' : 'text-muted-foreground'}`}>
        <Fingerprint className='size-3.5' aria-hidden='true' />{t(complete ? 'axoEgress.behavior.antiLink' : 'axoEgress.behavior.antiLinkOff')}
      </EgressHint>
      {config.persona === 'claude-code' && config.gate !== 'basic' && <EgressHint content={t(`axoEgress.behavior.gateHint.${config.gate}`)} className={`${chip} text-muted-foreground`}>
        <Route className='size-3.5' aria-hidden='true' />{t(`axoEgress.behavior.gate.${config.gate}`)}
      </EgressHint>}
      {(headerOverrideCount > 0 || bodyOverrideCount > 0) && <EgressHint content={t(complete ? 'axoEgress.behavior.overridesPersonaHint' : 'axoEgress.behavior.overridesHint', { headers: headerOverrideCount, body: bodyOverrideCount })} className={`${chip} text-muted-foreground`}>
        <SlidersHorizontal className='size-3.5' aria-hidden='true' />{t('axoEgress.behavior.overrides')} H:{headerOverrideCount} / B:{bodyOverrideCount}
      </EgressHint>}
      {config.native_turn_recovery && <EgressHint content={t(recoveryAvailable ? 'axoEgress.channel.nativeTurnRecoveryHint' : 'axoEgress.channel.nativeTurnRecoveryInactive')} className={`${chip} text-muted-foreground`}>
        {t(recoveryAvailable ? 'axoEgress.behavior.nativeTurnRecoveryConfigured' : 'axoEgress.behavior.nativeTurnRecoveryInactive')}
      </EgressHint>}
      <EgressHint content={t('axoEgress.channel.ompToolsHint')} className={`${chip} ${config.omp_tool_name_rewrite ? 'border-blue-500/30 bg-blue-500/10 text-blue-700 dark:text-blue-300' : 'text-muted-foreground'}`}>
        <Replace className='size-3.5' aria-hidden='true' />{t(config.omp_tool_name_rewrite ? 'axoEgress.behavior.toolsOn' : 'axoEgress.behavior.toolsOff')}
      </EgressHint>
      <EgressHint content={t('axoEgress.channel.historyHint')} className={`${chip} ${config.omp_history_compatibility ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300' : 'text-muted-foreground'}`}>
        <History className='size-3.5' aria-hidden='true' />{t(config.omp_history_compatibility ? 'axoEgress.behavior.historyOn' : 'axoEgress.behavior.historyOff')}
      </EgressHint>
      <EgressHint content={`${t('axoEgress.channel.geminiToolsHint')} ${t('axoEgress.channel.geminiToolsScope')}`} className={`${chip} ${config.gemini_tool_call_compatibility ? 'border-blue-500/30 bg-blue-500/10 text-blue-700 dark:text-blue-300' : 'text-muted-foreground'}`}>
        <Replace className='size-3.5' aria-hidden='true' />{t(config.gemini_tool_call_compatibility ? 'axoEgress.behavior.geminiToolsOn' : 'axoEgress.behavior.geminiToolsOff')}
      </EgressHint>
    </div>
  );
}
