import { useId } from 'react';
import { useTranslation } from 'react-i18next';
import { Label } from '@/components/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Switch } from '@/components/ui/switch';
import type { AdaptiveChange, AdaptiveSetting, EffortChange, EffortSetting } from '../utils/reasoning-effort';
import type { ReasoningEffortCapability } from '../utils/reasoning-effort-capability';

interface Props {
  capability: ReasoningEffortCapability;
  setting: EffortSetting;
  change?: EffortChange;
  onChange: (next: string | null) => void;
  adaptive: AdaptiveSetting;
  adaptiveChange?: AdaptiveChange;
  onAdaptiveChange: (next: boolean) => void;
  disabled: boolean;
}

export function ChannelReasoningEffortField({
  capability, setting, change, onChange, adaptive, adaptiveChange, onAdaptiveChange, disabled,
}: Props) {
  const { t } = useTranslation();
  const id = useId();
  const { path, levels } = capability;
  const fixed = setting.kind === 'fixed' ? setting.level : null;
  const protectedRules = setting.kind === 'custom';
  const unsupported = setting.kind === 'unsupported';
  const existingOnly = fixed !== null && !levels.includes(fixed);
  const value = protectedRules ? 'custom' : unsupported ? 'unsupported' : (change ? change.next : fixed) ?? 'inherit';
  const hint = protectedRules ? 'protected' : existingOnly && !change ? 'existing' : !levels.length ? 'unknown' : 'hint';

  return (
    <div className='grid grid-cols-1 items-start gap-x-6 gap-y-2 md:grid-cols-8'>
      <Label htmlFor={id} className='pt-2 font-medium md:col-span-2 md:text-right'>{t('channels.dialogs.effort.label')}</Label>
      <div className='space-y-1 md:col-span-6'>
        <Select value={value} onValueChange={(level) => onChange(level === 'inherit' ? null : level)}
          disabled={disabled || protectedRules || unsupported || (!fixed && !levels.length)}>
          <SelectTrigger id={id} data-testid='channel-reasoning-effort-select' aria-describedby={`${id}-hint`}><SelectValue /></SelectTrigger>
          <SelectContent>
            {protectedRules && <SelectItem value='custom'>{t('channels.dialogs.effort.custom')}</SelectItem>}
            {unsupported && <SelectItem value='unsupported'>{t('channels.dialogs.effort.unsupported')}</SelectItem>}
            <SelectItem value='inherit'>
              {t(setting.kind === 'fixed' && setting.mapped ? 'channels.dialogs.effort.keepMapping' : 'channels.dialogs.effort.inherit')}
            </SelectItem>
            {(existingOnly ? [fixed, ...levels] : levels).map((level) => (
              <SelectItem key={level} value={level}>{t('channels.dialogs.effort.fixed', { level })}</SelectItem>
            ))}
          </SelectContent>
        </Select>
        <p id={`${id}-hint`} className='text-muted-foreground text-xs'>{t(`channels.dialogs.effort.${hint}`, { path })}</p>
        {adaptive.kind !== 'unsupported' && (
          <div className='mt-2 space-y-2 rounded-md border p-3'>
            <div className='flex items-center justify-between gap-3'>
              <Label htmlFor={`${id}-adaptive`}>{t('channels.dialogs.effort.adaptive.label')}</Label>
              <Switch id={`${id}-adaptive`} data-testid='channel-adaptive-thinking-switch' aria-describedby={`${id}-adaptive-hint`}
                checked={adaptiveChange?.next ?? (adaptive.kind === 'on')} onCheckedChange={onAdaptiveChange}
                disabled={disabled || adaptive.kind === 'custom'} />
            </div>
            <p id={`${id}-adaptive-hint`} className='text-muted-foreground text-xs'>
              {t(adaptive.kind === 'custom' ? 'channels.dialogs.effort.protected' : 'channels.dialogs.effort.adaptive.hint')}
            </p>
          </div>
        )}
      </div>
    </div>
  );
}
