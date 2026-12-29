import { useEffect, useId, useRef, useState, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { ChevronDown } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Label } from '@/components/ui/label';
import { Switch } from '@/components/ui/switch';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover';
import { Command, CommandEmpty, CommandGroup, CommandInput, CommandItem, CommandList } from '@/components/ui/command';
import type { ChannelConfig, TransportProfile } from '@/features/axo-egress/data/egress';
import { useChannelOverrideTemplates, type ChannelOverrideTemplate } from '../data/templates';
import { hasHeaderOperations } from '../utils/egress';

export function ChannelEgressFields({ config, onChange, profiles, onTemplateSelect, accountControls, fixedExitControls, nativeGeminiPrimary, nativeTurnRecoverySupported, nativeTurnRecoveryReadOnly = false, disabled = false }: {
  config: ChannelConfig;
  onChange: (config: ChannelConfig) => void;
  profiles: Pick<TransportProfile, 'id' | 'family'>[];
  onTemplateSelect: (template: ChannelOverrideTemplate) => void;
  accountControls?: ReactNode;
  fixedExitControls?: ReactNode;
  nativeGeminiPrimary: boolean;
  nativeTurnRecoverySupported: boolean;
  nativeTurnRecoveryReadOnly?: boolean;
  disabled?: boolean;
}) {
  const { t } = useTranslation();
  const id = useId();
  const [search, setSearch] = useState('');
  const [debouncedSearch, setDebouncedSearch] = useState('');
  const [templateOpen, setTemplateOpen] = useState(false);
  const [pickedTemplate, setPickedTemplate] = useState<{ id: string; name: string } | null>(null);
  useEffect(() => {
    const timer = setTimeout(() => setDebouncedSearch(search), 300);
    return () => clearTimeout(timer);
  }, [search]);
  const isHeaders = config.persona === 'headers';
  const templatesQuery = useChannelOverrideTemplates({ search: debouncedSearch, first: 50 }, { enabled: isHeaders });
  const templates = templatesQuery.data?.edges.map(({ node }) => node).filter(hasHeaderOperations) ?? [];
  const fullPersona = config.persona === 'claude-code' || config.persona === 'codex-cli';
  const needsAccount = fullPersona || config.isolation === 'strict';
  const update = <K extends keyof ChannelConfig>(key: K, value: ChannelConfig[K]) => onChange({ ...config, [key]: value });
  const profileDrafts = useRef<Partial<Record<ChannelConfig['persona'], string>>>({});
  const changePersona = (persona: ChannelConfig['persona']) => {
    if (!persona || config.persona === persona) return;
    profileDrafts.current[config.persona] = config.profile_id;
    onChange({ ...config, persona, profile_id: profileDrafts.current[persona] ?? '' });
  };
  const profileIDs = new Set(profiles.filter((profile) => profile.family === config.persona && profile.id.trim()).map(({ id }) => id));
  let defaultOption = '__default__';
  while (profileIDs.has(defaultOption) || config.profile_id === defaultOption) defaultOption += '_';
  const templateLabel = (pickedTemplate?.id === config.header_template_id && pickedTemplate.name)
    || templates.find((template) => template.id === config.header_template_id)?.name
    || config.header_template_id
    || t('channels.templates.selectTemplate');
  const select = (key: 'gate' | 'auth' | 'instructions' | 'profile_id', label: string, options: { value: string; label: string }[]) => (
    <div className='min-w-0 space-y-2 text-base'>
      <Label htmlFor={`${id}-${key}`} className='text-base'>{label}</Label>
      <Select value={config[key] || defaultOption} disabled={disabled} onValueChange={(value) => {
        if (options.some((option) => option.value === value)) update(key, value === defaultOption ? '' : value);
      }}>
        <SelectTrigger id={`${id}-${key}`} data-testid={`channel-egress-${key}`} title={key === 'profile_id' && config.profile_id ? config.profile_id : undefined} className='min-w-0 max-w-full text-base'>
          <SelectValue>{key === 'profile_id' && config.profile_id && !profileIDs.has(config.profile_id)
            ? <span className='truncate'>{config.profile_id} ({t('axoEgress.profileMissing')})</span> : undefined}</SelectValue>
        </SelectTrigger>
        <SelectContent>{options.map((option) => <SelectItem key={option.value} value={option.value} className='text-base'>{option.label}</SelectItem>)}</SelectContent>
      </Select>
    </div>
  );

  return (
    <fieldset disabled={disabled} className='min-w-0 space-y-4 rounded-lg border p-4'>
      <legend className='px-1 text-lg font-semibold'>{t('channels.dialogs.egress.title')}</legend>
      <div className='grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-2'>
        <Label htmlFor={`${id}-persona`} className='text-base'>{t('axoEgress.channel.persona')}</Label>
        <Select value={config.persona} onValueChange={(value) => changePersona(value as ChannelConfig['persona'])} disabled={disabled}>
          <SelectTrigger id={`${id}-persona`} data-testid='channel-egress-persona' className='min-w-0 max-w-full justify-self-end text-base'><SelectValue /></SelectTrigger>
          <SelectContent>{(['none', 'headers', 'claude-code', 'codex-cli'] as const).map((mode) => <SelectItem key={mode} value={mode} className='text-base'>{t(`axoEgress.mode.${mode}`)}</SelectItem>)}</SelectContent>
        </Select>
        <p className='text-muted-foreground col-span-full text-sm'>{t(`axoEgress.modeHelp.${config.persona}`)}</p>
      </div>
      {isHeaders && <div className='space-y-2'>
        <Label className='text-base'>{t('channels.dialogs.egress.headerTemplate')}</Label>
        <Popover open={templateOpen} onOpenChange={setTemplateOpen}>
          <PopoverTrigger asChild><Button type='button' variant='outline' disabled={disabled} className='w-full justify-between text-base' role='combobox' aria-expanded={templateOpen}>
            <span className='truncate'>{templateLabel}</span><ChevronDown className='ml-2 size-4 shrink-0' />
          </Button></PopoverTrigger>
          <PopoverContent className='w-[var(--radix-popover-trigger-width)] p-0' align='start'>
            <Command shouldFilter={false}>
              <CommandInput value={search} onValueChange={setSearch} placeholder={t('channels.dialogs.egress.searchTemplate')} className='text-base' />
              <CommandList>
                <CommandEmpty>{t(templatesQuery.isLoading ? 'common.loading' : 'channels.dialogs.egress.noHeaderTemplates')}</CommandEmpty>
                <CommandGroup>{templates.map((template) => <CommandItem key={template.id} value={template.id} className='text-base' onSelect={() => {
                  setPickedTemplate({ id: template.id, name: template.name });
                  setTemplateOpen(false);
                  onTemplateSelect(template);
                }}>{template.name}</CommandItem>)}</CommandGroup>
              </CommandList>
            </Command>
          </PopoverContent>
        </Popover>
        <p className='text-muted-foreground text-sm'>{t('channels.dialogs.egress.headerTemplateHint')}</p>
        {config.header_template_id && <p className='text-sm break-all'>{t('channels.dialogs.egress.templateSource', { id: config.header_template_id })}</p>}
        {templatesQuery.error && <p role='alert' className='text-destructive text-sm'>{String(templatesQuery.error)}</p>}
      </div>}
      <div className='grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-2'>
        <Label htmlFor={`${id}-isolation`} className='text-base'>{t('axoEgress.channel.isolation')}</Label>
        <Select value={config.isolation} onValueChange={(value) => {
          if (value === 'standard' || value === 'strict') update('isolation', value);
        }} disabled={disabled}>
          <SelectTrigger id={`${id}-isolation`} data-testid='channel-strict-egress' className='min-w-0 max-w-full justify-self-end text-base'><SelectValue /></SelectTrigger>
          <SelectContent><SelectItem value='standard' className='text-base'>{t('axoEgress.channel.isolation.standard')}</SelectItem><SelectItem value='strict' className='text-base'>{t('axoEgress.channel.isolation.strict')}</SelectItem></SelectContent>
        </Select>
        <p className='text-muted-foreground col-span-full text-sm'>{t(`axoEgress.channel.isolation.${config.isolation}Hint`)}</p>
        {!fullPersona && config.isolation === 'standard' && <p className='col-span-full text-sm'>{t('channels.dialogs.egress.noAccountIsolation')}</p>}
      </div>
      {config.isolation === 'strict' && fixedExitControls}
      {needsAccount && accountControls}
      {fullPersona && <div className='@container grid min-w-0 grid-cols-1 gap-4 sm:grid-cols-2'>
        <div className='col-span-full grid min-w-0 grid-cols-1 items-end gap-4 @sm:grid-cols-[minmax(0,1fr)_8rem] [&_[data-slot=select-trigger]]:w-full'>
          {select('profile_id', t('axoEgress.channel.profile'), [
            { value: defaultOption, label: t('axoEgress.channel.profileDefault') },
            ...[...profileIDs].map((id) => ({ value: id, label: `${id} · ${config.persona}` })),
          ])}
          {select('auth', t('axoEgress.channel.auth'), [{ value: 'x-api-key', label: 'x-api-key' }, { value: 'bearer', label: 'Bearer' }])}
        </div>
        {config.persona === 'claude-code' && select('gate', t('axoEgress.channel.gate'), ['basic', 'cc', 'any', 'ag'].map((value) => ({ value, label: t(`axoEgress.channel.gate.${value}`) })))}
        {select('instructions', t('axoEgress.channel.instructions'), ['top', 'fold'].map((value) => ({ value, label: t(`axoEgress.channel.instructions.${value}`) })))}
      </div>}
      {(['omp_tool_name_rewrite', 'omp_history_compatibility'] as const).map((key) => {
        const label = key === 'omp_tool_name_rewrite' ? 'ompTools' : 'history';
        return <div key={key} className='space-y-2 rounded-md border p-3'>
          <div className='flex items-center justify-between gap-3'><Label htmlFor={`${id}-${key}`} className='text-base'>{t(`axoEgress.channel.${label}`)}</Label><Switch id={`${id}-${key}`} checked={config[key]} onCheckedChange={(checked) => update(key, checked)} disabled={disabled} /></div>
          <p className='text-muted-foreground text-sm'>{t(`axoEgress.channel.${label}Hint`)}</p>
        </div>;
      })}
      <div className='space-y-2 rounded-md border p-3'>
        <div className='flex items-center justify-between gap-3'>
          <Label htmlFor={`${id}-gemini-tools`} className='text-base'>{t('axoEgress.channel.geminiTools')}</Label>
          <Switch id={`${id}-gemini-tools`} data-testid='channel-egress-gemini-tools' aria-describedby={`${id}-gemini-tools-hint ${id}-gemini-tools-scope`} checked={config.gemini_tool_call_compatibility} onCheckedChange={(checked) => update('gemini_tool_call_compatibility', checked)} disabled={disabled} />
        </div>
        <p id={`${id}-gemini-tools-hint`} className='text-muted-foreground text-sm'>{t('axoEgress.channel.geminiToolsHint')}</p>
        <p id={`${id}-gemini-tools-scope`} className='text-muted-foreground text-sm'>{t('axoEgress.channel.geminiToolsScope')}</p>
        {!nativeGeminiPrimary && <p className='text-sm' data-testid='channel-egress-gemini-tools-inactive'>{t('axoEgress.channel.geminiToolsInactive')}</p>}
      </div>
      <div className='space-y-2 rounded-md border p-3'>
        <div className='flex items-center justify-between gap-3'>
          <Label htmlFor={`${id}-native-turn-recovery`} className='text-base'>{t('axoEgress.channel.nativeTurnRecovery')}</Label>
          <Switch id={`${id}-native-turn-recovery`} data-testid='channel-egress-native-turn-recovery' aria-describedby={`${id}-native-turn-recovery-hint`}
            checked={config.native_turn_recovery === true}
            disabled={disabled || nativeTurnRecoveryReadOnly || (!nativeTurnRecoverySupported && !config.native_turn_recovery)}
            onCheckedChange={(checked) => {
              if (!checked || nativeTurnRecoverySupported) update('native_turn_recovery', checked);
            }} />
        </div>
        <p id={`${id}-native-turn-recovery-hint`} className='text-muted-foreground text-sm'>
          {t(nativeTurnRecoveryReadOnly ? 'axoEgress.channel.nativeTurnRecoveryOwner' : nativeTurnRecoverySupported ? 'axoEgress.channel.nativeTurnRecoveryHint' : 'axoEgress.channel.nativeTurnRecoveryInactive')}
        </p>
      </div>
    </fieldset>
  );
}
