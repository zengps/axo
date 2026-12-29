import { useState } from 'react';
import type { UseQueryResult } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { Button } from '@/components/ui/button';
import { Label } from '@/components/ui/label';
import { Badge } from '@/components/ui/badge';
import { useSaveClientProfile, type APIKeyProfile, type EgressChannel } from '../data/egress';
import { ErrorNotice, selectClassName } from './shared';

export function ClientProfiles({ query, channels, onConfigure }: {
  query: Pick<UseQueryResult<APIKeyProfile[]>, 'data' | 'error' | 'isLoading' | 'refetch'>;
  channels: EgressChannel[];
  onConfigure: (channel: EgressChannel) => void;
}) {
  const { t } = useTranslation();
  const historyChannels = channels.filter((channel) => channel.config.omp_history_compatibility);
  return (
    <section className='space-y-5'>
      <h2 className='text-2xl font-semibold'>{t('axoEgress.client.title')}</h2>
      <div className='grid min-w-0 items-start gap-5 lg:grid-cols-[minmax(0,1fr)_minmax(0,1.2fr)]'>
      <section className='min-w-0 space-y-4 rounded-xl border bg-card p-5'>
        <h3 className='text-lg font-semibold'>{t('axoEgress.client.keySettings')}</h3>
        <p className='text-sm leading-relaxed text-muted-foreground'>{t('axoEgress.client.explain')}</p>
      {query.isLoading && <p role='status'>{t('axoEgress.loading')}</p>}
      {query.error && (
        <ErrorNotice
          error={query.error}
          onRetry={() => {
            void query.refetch();
          }}
        />
      )}
      {query.data?.length === 0 && (
        <p className='text-muted-foreground rounded-xl border border-dashed p-6 text-sm'>{t('axoEgress.client.empty')}</p>
      )}
      <div className='space-y-4'>
        {query.data?.map((profile) => (
          <ClientProfileRow key={`${profile.id}:${profile.client_profile}`} profile={profile} />
        ))}
      </div>
      </section>
      <section className='overflow-hidden rounded-xl border bg-card'>
        <header className='border-b bg-muted/30 px-5 py-4'>
          <h3 className='text-lg font-semibold'>{t('axoEgress.client.historyChannels')} <span className='text-muted-foreground'>{historyChannels.length}</span></h3>
          <p className='mt-2 text-sm leading-relaxed text-muted-foreground'>{t('axoEgress.client.historyChannelsHint')}</p>
        </header>
        {historyChannels.length === 0 ? <p className='p-5 text-base text-muted-foreground'>{t('axoEgress.client.historyNone')}</p> : <ul className='divide-y'>
          {historyChannels.map((channel) => <li key={channel.id} className='flex flex-wrap items-center justify-between gap-3 px-5 py-3'>
            <div className='flex flex-wrap items-center gap-2'>
              <span className='text-base font-semibold'>{channel.name}</span>
              <Badge variant='outline' className='text-sm'>{t(channel.enabled ? 'axoEgress.channel.keyEnabled' : 'axoEgress.matrix.disabled')}</Badge>
            </div>
            <Button type='button' variant='outline' onClick={() => onConfigure(channel)}>{t('axoEgress.matrix.configure')}</Button>
          </li>)}
        </ul>}
      </section>
      </div>
    </section>
  );
}

function ClientProfileRow({ profile }: { profile: APIKeyProfile }) {
  const { t } = useTranslation();
  const [value, setValue] = useState(profile.client_profile);
  const save = useSaveClientProfile();
  return (
    <div className='space-y-3 rounded-lg border bg-muted/20 p-4'>
      <Label htmlFor={`client-profile-${profile.id}`} className='min-w-0 text-base font-semibold break-words'>
        {profile.name}
      </Label>
      <div className='grid items-center gap-3 sm:grid-cols-[minmax(0,1fr)_auto]'>
        <div className='min-w-0'>
          <select
            id={`client-profile-${profile.id}`}
            className={`${selectClassName} text-base`}
            value={value}
            disabled={save.isPending}
            onChange={(event) => setValue(event.target.value as APIKeyProfile['client_profile'])}
          >
            <option value='default'>{t('axoEgress.client.default')}</option>
            <option value='omp'>{t('axoEgress.client.omp')}</option>
          </select>
        </div>
        <Button
          disabled={save.isPending || value === profile.client_profile}
          onClick={() =>
            save.mutate({ id: profile.id, client_profile: value }, { onSuccess: () => toast.success(t('axoEgress.client.saved')) })
          }
        >
          {t(save.isPending ? 'axoEgress.channel.saving' : 'axoEgress.channel.save')}
        </Button>
      </div>
      {save.error && <ErrorNotice error={save.error} />}
    </div>
  );
}
