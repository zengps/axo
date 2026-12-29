import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';

export function ChannelsCallNameTabs({ names, selected, onChange }: {
  names: readonly string[];
  selected: string;
  onChange: (name: string) => void;
}) {
  const { t } = useTranslation();
  const choices = selected && !names.includes(selected) ? [...names, selected] : names;
  return (
    <div className='mb-3 flex min-w-0 shrink-0 items-start gap-3' role='group' aria-label={t('channels.filters.callName')}>
      <span className='text-muted-foreground shrink-0 py-1.5 text-sm'>{t('channels.filters.callName')}</span>
      <div className='flex min-w-0 flex-wrap gap-2'>
        {['', ...choices].map((name) => (
          <button key={name} type='button' aria-pressed={selected === name} data-call-name={name}
            onClick={() => onChange(name)}
            className={cn('max-w-full cursor-default rounded-full border px-3 py-1.5 text-sm [overflow-wrap:anywhere]',
              selected === name ? 'border-primary bg-primary text-primary-foreground' : 'bg-card text-foreground hover:border-primary')}>
            {name || t('channels.tabs.all')}
          </button>
        ))}
      </div>
    </div>
  );
}
