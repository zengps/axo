'use client';

import { useEffect, useRef, useState } from 'react';
import { z } from 'zod';
import { useForm } from 'react-hook-form';
import { zodResolver } from '@hookform/resolvers/zod';
import { IconPlayerPlay } from '@tabler/icons-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Form, FormControl, FormDescription, FormField, FormItem, FormLabel, FormMessage } from '@/components/ui/form';
import { Input } from '@/components/ui/input';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Switch } from '@/components/ui/switch';
import { useUpdateChannelSettings, useTestChannel } from '../data/channels';
import { Channel } from '../data/schema';
import { describeCredentialProxy, matchingProxyPreset } from '../utils/egress';
import type { EgressChannel, SiteAccount } from '@/features/axo-egress/data/egress';
import { ErrorDisplay } from '../utils/error-formatter';
import { useProxyPresets, useSaveProxyPreset } from '@/features/system/data/system';
import { usePermissions } from '@/hooks/usePermissions';

interface Props {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  currentRow: Channel;
  egressChannel?: EgressChannel;
  accounts?: SiteAccount[];
}

// Proxy type enum
export enum ProxyType {
  DISABLED = 'disabled',
  ENVIRONMENT = 'environment',
  URL = 'url',
}

// Proxy configuration schema
const proxyConfigSchema = z
  .object({
    type: z.nativeEnum(ProxyType),
    url: z.string().optional(),
    username: z.string().optional(),
    password: z.string().optional(),
    disableConnectionReuse: z.boolean().optional(),
  })
  .refine(
    (data) => {
      // If type is URL, url field is required
      if (data.type === ProxyType.URL) {
        return !!data.url && data.url.trim() !== '';
      }
      return true;
    },
    {
      message: 'Proxy URL is required when type is URL',
      path: ['url'],
    }
  );

type ProxyConfig = z.infer<typeof proxyConfigSchema>;

export function ChannelsProxyDialog({ open, onOpenChange, currentRow, egressChannel, accounts }: Props) {
  const { t } = useTranslation();
  const updateChannel = useUpdateChannelSettings();
  const testChannel = useTestChannel({ silent: true });
  const [isTesting, setIsTesting] = useState(false);
  const saveProxyPreset = useSaveProxyPreset();
  const { hasSystemScope } = usePermissions();
  const [testResult, setTestResult] = useState<{ success: boolean; notApplicable?: boolean; message?: string | null; latency?: number } | null>(null);

  const form = useForm<ProxyConfig>({
    resolver: zodResolver(proxyConfigSchema),
    defaultValues: {
      type: (currentRow.settings?.proxy?.type as ProxyType) || ProxyType.ENVIRONMENT,
      url: currentRow.settings?.proxy?.url || '',
      username: currentRow.settings?.proxy?.username || '',
      password: currentRow.settings?.proxy?.password || '',
      disableConnectionReuse: currentRow.settings?.proxy?.disableConnectionReuse || false,
    },
  });

  // A connection result describes only the exact draft tested, including preset credentials.
  const draftRevision = useRef(0);
  useEffect(() => {
    const subscription = form.watch(() => {
      draftRevision.current++;
      setTestResult(null);
    });
    return () => {
      draftRevision.current++;
      subscription.unsubscribe();
    };
  }, [form, open]);

  const selectedProxyType = form.watch('type');
  const strict = (egressChannel?.config.isolation ?? currentRow.settings?.axoEgress?.config?.isolation) === 'strict';
  const directory = useProxyPresets(open && selectedProxyType === ProxyType.URL);
  const proxyPresets = directory.data ?? [];
  const selectedPreset = matchingProxyPreset(proxyPresets, form.watch('url'), form.watch('username'), form.watch('password'));

  const handlePresetSelect = (presetUrl: string) => {
    const preset = proxyPresets.find((p) => p.url === presetUrl);
    if (preset) {
      form.setValue('type', ProxyType.URL);
      form.setValue('url', preset.url);
      form.setValue('username', preset.username || '');
      form.setValue('password', preset.password || '');
    }
  };

  const onSubmit = async (values: ProxyConfig) => {
    try {
      // Prepare proxy config
      const proxyConfig = {
        type: values.type,
        ...(values.type === ProxyType.URL && {
          url: values.url,
          username: values.username || undefined,
          password: values.password || undefined,
          disableConnectionReuse: values.disableConnectionReuse,
        }),
      };

      await updateChannel.mutateAsync({ id: currentRow.id, patch: { proxy: proxyConfig } });
      toast.success(t('channels.messages.updateSuccess'));
      // Editing one channel's credentials must not replace a saved directory entry.
      if (hasSystemScope('write_settings') && values.type === ProxyType.URL && values.url && directory.data &&
          !proxyPresets.some((preset) => preset.url === values.url)) {
        saveProxyPreset.mutate({
          url: values.url,
          username: values.username || undefined,
          password: values.password || undefined,
        });
      }
      onOpenChange(false);
    } catch (_error) {
      toast.error(t('common.errors.internalServerError'));
    }
  };

  const handleTest = async (values: ProxyConfig) => {
    const revision = draftRevision.current;
    setIsTesting(true);
    setTestResult(null);

    try {

      // Prepare proxy config for testing
      const proxyConfig = {
        type: values.type,
        ...(values.type === ProxyType.URL && {
          url: values.url,
          username: values.username || undefined,
          password: values.password || undefined,
          disableConnectionReuse: values.disableConnectionReuse,
        }),
      };

      const result = await testChannel.mutateAsync({
        channelID: currentRow.id,
        modelID: currentRow.defaultTestModel,
        proxy: proxyConfig,
      });

      if (revision !== draftRevision.current) return;
      setTestResult({
        success: result.success,
        notApplicable: result.notApplicable,
        message: result.success ? result.message : result.error || 'Unknown error',
        latency: result.latency,
      });

      if (result.success) {
        toast.success(t('channels.dialogs.proxy.testSuccess'));
      } else if (result.notApplicable) {
        toast.info(t('channels.dialogs.test.notApplicable'), { description: result.error || undefined });
      } else {
        toast.error(result.error || t('channels.dialogs.proxy.testFailed'));
      }
    } catch (error) {
      if (revision !== draftRevision.current) return;
      const errorMessage = error instanceof Error ? error.message : 'Unknown error';
      setTestResult({
        success: false,
        message: errorMessage,
      });
      toast.error(errorMessage);
    } finally {
      setIsTesting(false);
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(state) => {
        if (!state) {
          form.reset();
          setTestResult(null);
        }
        onOpenChange(state);
      }}
    >
      <DialogContent className='sm:max-w-2xl'>
        <DialogHeader className='text-left'>
          <DialogTitle>{t('channels.dialogs.proxy.title')}</DialogTitle>
          <DialogDescription>{t('channels.dialogs.proxy.description', { name: currentRow.name })}</DialogDescription>
        </DialogHeader>

        <div className='space-y-6'>
          <section aria-label={t('axoEgress.matrix.exit')} className='rounded-md border p-3 text-sm'>
            <h3 className='mb-1 font-semibold'>{t('axoEgress.matrix.exit')}</h3>
            {egressChannel?.credentials.length ? (
              <dl className='max-h-32 space-y-1 overflow-y-auto'>
                {egressChannel.credentials.map((key) => {
                  const route = describeCredentialProxy(key, t);
                  const account = key.proxy_source === 'account' ? accounts?.find((item) => item.id === key.account_id) : undefined;
                  return (
                    <div key={key.id} className='flex flex-wrap justify-between gap-x-4 gap-y-1'>
                      <dt className='text-muted-foreground break-all'>
                        {[key.label, account?.name, !key.enabled && t('axoEgress.channel.keyDisabled')].filter(Boolean).join(' · ')}
                      </dt>
                      <dd className='break-all font-medium'>{route.detail ?? route.label}</dd>
                    </div>
                  );
                })}
              </dl>
            ) : (
              <p className='text-muted-foreground'>{t(egressChannel ? 'axoEgress.matrix.noKeys' : 'channels.dialogs.proxy.stateUnavailable')}</p>
            )}
          </section>
          <Card>
            <CardHeader>
              <CardTitle className='text-lg'>{t('channels.dialogs.proxy.config.title')}</CardTitle>
              <CardDescription>{t(strict ? 'channels.dialogs.proxy.strictHint' : 'channels.dialogs.proxy.config.description')}</CardDescription>
            </CardHeader>
            <CardContent>
              <Form {...form}>
                <form className='space-y-4'>
                  <FormField
                    control={form.control}
                    name='type'
                    render={({ field }) => (
                      <FormItem>
                        <FormLabel>{t('channels.dialogs.proxy.fields.type.label')}</FormLabel>
                        <Select onValueChange={field.onChange} value={field.value}>
                          <FormControl>
                            <SelectTrigger>
                              <SelectValue placeholder={t('channels.dialogs.proxy.fields.type.placeholder')} />
                            </SelectTrigger>
                          </FormControl>
                          <SelectContent>
                            <SelectItem value={ProxyType.DISABLED}>{t('axoEgress.source.direct')}</SelectItem>
                            <SelectItem value={ProxyType.ENVIRONMENT}>{t('channels.dialogs.proxy.types.environment')}</SelectItem>
                            <SelectItem value={ProxyType.URL}>{t('channels.dialogs.proxy.types.url')}</SelectItem>
                          </SelectContent>
                        </Select>
                        <FormMessage />
                      </FormItem>
                    )}
                  />

                  {selectedProxyType === ProxyType.URL && proxyPresets.length > 0 && (
                    <FormItem>
                      <FormLabel>{t('channels.dialogs.proxy.presets.label')}</FormLabel>
                      <Select value={selectedPreset} onValueChange={handlePresetSelect}>
                        <FormControl>
                          <SelectTrigger data-testid='channel-proxy-preset'>
                            <SelectValue placeholder={t('channels.dialogs.proxy.presets.placeholder')} />
                          </SelectTrigger>
                        </FormControl>
                        <SelectContent>
                          {proxyPresets.map((preset) => (
                            <SelectItem key={preset.url} value={preset.url}>
                              {preset.name || preset.url}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </FormItem>
                  )}

                  {selectedProxyType === ProxyType.URL && (
                    <>
                      <FormField
                        control={form.control}
                        name='url'
                        render={({ field }) => (
                          <FormItem>
                            <FormLabel>{t('channels.dialogs.proxy.fields.url.label')}</FormLabel>
                            <FormControl>
                              <Input placeholder={t('channels.dialogs.proxy.fields.url.placeholder')} {...field} onChange={(event) => {
                                if (selectedPreset && selectedPreset !== event.target.value) {
                                  form.setValue('username', '');
                                  form.setValue('password', '');
                                }
                                field.onChange(event);
                              }} />
                            </FormControl>
                            <FormMessage />
                          </FormItem>
                        )}
                      />

                      <FormField
                        control={form.control}
                        name='username'
                        render={({ field }) => (
                          <FormItem>
                            <FormLabel>{t('channels.dialogs.proxy.fields.username.label')}</FormLabel>
                            <FormControl>
                              <Input placeholder={t('channels.dialogs.proxy.fields.username.placeholder')} {...field} />
                            </FormControl>
                            <FormMessage />
                          </FormItem>
                        )}
                      />

                      <FormField
                        control={form.control}
                        name='password'
                        render={({ field }) => (
                          <FormItem>
                            <FormLabel>{t('channels.dialogs.proxy.fields.password.label')}</FormLabel>
                            <FormControl>
                              <Input type='password' placeholder={t('channels.dialogs.proxy.fields.password.placeholder')} {...field} />
                            </FormControl>
                            <FormMessage />
                          </FormItem>
                        )}
                      />

                      <FormField
                        control={form.control}
                        name='disableConnectionReuse'
                        render={({ field }) => (
                          <FormItem className='flex flex-row items-center justify-between gap-4 rounded-md border p-3'>
                            <div className='space-y-0.5'>
                              <FormLabel>{t('channels.dialogs.proxy.fields.disableConnectionReuse.label')}</FormLabel>
                              <FormDescription>{t('channels.dialogs.proxy.fields.disableConnectionReuse.description')}</FormDescription>
                            </div>
                            <FormControl>
                              <Switch checked={field.value} onCheckedChange={field.onChange} />
                            </FormControl>
                          </FormItem>
                        )}
                      />
                    </>
                  )}

                  {!strict && selectedProxyType === ProxyType.ENVIRONMENT && (
                    <div className='text-muted-foreground rounded-md border p-3 text-sm'>{t('channels.dialogs.proxy.environmentHint')}</div>
                  )}
                </form>
              </Form>
            </CardContent>
          </Card>

          {/* Test Result Card */}
          {testResult && (
            <Card className={testResult.notApplicable ? undefined : testResult.success ? 'border-green-200' : 'border-red-200'}>
              <CardHeader>
                <CardTitle className={`text-lg ${testResult.notApplicable ? 'text-muted-foreground' : testResult.success ? 'text-green-800' : 'text-red-800'}`}>
                  {testResult.notApplicable ? t('channels.dialogs.test.notApplicable') : testResult.success ? t('channels.dialogs.proxy.testSuccess') : t('channels.dialogs.proxy.testFailed')}
                </CardTitle>
              </CardHeader>
              <CardContent>
                {testResult.latency && (
                  <p className='text-sm'>
                    <span className='font-medium'>{t('channels.dialogs.proxy.latency')}:</span> {testResult.latency.toFixed(2)}s
                  </p>
                )}
                {testResult.message && (
                  <div className='mt-2'>
                    <ErrorDisplay error={testResult.message} />
                  </div>
                )}
              </CardContent>
            </Card>
          )}
        </div>

        <DialogFooter className='flex justify-between'>
          <Button type='button' variant='outline' onClick={form.handleSubmit(handleTest)} disabled={isTesting || testChannel.isPending}>
            <IconPlayerPlay className='mr-2 h-4 w-4' />
            {isTesting ? t('channels.dialogs.proxy.testing') : t('channels.dialogs.proxy.test')}
          </Button>
          <div className='flex gap-2'>
            <Button type='button' variant='outline' onClick={() => onOpenChange(false)}>
              {t('common.buttons.cancel')}
            </Button>
            <Button type='button' onClick={form.handleSubmit(onSubmit)} disabled={updateChannel.isPending}>
              {updateChannel.isPending ? t('common.buttons.saving') : t('common.buttons.save')}
            </Button>
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
