import { Claude, OpenAI } from '@lobehub/icons';
import { CircleMinus, Layers2, LockKeyhole, ShieldOff, SlidersHorizontal } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';
import { EgressHint } from './shared';

export function PersonaBadge({ persona, isolation, className }: { persona: string; isolation?: string; className?: string }) {
  const { t } = useTranslation();
  const complete = persona === 'claude-code' || persona === 'codex-cli';
  const label = isolation ? t(`axoEgress.mode.${persona}`) : persona === 'claude-code' ? 'Claude Code' : persona === 'codex-cli' ? 'Codex CLI' : t(`axoEgress.mode.${persona}`);
  const ModeIcon = persona === 'claude-code' ? Claude : persona === 'codex-cli' ? OpenAI : null;
  const isolationMode = isolation === 'strict' ? 'strict' : complete ? 'standard' : 'none';
  const IsolationIcon = isolationMode === 'strict' ? LockKeyhole : isolationMode === 'standard' ? Layers2 : ShieldOff;
  return (
    <span className={cn('inline-flex min-w-0 flex-wrap items-center gap-1.5', className)}>
      <EgressHint content={t(`axoEgress.modeHelp.${persona}`)} className={cn(
        'inline-flex shrink-0 items-center gap-1 rounded-full border px-2 py-0.5 text-sm font-medium whitespace-nowrap',
        persona === 'claude-code' ? 'border-orange-300/50 bg-orange-50 text-orange-800 dark:border-orange-500/30 dark:bg-orange-500/10 dark:text-orange-300'
          : persona === 'codex-cli' ? 'border-emerald-300/50 bg-emerald-50 text-emerald-700 dark:border-emerald-500/30 dark:bg-emerald-500/10 dark:text-emerald-300'
            : persona === 'headers' ? 'border-amber-500/30 bg-amber-500/10 text-amber-800 dark:text-amber-300' : 'border-border bg-muted/50 text-muted-foreground'
      )}>
        {ModeIcon ? <ModeIcon size={15} className='shrink-0' aria-hidden='true' /> : persona === 'headers' ? <SlidersHorizontal className='size-3.5' aria-hidden='true' /> : <CircleMinus className='size-3.5' aria-hidden='true' />}
        {label}
      </EgressHint>
      {isolation && <EgressHint content={t(`axoEgress.isolationHelp.${isolationMode}`)} className={cn(
        'inline-flex shrink-0 items-center gap-1 rounded-full border px-2 py-0.5 text-sm font-medium whitespace-nowrap',
        isolationMode === 'strict' ? 'border-violet-500/30 bg-violet-500/10 text-violet-700 dark:text-violet-300'
          : isolationMode === 'standard' ? 'border-sky-500/30 bg-sky-500/10 text-sky-700 dark:text-sky-300' : 'border-border bg-muted/50 text-muted-foreground'
      )}>
        <IsolationIcon className='size-3.5' aria-hidden='true' />
        {t(`axoEgress.isolationLabel.${isolationMode}`)}
      </EgressHint>}
    </span>
  );
}
