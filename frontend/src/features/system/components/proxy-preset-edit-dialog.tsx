'use client';

import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { ExitPortDetails, type ExitPortInventory } from '@/features/axo-egress/components/shared-exit-card';
import { inspectPresetAddress, preparePresetChange, presetName } from '../data/proxy-preset-address';
import { useManageProxyPreset, type ProxyPresetSummary } from '../data/system';

interface Props {
  preset?: ProxyPresetSummary;
  initialAddress?: string;
  inventory?: ExitPortInventory;
  onClose: () => void;
}

export function ProxyPresetEditDialog({ preset, initialAddress = '', inventory, onClose }: Props) {
  const { t } = useTranslation();
  const save = useManageProxyPreset();
  const hiddenAddress = !!preset && !inspectPresetAddress(preset.url)?.editable;
  const [name, setName] = useState(presetName(preset?.name));
  const [address, setAddress] = useState(preset && !hiddenAddress ? preset.url : initialAddress);
  const [problem, setProblem] = useState('');
  const originalEndpoint = inspectPresetAddress(preset?.url ?? `http://${initialAddress}`)?.endpoint;
  const currentAddress = hiddenAddress && !address ? preset!.url : address.includes('://') ? address : `http://${address}`;
  const currentEndpoint = inspectPresetAddress(currentAddress)?.endpoint;
  // Only a live inventory grant for the opened endpoint can expose controls. An unsaved URL change grants nothing.
  const port = inventory?.verified && currentEndpoint === originalEndpoint
    ? inventory.rows?.find((row) => row.address === currentEndpoint && row.nodeControl)
    : undefined;

  const submit = (event: React.FormEvent) => {
    event.preventDefault();
    if (save.isPending || problem) return;
    const change = preparePresetChange(name, address, preset);
    if (!change || (!hiddenAddress && !address.trim())) {
      setProblem(presetName(name) !== name.trim() ? 'system.proxy.invalidName' : 'system.proxy.invalidAddress');
      return;
    }
    setProblem('');
    save.mutate(change, { onSuccess: onClose });
  };

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !save.isPending) onClose(); }}>
      <DialogContent className='max-h-[85vh] overflow-y-auto sm:max-w-md'>
        <DialogHeader className='text-left'>
          <DialogTitle>{t(preset ? 'system.proxy.edit.title' : 'system.proxy.create')}</DialogTitle>
          <DialogDescription>{t('system.proxy.edit.description')}</DialogDescription>
        </DialogHeader>

        <form onSubmit={submit} className='space-y-4' autoComplete='off'>
          <label className='grid gap-2 text-sm font-medium'>
            {t('system.proxy.columns.name')}
            <Input name='name' value={name} placeholder={t('system.proxy.edit.namePlaceholder')}
              onChange={(event) => {
                if (presetName(event.target.value) !== event.target.value.trim()) { setProblem('system.proxy.invalidName'); return; }
                setName(event.target.value);
                setProblem('');
              }} />
          </label>
          <label className='grid gap-2 text-sm font-medium'>
            {t('system.proxy.columns.url')}
            <Input name='url' dir='ltr' autoCapitalize='none' spellCheck={false} value={address}
              placeholder={hiddenAddress ? t('system.proxy.keepAddress') : '127.0.0.1:8080'}
              onChange={(event) => {
                const next = event.target.value;
                // Reject pasted userinfo, paths and query tokens instead of echoing them into the form.
                if (/[@?#\\]/.test(next) || /\/[^/]/.test(next.replace(/^[a-z][a-z\d+.-]*:\/{0,2}/i, ''))) {
                  setProblem('system.proxy.invalidAddress');
                  return;
                }
                setAddress(next);
                setProblem('');
              }} />
          </label>
          <p className='text-muted-foreground text-sm'>{t('system.proxy.addressHint')}</p>
          {preset && <p className='text-muted-foreground text-sm'>{t('system.proxy.credentialsHint')}</p>}
          {hiddenAddress && <p className='text-muted-foreground text-sm'>{t('system.proxy.keepAddress')}</p>}
          {problem && <p role='alert' className='text-destructive text-sm'>{t(problem)}</p>}
          <DialogFooter>
            <Button type='button' variant='outline' disabled={save.isPending} onClick={onClose}>
              {t('common.buttons.cancel')}
            </Button>
            <Button type='submit' disabled={save.isPending || !!problem}>
              {t(save.isPending ? 'common.buttons.saving' : 'common.buttons.save')}
            </Button>
          </DialogFooter>
        </form>
        {port && inventory && (
          <section className='min-w-0 space-y-2 border-t pt-4' aria-label={t('system.proxy.edit.port')}>
            <h3 className='text-sm font-medium'>{t('system.proxy.edit.port')}</h3>
            <ExitPortDetails row={port} verified={inventory.verified} inventoryBusy={inventory.inventoryBusy} />
          </section>
        )}
      </DialogContent>
    </Dialog>
  );
}