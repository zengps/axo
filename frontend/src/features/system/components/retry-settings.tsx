'use client';

import React, { useState, useEffect, useCallback } from 'react';
import { Clock3, Loader2, Plus, Trash2, XCircle } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { usePermissions } from '@/hooks/usePermissions';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Separator } from '@/components/ui/separator';
import { Switch } from '@/components/ui/switch';
import { Textarea } from '@/components/ui/textarea';
import {
  useActiveWaits,
  useCancelActiveWait,
  useRetryPolicy,
  useUpdateRetryPolicy,
  type RetryPolicyInput,
} from '../data/system';

export function RetrySettings() {
  const { t, i18n } = useTranslation();
  const { isOwner } = usePermissions();
  const { data: retryPolicy, isLoading } = useRetryPolicy();
  const updateRetryPolicy = useUpdateRetryPolicy();
  const activeWaits = useActiveWaits();
  const cancelActiveWait = useCancelActiveWait();

  const [finiteHoldMaxWaitSeconds, setFiniteHoldMaxWaitSeconds] = useState(600);
  const [formData, setFormData] = useState<RetryPolicyInput>({
    enabled: true,
    maxChannelRetries: 3,
    maxSingleChannelRetries: 2,
    retryDelayMs: 1000,
    streamFirstEventTimeoutSeconds: 0,
    nonStreamResponseTimeoutSeconds: 0,
    loadBalancerStrategy: 'adaptive',
    traceStickyMode: 'PREFER_PREVIOUS_CHANNEL',
    emptyResponseDetection: false,
    ompErrorInterception: false,
    holdOnTotalFailure: false,
    holdMaxWaitSeconds: 600,
    upstreamErrorPolicy: {
      mode: 'passthrough',
      customMessage: '',
    },
    autoDisableChannel: {
      enabled: false,
      statuses: [],
    },
  });

  useEffect(() => {
    if (retryPolicy) {
      setFormData({
        enabled: retryPolicy.enabled,
        maxChannelRetries: retryPolicy.maxChannelRetries,
        maxSingleChannelRetries: retryPolicy.maxSingleChannelRetries,
        retryDelayMs: retryPolicy.retryDelayMs,
        streamFirstEventTimeoutSeconds: retryPolicy.streamFirstEventTimeoutSeconds,
        nonStreamResponseTimeoutSeconds: retryPolicy.nonStreamResponseTimeoutSeconds,
        loadBalancerStrategy: retryPolicy.loadBalancerStrategy,
        traceStickyMode: retryPolicy.traceStickyMode,
        emptyResponseDetection: retryPolicy.emptyResponseDetection,
        ompErrorInterception: retryPolicy.ompErrorInterception,
        holdOnTotalFailure: retryPolicy.holdOnTotalFailure,
        holdMaxWaitSeconds: retryPolicy.holdMaxWaitSeconds ?? 600,
        upstreamErrorPolicy: {
          mode: retryPolicy.upstreamErrorPolicy?.mode || 'passthrough',
          customMessage: retryPolicy.upstreamErrorPolicy?.customMessage || '',
        },
        autoDisableChannel: {
          enabled: retryPolicy.autoDisableChannel?.enabled || false,
          statuses: retryPolicy.autoDisableChannel?.statuses || [],
        },
      });
      setFiniteHoldMaxWaitSeconds(Math.max(1, Math.min(600, retryPolicy.holdMaxWaitSeconds ?? 600)));
    }
  }, [retryPolicy]);

  const handleInputChange = useCallback((field: keyof RetryPolicyInput, value: string | boolean | number) => {
    setFormData((prev) => ({
      ...prev,
      [field]: value,
    }));
  }, []);

  const handleUpstreamErrorPolicyChange = useCallback((field: 'mode' | 'customMessage', value: string) => {
    setFormData((prev) => ({
      ...prev,
      upstreamErrorPolicy: {
        ...prev.upstreamErrorPolicy,
        [field]: value,
      },
    }));
  }, []);

  const handleAutoDisableChannelChange = useCallback((field: 'enabled', value: boolean) => {
    setFormData((prev) => ({
      ...prev,
      autoDisableChannel: {
        ...prev.autoDisableChannel,
        [field]: value,
      },
    }));
  }, []);

  const handleStatusChange = useCallback((index: number, field: 'status' | 'times', value: number) => {
    setFormData((prev) => ({
      ...prev,
      autoDisableChannel: {
        ...prev.autoDisableChannel,
        statuses: prev.autoDisableChannel?.statuses?.map((s, i) => (i === index ? { ...s, [field]: value } : s)) || [],
      },
    }));
  }, []);

  const addStatus = useCallback(() => {
    setFormData((prev) => ({
      ...prev,
      autoDisableChannel: {
        ...prev.autoDisableChannel,
        statuses: [...(prev.autoDisableChannel?.statuses || []), { status: 500, times: 3 }],
      },
    }));
  }, []);

  const removeStatus = useCallback((index: number) => {
    setFormData((prev) => ({
      ...prev,
      autoDisableChannel: {
        ...prev.autoDisableChannel,
        statuses: prev.autoDisableChannel?.statuses?.filter((_, i) => i !== index) || [],
      },
    }));
  }, []);

  const handleSubmit = useCallback(
    async (e: React.FormEvent) => {
      e.preventDefault();
      await updateRetryPolicy.mutateAsync(formData);
    },
    [updateRetryPolicy, formData]
  );

  if (isLoading) {
    return (
      <div className='flex items-center justify-center p-8'>
        <Loader2 className='h-8 w-8 animate-spin' />
      </div>
    );
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('system.retry.title')}</CardTitle>
        <CardDescription>{t('system.retry.description')}</CardDescription>
      </CardHeader>
      <CardContent>
        <form onSubmit={handleSubmit} className='space-y-6'>
          {/* Enable/Disable Retry */}
          <div className='flex items-center justify-between' id='retry-enabled-switch'>
            <div className='space-y-0.5'>
              <Label htmlFor='retry-enabled' className='text-base'>
                {t('system.retry.enabled.label')}
              </Label>
              <div className='text-muted-foreground text-sm'>{t('system.retry.enabled.description')}</div>
            </div>
            <Switch id='retry-enabled' checked={formData.enabled} onCheckedChange={(checked) => handleInputChange('enabled', checked)} />
          </div>

          <Separator />

          <div className='space-y-4 rounded-lg border p-4'>
            <div className='space-y-1'>
              <h3 className='font-medium'>{t('system.retry.ompRecovery.title')}</h3>
              <p className='text-muted-foreground text-sm'>{t('system.retry.ompRecovery.description')}</p>
            </div>
            <div className='flex items-center justify-between gap-4'>
              <div className='space-y-0.5'>
                <Label htmlFor='omp-error-interception'>{t('system.retry.ompErrorInterception.label')}</Label>
                <p className='text-muted-foreground text-sm'>{t('system.retry.ompErrorInterception.description')}</p>
              </div>
              <Switch
                id='omp-error-interception'
                checked={formData.ompErrorInterception}
                onCheckedChange={(checked) => handleInputChange('ompErrorInterception', checked)}
              />
            </div>
            <div className='flex items-center justify-between gap-4'>
              <div className='space-y-0.5'>
                <Label htmlFor='hold-on-total-failure'>{t('system.retry.holdOnTotalFailure.label')}</Label>
                <p className='text-muted-foreground text-sm'>{t('system.retry.holdOnTotalFailure.description')}</p>
              </div>
              <Switch
                id='hold-on-total-failure'
                checked={formData.holdOnTotalFailure}
                onCheckedChange={(checked) => handleInputChange('holdOnTotalFailure', checked)}
              />
            </div>
            <div className='space-y-2'>
              <div className='flex items-center justify-between gap-4'>
                <div className='space-y-0.5'>
                  <Label htmlFor='hold-unlimited'>{t('system.retry.holdUnlimited.label')}</Label>
                  <p className='text-muted-foreground text-sm'>{t('system.retry.holdUnlimited.description')}</p>
                </div>
                <Switch
                  id='hold-unlimited'
                  checked={formData.holdMaxWaitSeconds === 0}
                  onCheckedChange={(checked) => handleInputChange('holdMaxWaitSeconds', checked ? 0 : finiteHoldMaxWaitSeconds)}
                />
              </div>
              {formData.holdMaxWaitSeconds > 0 && (
                <div className='space-y-2'>
                  <Label htmlFor='hold-max-wait-seconds'>{t('system.retry.holdMaxWaitSeconds.label')}</Label>
                  <p className='text-muted-foreground text-sm'>{t('system.retry.holdMaxWaitSeconds.description')}</p>
                  <Input
                    id='hold-max-wait-seconds'
                    type='number'
                    min='1'
                    max='600'
                    step='1'
                    value={formData.holdMaxWaitSeconds}
                    onChange={(e) => {
                      const seconds = Math.max(1, Math.min(600, Number(e.target.value) || 600));
                      setFiniteHoldMaxWaitSeconds(seconds);
                      handleInputChange('holdMaxWaitSeconds', seconds);
                    }}
                    className='w-32'
                  />
                </div>
              )}
            </div>
          </div>

          <Separator />

          <div className='space-y-4'>
            <div className='space-y-2'>
              <Label htmlFor='upstream-error-mode'>{t('system.retry.upstreamErrorPolicy.label')}</Label>
              <div className='text-muted-foreground mb-2 text-sm'>{t('system.retry.upstreamErrorPolicy.description')}</div>
              <Select
                value={formData.upstreamErrorPolicy?.mode || 'passthrough'}
                onValueChange={(value) => value && handleUpstreamErrorPolicyChange('mode', value)}
              >
                <SelectTrigger id='upstream-error-mode' className='w-56'>
                  <SelectValue placeholder={t('system.retry.upstreamErrorPolicy.placeholder')} />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value='passthrough'>{t('system.retry.upstreamErrorPolicy.options.passthrough')}</SelectItem>
                  <SelectItem value='hidden'>{t('system.retry.upstreamErrorPolicy.options.hidden')}</SelectItem>
                  <SelectItem value='custom'>{t('system.retry.upstreamErrorPolicy.options.custom')}</SelectItem>
                </SelectContent>
              </Select>
            </div>

            {formData.upstreamErrorPolicy?.mode === 'custom' && (
              <div className='space-y-2'>
                <Label htmlFor='upstream-error-custom-message'>{t('system.retry.upstreamErrorPolicy.customMessage.label')}</Label>
                <Textarea
                  id='upstream-error-custom-message'
                  value={formData.upstreamErrorPolicy?.customMessage || ''}
                  onChange={(e) => handleUpstreamErrorPolicyChange('customMessage', e.target.value)}
                  placeholder={t('system.retry.upstreamErrorPolicy.customMessage.placeholder')}
                  className='min-h-20'
                />
              </div>
            )}
          </div>

          <Separator />

          {/* Retry Configuration - Only show when enabled */}
          {formData.enabled && (
            <div className='space-y-4'>
              <div className='bg-muted/20 space-y-4 rounded-lg border p-4'>
                <div className='flex flex-wrap gap-x-8 gap-y-5'>
                  <div className='min-w-56 flex-1 space-y-2'>
                    <Label htmlFor='load-balancer-strategy'>{t('system.retry.loadBalancerStrategy.label')}</Label>
                    <div className='text-muted-foreground text-sm'>{t('system.retry.loadBalancerStrategy.description')}</div>
                    <Select
                      value={formData.loadBalancerStrategy || 'adaptive'}
                      onValueChange={(value) => value && handleInputChange('loadBalancerStrategy', value)}
                    >
                      <SelectTrigger id='load-balancer-strategy' className='w-56'>
                        <SelectValue placeholder={t('system.retry.loadBalancerStrategy.placeholder')} />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value='adaptive'>{t('system.retry.loadBalancerStrategy.options.adaptive')}</SelectItem>
                        <SelectItem value='failover'>{t('system.retry.loadBalancerStrategy.options.failover')}</SelectItem>
                        <SelectItem value='circuit-breaker'>{t('system.retry.loadBalancerStrategy.options.circuitBreaker')}</SelectItem>
                        <SelectItem value='round-robin'>{t('system.retry.loadBalancerStrategy.options.roundRobin')}</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>

                  <div className='min-w-56 flex-1 space-y-2'>
                    <Label htmlFor='trace-sticky-mode'>{t('system.retry.traceStickyMode.label')}</Label>
                    <div className='text-muted-foreground text-sm'>{t('system.retry.traceStickyMode.description')}</div>
                    <Select
                      value={formData.traceStickyMode || 'PREFER_PREVIOUS_CHANNEL'}
                      onValueChange={(value) => value && handleInputChange('traceStickyMode', value)}
                    >
                      <SelectTrigger id='trace-sticky-mode' className='w-56'>
                        <SelectValue placeholder={t('system.retry.traceStickyMode.placeholder')} />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value='PREFER_PREVIOUS_CHANNEL'>{t('system.retry.traceStickyMode.options.preferPreviousChannel')}</SelectItem>
                        <SelectItem value='DISABLED'>{t('system.retry.traceStickyMode.options.disabled')}</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>
                </div>

                {formData.loadBalancerStrategy && (
                  <div className='bg-muted/50 rounded-md border p-3'>
                    <div className='text-muted-foreground text-xs leading-relaxed'>
                      {t(`system.retry.loadBalancerStrategy.documentation.${formData.loadBalancerStrategy}`)}
                    </div>
                  </div>
                )}
              </div>

              {/* Max Channel Retries */}
              <div className='space-y-2' id='retry-max-retries'>
                <Label htmlFor='max-channel-retries'>{t('system.retry.maxChannelRetries.label')}</Label>
                <div className='text-muted-foreground mb-2 text-sm'>{t('system.retry.maxChannelRetries.description')}</div>
                <Input
                  id='max-channel-retries'
                  type='number'
                  min='0'
                  max='20'
                  value={formData.maxChannelRetries}
                  onChange={(e) => handleInputChange('maxChannelRetries', parseInt(e.target.value) || 0)}
                  className='w-32'
                />
              </div>

              {/* Max Single Channel Retries */}
              <div className='space-y-2'>
                <Label htmlFor='max-single-channel-retries'>{t('system.retry.maxSingleChannelRetries.label')}</Label>
                <div className='text-muted-foreground mb-2 text-sm'>{t('system.retry.maxSingleChannelRetries.description')}</div>
                <Input
                  id='max-single-channel-retries'
                  type='number'
                  min='0'
                  max='5'
                  value={formData.maxSingleChannelRetries}
                  onChange={(e) => handleInputChange('maxSingleChannelRetries', parseInt(e.target.value) || 0)}
                  className='w-32'
                />
              </div>

              {/* Retry Delay */}
              <div className='space-y-2'>
                <Label htmlFor='retry-delay'>{t('system.retry.retryDelayMs.label')}</Label>
                <div className='text-muted-foreground mb-2 text-sm'>{t('system.retry.retryDelayMs.description')}</div>
                <div className='flex items-center space-x-2'>
                  <Input
                    id='retry-delay'
                    type='number'
                    min='100'
                    max='10000'
                    step='100'
                    value={formData.retryDelayMs}
                    onChange={(e) => handleInputChange('retryDelayMs', parseInt(e.target.value) || 1000)}
                    className='w-32'
                  />
                  <span className='text-muted-foreground text-sm'>ms</span>
                </div>
              </div>

              {/* Response Timeouts */}
              <div className='grid gap-4 md:grid-cols-2'>
                <div className='space-y-2'>
                  <Label htmlFor='stream-first-event-timeout'>{t('system.retry.streamFirstEventTimeoutSeconds.label')}</Label>
                  <div className='text-muted-foreground mb-2 text-sm'>{t('system.retry.streamFirstEventTimeoutSeconds.description')}</div>
                  <div className='flex items-center space-x-2'>
                    <Input
                      id='stream-first-event-timeout'
                      type='number'
                      min='0'
                      max='600'
                      value={formData.streamFirstEventTimeoutSeconds}
                      onChange={(e) => handleInputChange('streamFirstEventTimeoutSeconds', parseInt(e.target.value) || 0)}
                      className='w-32'
                    />
                    <span className='text-muted-foreground text-sm'>s</span>
                  </div>
                </div>

                <div className='space-y-2'>
                  <Label htmlFor='non-stream-response-timeout'>{t('system.retry.nonStreamResponseTimeoutSeconds.label')}</Label>
                  <div className='text-muted-foreground mb-2 text-sm'>{t('system.retry.nonStreamResponseTimeoutSeconds.description')}</div>
                  <div className='flex items-center space-x-2'>
                    <Input
                      id='non-stream-response-timeout'
                      type='number'
                      min='0'
                      max='600'
                      value={formData.nonStreamResponseTimeoutSeconds}
                      onChange={(e) => handleInputChange('nonStreamResponseTimeoutSeconds', parseInt(e.target.value) || 0)}
                      className='w-32'
                    />
                    <span className='text-muted-foreground text-sm'>s</span>
                  </div>
                </div>
              </div>

              {/* Empty Response Detection */}
              <div className='flex items-center justify-between'>
                <div className='space-y-0.5'>
                  <Label htmlFor='empty-response-detection' className='text-base'>
                    {t('system.retry.emptyResponseDetection.label')}
                  </Label>
                  <div className='text-muted-foreground text-sm'>{t('system.retry.emptyResponseDetection.description')}</div>
                </div>
                <Switch
                  id='empty-response-detection'
                  checked={formData.emptyResponseDetection || false}
                  onCheckedChange={(checked) => handleInputChange('emptyResponseDetection', checked)}
                />
              </div>

              <Separator />

              {/* Auto Disable Channel */}
              <div className='space-y-4'>
                <div className='flex items-center justify-between'>
                  <div className='space-y-0.5'>
                    <Label htmlFor='auto-disable-channel' className='text-base'>
                      {t('system.retry.autoDisableChannel.label')}
                    </Label>
                    <div className='text-muted-foreground text-sm'>{t('system.retry.autoDisableChannel.description')}</div>
                  </div>
                  <Switch
                    id='auto-disable-channel'
                    checked={formData.autoDisableChannel?.enabled || false}
                    onCheckedChange={(checked) => handleAutoDisableChannelChange('enabled', checked)}
                  />
                </div>

                {formData.autoDisableChannel?.enabled && (
                  <div className='space-y-3'>
                    <div className='flex items-center justify-between'>
                      <Label className='text-sm font-medium'>{t('system.retry.autoDisableChannel.statuses.label')}</Label>
                      <Button type='button' variant='outline' size='sm' onClick={addStatus}>
                        <Plus className='mr-1 h-4 w-4' />
                        {t('system.retry.autoDisableChannel.statuses.add')}
                      </Button>
                    </div>

                    {formData.autoDisableChannel?.statuses && formData.autoDisableChannel.statuses.length > 0 ? (
                      <div className='space-y-2'>
                        {formData.autoDisableChannel.statuses.map((statusItem, index) => (
                          <div key={index} className='flex items-center space-x-2'>
                            <Input
                              type='number'
                              placeholder={t('system.retry.autoDisableChannel.statuses.statusPlaceholder')}
                              value={statusItem.status}
                              onChange={(e) => handleStatusChange(index, 'status', parseInt(e.target.value) || 0)}
                              className='w-24'
                              min='400'
                              max='599'
                            />
                            <Input
                              type='number'
                              placeholder={t('system.retry.autoDisableChannel.statuses.timesPlaceholder')}
                              value={statusItem.times}
                              onChange={(e) => handleStatusChange(index, 'times', parseInt(e.target.value) || 0)}
                              className='w-24'
                              min='1'
                              max='100'
                            />
                            <span className='text-muted-foreground text-sm'>{t('system.retry.autoDisableChannel.statuses.times')}</span>
                            <Button type='button' variant='ghost' size='icon' onClick={() => removeStatus(index)}>
                              <Trash2 className='h-4 w-4' />
                            </Button>
                          </div>
                        ))}
                      </div>
                    ) : (
                      <div className='text-muted-foreground text-sm'>{t('system.retry.autoDisableChannel.statuses.empty')}</div>
                    )}
                  </div>
                )}
              </div>
            </div>
          )}

          <Separator />

          {/* Submit Button */}
          <div className='flex justify-end'>
            <Button type='submit' disabled={updateRetryPolicy.isPending} className='min-w-24'>
              {updateRetryPolicy.isPending ? <Loader2 className='h-4 w-4 animate-spin' /> : t('common.buttons.save')}
            </Button>
          </div>
        </form>

        {isOwner && (
          <section className='mt-6 space-y-4 border-t pt-6' aria-labelledby='active-waits-heading'>
            <div className='space-y-1'>
              <h3 id='active-waits-heading' className='flex items-center gap-2 font-medium'>
                <Clock3 className='h-4 w-4' />
                {t('system.retry.activeWaits.title')}
              </h3>
              <p className='text-muted-foreground text-sm'>{t('system.retry.activeWaits.description')}</p>
            </div>
            {activeWaits.isLoading && (
              <p className='text-muted-foreground text-sm'>{t('system.retry.activeWaits.loading')}</p>
            )}
            {activeWaits.isError && (
              <p role='alert' className='text-destructive text-sm'>{t('system.retry.activeWaits.loadFailed')}</p>
            )}
            {cancelActiveWait.isError && (
              <p role='alert' className='text-destructive text-sm'>{t('system.retry.activeWaits.cancelFailed')}</p>
            )}
            {!activeWaits.isError && activeWaits.data?.waits.length === 0 && (
              <p className='text-muted-foreground text-sm'>{t('system.retry.activeWaits.empty')}</p>
            )}
            {!activeWaits.isError && activeWaits.data?.waits.map((wait) => (
              <div key={wait.id} className='space-y-3 rounded-lg border p-4'>
                <div className='flex flex-wrap items-center justify-between gap-3'>
                  <div className='min-w-0 space-y-1'>
                    <p className='break-all font-medium'>{wait.model}</p>
                    <p className='text-muted-foreground break-all text-xs'>
                      {t('system.retry.activeWaits.id')}: {wait.id}
                    </p>
                  </div>
                  <Button
                    type='button'
                    variant='outline'
                    size='sm'
                    disabled={cancelActiveWait.isPending}
                    onClick={() => cancelActiveWait.mutate(wait.id)}
                  >
                    {cancelActiveWait.isPending && cancelActiveWait.variables === wait.id ? (
                      <Loader2 className='mr-2 h-4 w-4 animate-spin' />
                    ) : (
                      <XCircle className='mr-2 h-4 w-4' />
                    )}
                    {t('system.retry.activeWaits.cancel')}
                  </Button>
                </div>
                <dl className='grid gap-3 text-sm sm:grid-cols-2'>
                  <div>
                    <dt className='text-muted-foreground'>{t('system.retry.activeWaits.startedAt')}</dt>
                    <dd><time dateTime={wait.startedAt}>{new Date(wait.startedAt).toLocaleString(i18n.language)}</time></dd>
                  </div>
                  <div>
                    <dt className='text-muted-foreground'>{t('system.retry.activeWaits.nextRetryAt')}</dt>
                    <dd>
                      {wait.nextRetryAt ? (
                        <time dateTime={wait.nextRetryAt}>{new Date(wait.nextRetryAt).toLocaleString(i18n.language)}</time>
                      ) : t('system.retry.activeWaits.retrying')}
                    </dd>
                  </div>
                  <div className='sm:col-span-2'>
                    <dt className='text-muted-foreground'>{t('system.retry.activeWaits.lastErrorSummary')}</dt>
                    <dd className='whitespace-pre-wrap break-words'>{wait.lastErrorSummary || t('system.retry.activeWaits.noError')}</dd>
                  </div>
                </dl>
              </div>
            ))}
          </section>
        )}
      </CardContent>
    </Card>
  );
}
