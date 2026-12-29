import { useTranslation } from 'react-i18next';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { cn } from '@/lib/utils';
import type { Credential } from '@/features/axo-egress/data/egress';
import { describeCredentialProxy } from '@/features/channels/utils/egress';
import { deriveRowHealthDisplay } from '../data/proxy-health';
import { inspectPresetAddress } from '../data/proxy-preset-address';
import { proxyPresetKey, useProxyDisplayData } from './proxy-display-context';
import { ProxyLocation } from './proxy-location';

type ProxyRoute = Pick<Credential, 'effective_proxy' | 'proxy_source'>;

export function EffectiveProxy({ route, className }: { route: ProxyRoute; className?: string }) {
  const { t } = useTranslation();
  const { names, rows, health, now } = useProxyDisplayData();
  const value = route.effective_proxy;
  const source = route.proxy_source;
  const conflict = (value === 'direct' && source !== undefined && source !== 'direct' && source !== 'environment') ||
    (value !== 'direct' && value !== undefined && value !== 'unconfigured' && (source === 'direct' || source === 'unconfigured'));
  if (conflict) return <span className='text-muted-foreground text-xs'>{t('system.proxy.route.conflict')}</span>;
  const description = describeCredentialProxy(route, t);
  const address = value && source !== 'scoped_only' ? inspectPresetAddress(value) : null;
  const key = address && value ? proxyPresetKey(value) : null;
  const name = key ? names.get(key) : undefined;
  const title = name || description.label;
  const primary = <span className={cn('block max-w-56 truncate text-xs font-medium', !name && 'font-mono')} title={title}>{title}</span>;
  const knownSource = source === 'account' || source === 'channel' || source === 'environment';
  const row = knownSource && address?.endpoint ? rows.get(address.endpoint) : undefined;
  const display = health ? deriveRowHealthDisplay(health, row, false, now) : null;
  return <div className={cn('min-w-0 space-y-1 text-left', className)}>
    {description.detail ? <Tooltip><TooltipTrigger asChild><span tabIndex={0} className='block w-fit max-w-full'>{primary}</span></TooltipTrigger>
      <TooltipContent>{description.detail}</TooltipContent></Tooltip> : primary}
    {address?.endpoint && knownSource && (display
      ? <ProxyLocation display={display} showStatus />
      : <span className='text-muted-foreground text-xs'>{t('system.proxy.route.healthUnavailable')}</span>)}
    {address?.endpoint && !knownSource && <span className='text-muted-foreground text-xs'>{t('system.proxy.route.sourceUnknown')}</span>}
  </div>;
}


export function CredentialProxySummary({ credentials }: { credentials: Credential[] }) {
  const { t } = useTranslation();
  const routes = new Map<string, { route: Credential; labels: string[] }>();
  for (const credential of credentials) {
    // Compare the complete server-resolved route and source, not display names or ports.
    const key = JSON.stringify([credential.effective_proxy, credential.proxy_source]);
    const existing = routes.get(key);
    if (existing) existing.labels.push(credential.label);
    else routes.set(key, { route: credential, labels: [credential.label] });
  }
  if (!routes.size) return <span className='text-muted-foreground text-xs'>{t('axoEgress.matrix.noKeys')}</span>;
  return <div className='space-y-2 text-left'>
    {routes.size > 1 && <span className='text-muted-foreground text-xs'>{t('system.proxy.route.multiple')}</span>}
    {[...routes.values()].map(({ route, labels }, index) => <div key={index} className='space-y-0.5'>
      {routes.size > 1 && <p className='text-muted-foreground max-w-56 truncate text-[10px]' title={labels.join(' · ')}>{labels.join(' · ')}</p>}
      <EffectiveProxy route={route} />
    </div>)}
  </div>;
}
