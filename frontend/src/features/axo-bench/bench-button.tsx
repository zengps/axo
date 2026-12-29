import { Loader2, Play } from 'lucide-react';
import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { Button } from '@/components/ui/button';
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover';
import { useSelectedProjectId } from '@/stores/projectStore';
import { benchModels, cliNames, useLaunchBench, type BenchChannel, type Run } from './data';

export function BenchButton({ channel, userId }: { channel: BenchChannel; userId: string }) {
  const { t } = useTranslation();
  const projectId = useSelectedProjectId();
  const launch = useLaunchBench({ userId, projectId: projectId ?? '' });
  const [open, setOpen] = useState(false);
  const models = open ? benchModels(channel) : [];

  function choose(model: string, cli: Run['cli']) {
    if (launch.isPending) return;
    if (!projectId) return toast.error(t('bench.noProject'));
    launch.mutate({ channel_id: channel.id, model, cli }, {
      onSuccess: () => {
        setOpen(false);
        toast.success(t('bench.launchStarted', { cli: cliNames[cli], model }));
      },
      onError: (error) => toast.error(error.message),
    });
  }

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button type='button' variant='outline' size='sm' disabled={launch.isPending}
          title={t('bench.launchChoose', { channel: channel.name })}>
          {launch.isPending ? <Loader2 aria-hidden className='motion-safe:animate-spin' /> : <Play aria-hidden />}
          {t('sidebar.items.bench')}
        </Button>
      </PopoverTrigger>
      <PopoverContent align='end' className='w-80 p-3'>
        <p className='text-sm font-medium'>{t('bench.launchChoose', { channel: channel.name })}</p>
        <p className='text-muted-foreground mt-1 text-xs'>{t('bench.nativeHint')}</p>
        <div className='mt-3 max-h-72 space-y-2 overflow-y-auto pr-1'>
          {models.length ? models.map((model) => (
            <div key={model} className='space-y-1.5'>
              <p className='truncate font-mono text-xs' title={model}>{model}</p>
              <div className='grid grid-cols-2 gap-1.5'>
                {(Object.keys(cliNames) as Run['cli'][]).map((cli) => (
                  <Button key={cli} type='button' size='sm' variant='outline' className='h-8 text-xs'
                    onClick={() => choose(model, cli)}>
                    {cliNames[cli]}
                  </Button>
                ))}
              </div>
            </div>
          )) : <p role='alert' className='text-destructive text-xs'>{t('bench.noModel')}</p>}
        </div>
      </PopoverContent>
    </Popover>
  );
}
