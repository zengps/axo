import { useTranslation } from 'react-i18next';
import 'flag-icons/css/flag-icons.min.css';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { cn } from '@/lib/utils';
import { formatRegion, type RowHealthDisplay } from '../data/proxy-health';
import { useProxyGeoLocation } from '../data/proxy-geo';

export function ProxyLatency({ display }: { display: RowHealthDisplay }) {
  const { t } = useTranslation();
  if (display.state !== 'available' || display.latencyMs === null) return null;
  const tone = display.latencyMs < 300 ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-400'
    : display.latencyMs < 1000 ? 'border-amber-500/30 bg-amber-500/10 text-amber-700 dark:text-amber-400'
      : 'border-destructive/30 bg-destructive/10 text-destructive';
  return <span data-testid='proxy-health-latency' title={t('system.proxy.health.latencyHint')}
    className={cn('rounded-full border px-1.5 py-0.5 text-[10px] font-medium tabular-nums', tone)}>
    {t('system.proxy.health.latency', { ms: Math.round(display.latencyMs) })}
  </span>;
}

export function ProxyLocation({ display, showStatus = false }: {
  display: RowHealthDisplay;
  showStatus?: boolean;
}) {
  const { t, i18n } = useTranslation();
  const location = useProxyGeoLocation(display);
  // Even if a failed response retains old metadata, it is never a current location.
  if (display.state !== 'available') return <span data-testid='proxy-health-ip' className='text-muted-foreground text-xs'>
    {showStatus ? t(`system.proxy.health.status.${display.state}`) : '—'}
  </span>;
  const countryCode = location?.country_code || display.regionCode;
  const country = formatRegion(countryCode, i18n.language) || location?.country;
  const place = [country, location?.city].filter(Boolean).join(' · ');
  const flag = countryCode && /^[A-Z]{2}$/.test(countryCode) && countryCode !== 'XX' ? countryCode.toLowerCase() : null;
  const details = [
    ['country', country], ['region', location?.region], ['city', location?.city], ['isp', location?.isp],
    ['timezone', location?.timezone],
    ['accuracy', location?.accuracy_radius === undefined ? undefined : t('system.proxy.location.radius', { km: location.accuracy_radius })],
    ['coordinates', location?.latitude === undefined || location.longitude === undefined ? undefined : `${location.latitude}, ${location.longitude}`],
    ['source', location?.source],
  ].filter((entry): entry is [string, string] => typeof entry[1] === 'string' && entry[1].length > 0);
  const content = <div data-testid='proxy-location' className='space-y-0.5 text-left text-xs'>
    <span data-testid='proxy-health-region' className='flex items-center gap-1.5'>
      {flag && <span aria-hidden='true' className={cn('fi shrink-0 rounded-sm', `fi-${flag}`)} />}
      <span>{place || t('system.proxy.location.unknown')}</span>
    </span>
    {display.ip ? <a data-testid='proxy-health-ip' className='text-muted-foreground hover:text-primary block w-fit font-mono underline decoration-dotted underline-offset-2'
      href={`https://www.iplocation.net/ip-lookup?query=${encodeURIComponent(display.ip)}`} target='_blank' rel='noopener noreferrer'
      aria-label={t('system.proxy.location.lookup', { ip: display.ip })}>{display.ip}</a>
      : <span data-testid='proxy-health-ip' className='text-muted-foreground'>—</span>}
  </div>;
  if (!details.length) return content;
  return <Tooltip>
    <TooltipTrigger asChild><div tabIndex={0} className='w-fit'>{content}</div></TooltipTrigger>
    <TooltipContent><dl className='grid grid-cols-[auto_1fr] gap-x-3 gap-y-1'>
      {details.map(([key, value]) => <div key={key} className='contents'><dt className='text-muted-foreground'>{t(`system.proxy.location.${key}`)}</dt><dd>{value}</dd></div>)}
    </dl></TooltipContent>
  </Tooltip>;
}
