'use client';

import { useMemo, useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Boxes, ChevronDown, Loader2, RefreshCw, Save, Search } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { useSystemStatus } from '@/features/auth/data/initialization';
import { CHANNEL_CONFIGS } from '@/features/channels/data/config_channels';
import { MODEL_PRICES_ENDPOINT, useReferencePriceCatalog, type ModelPricesSnapshot, type ModelReferencePrice } from '../data/reference-prices';
import { apiRequest } from '@/lib/api-client';

type ModelPricesUpdate = { kind: 'interval'; interval_hours: number } | { kind: 'refresh' };

const PRICE_COLUMNS = 'md:grid-cols-[minmax(0,2fr)_repeat(4,minmax(0,1fr))]';
// Catalog IDs name developers, not transport variants such as Codex.
const PROVIDER_BRANDS: Record<string, { name: string; channel: keyof typeof CHANNEL_CONFIGS }> = {
  openai: { name: 'OpenAI', channel: 'openai' },
  anthropic: { name: 'Anthropic', channel: 'anthropic' },
  google: { name: 'Google', channel: 'gemini' },
  alibaba: { name: 'Alibaba Cloud', channel: 'bailian' },
  deepseek: { name: 'DeepSeek', channel: 'deepseek' },
  minimax: { name: 'MiniMax', channel: 'minimax' },
  moonshotai: { name: 'Moonshot AI', channel: 'moonshot' },
  xiaomi: { name: 'Xiaomi', channel: 'xiaomi' },
  xai: { name: 'xAI', channel: 'xai' },
  zhipuai: { name: 'Zhipu AI', channel: 'zhipu' },
  v0: { name: 'v0', channel: 'vercel' },
};
const EMPTY_PRICES: ModelReferencePrice[] = [];

const PRICE_FIELDS = [
  ['input', 'Input', '输入'],
  ['output', 'Output', '输出'],
  ['cache_read', 'Cache read', '缓存读取'],
  ['cache_write', 'Cache write', '缓存写入'],
] as const;

export function ModelPricesSettings() {
  const { t, i18n } = useTranslation();
  const { isOwner, queryKey, catalog, writing } = useReferencePriceCatalog();
  const paused = useSystemStatus().data?.capabilities?.priceRefreshPaused === true;
  const queryClient = useQueryClient();
  // Keep this isolated feature's copy local, as in the other axo features.
  const chinese = i18n.language.startsWith('zh');
  const text = (english: string, chineseText: string) => chinese ? chineseText : english;
  const locale = chinese ? 'zh-CN' : 'en-US';
  const [intervalDraft, setIntervalDraft] = useState<string | null>(null);
  const [search, setSearch] = useState('');
  const actionLock = useRef(false);

  const update = useMutation({
    mutationKey: queryKey,
    retry: false,
    mutationFn: (operation: ModelPricesUpdate) => {
      if (!isOwner) {
        throw new Error(text('Only the system owner can manage model pricing.', '仅系统所有者可管理模型价格。'));
      }
      return apiRequest<ModelPricesSnapshot>(
        operation.kind === 'refresh' ? `${MODEL_PRICES_ENDPOINT}/refresh` : MODEL_PRICES_ENDPOINT,
        {
          method: operation.kind === 'refresh' ? 'POST' : 'PUT',
          requireAuth: true,
          ...(operation.kind === 'interval' ? { body: { interval_hours: operation.interval_hours } } : {}),
        }
      );
    },
    // A read started before the write must not overwrite its successful snapshot.
    onMutate: () => queryClient.cancelQueries({ queryKey }),
    onSuccess: (snapshot, operation) => {
      queryClient.setQueryData(queryKey, snapshot);
      if (operation.kind === 'interval') setIntervalDraft(null);
    },
    onSettled: () => { actionLock.current = false; },
  });
  const busy = writing || update.isPending || catalog.isFetching;
  const intervalValue = intervalDraft ?? (catalog.data ? String(catalog.data.interval_hours) : '');
  const intervalHours = Number(intervalValue);
  const validInterval = intervalValue.trim() !== '' && Number.isInteger(intervalHours) && intervalHours >= 0 && intervalHours <= 168;
  const invalidDraft = intervalDraft !== null && !validInterval;
  const canSave = Boolean(catalog.data) && validInterval && intervalHours !== catalog.data?.interval_hours && !busy;
  const prices = catalog.data?.prices ?? EMPTY_PRICES;
  const needle = search.trim().toLowerCase();
  // Search locally and keep each provider together, including on narrow screens.
  const groups = useMemo(() => {
    const byProvider = new Map<string, ModelReferencePrice[]>();
    for (const price of prices) {
      const members = byProvider.get(price.provider);
      if (members) members.push(price);
      else byProvider.set(price.provider, [price]);
    }
    return Array.from(byProvider, ([provider, models]) => {
      const brand = Object.hasOwn(PROVIDER_BRANDS, provider) ? PROVIDER_BRANDS[provider] : undefined;
      const name = brand?.name ?? provider;
      const providerMatches = provider.toLowerCase().includes(needle) || name.toLowerCase().includes(needle);
      const matches = providerMatches ? models : models.filter((price) => price.model.toLowerCase().includes(needle));
      return { provider, name, style: brand ? CHANNEL_CONFIGS[brand.channel] : undefined, matches, total: models.length };
    }).filter((group) => group.matches.length > 0).sort((a, b) => a.name.localeCompare(b.name, locale));
  }, [prices, needle, locale]);
  const matchCount = groups.reduce((count, group) => count + group.matches.length, 0);
  const snapshot = catalog.data;
  const failure = update.error ?? catalog.error;
  const failureTitle = update.error
    ? update.variables?.kind === 'refresh'
      ? text('Reference catalog update failed', '参考价格目录更新失败')
      : text('Refresh interval could not be saved', '刷新间隔保存失败')
    : text('Model pricing could not be loaded', '模型价格加载失败');
  const formatPrice = (price: number | undefined) => price == null ? '—' : t('currencies.format', {
    val: price,
    currency: 'USD',
    locale,
    minimumFractionDigits: 2,
    maximumFractionDigits: 10,
  });

  const saveInterval = () => {
    if (!isOwner || !canSave || actionLock.current) return;
    actionLock.current = true;
    update.mutate({ kind: 'interval', interval_hours: intervalHours });
  };
  const refreshCatalog = () => {
    if (!isOwner || busy || actionLock.current) return;
    actionLock.current = true;
    update.mutate({ kind: 'refresh' });
  };

  if (!isOwner) return null;

  return (
    <Card id='model-prices-settings' aria-busy={busy}>
      <CardHeader>
        <CardTitle>{text('Model pricing', '模型价格')}</CardTitle>
        <CardDescription>{text('Manage the reference catalog used to estimate costs when channel prices are not configured.', '管理渠道未配置价格时用于成本估算的参考价格目录。')}</CardDescription>
      </CardHeader>
      <CardContent className='space-y-6'>
        <div className='bg-muted/30 space-y-2 rounded-lg border p-4 text-sm'>
          <p className='font-medium'>{text('Reference estimates, not invoices', '参考估算，非实际账单')}</p>
          <ul className='list-disc space-y-1 pl-5 text-muted-foreground'>
            <li>{text('Existing channel prices always take priority over reference prices.', '已有渠道价格始终优先于参考价格。')}</li>
            <li>{text('Reference matching uses the exact upstream model ID after channel mapping, not the client alias.', '参考价格按渠道映射后的上游模型 ID 精确匹配，不按客户端别名匹配。')}</li>
            <li>{text('Changes apply only to new requests. Existing request costs and historical usage are not recalculated.', '变更仅用于新请求；已有请求成本及历史用量不会重新计算。')}</li>
          </ul>
        </div>

        {failure && (
          <Alert variant='destructive' id='model-prices-error'>
            <AlertTitle>{failureTitle}</AlertTitle>
            <AlertDescription className='break-words'>
              <p>{failure instanceof Error ? failure.message : String(failure)}</p>
              {catalog.data && <p>{text('The previous snapshot remains displayed below.', '下方继续显示此前成功加载的快照。')}</p>}
              {!update.error && <Button type='button' variant='outline' size='sm' disabled={busy} onClick={() => { void catalog.refetch(); }}>{text('Reload settings', '重新加载设置')}</Button>}
            </AlertDescription>
          </Alert>
        )}

        {catalog.isLoading && <p role='status' className='flex items-center gap-2 text-sm text-muted-foreground'><Loader2 className='h-4 w-4 animate-spin' aria-hidden='true' />{text('Loading model pricing…', '正在加载模型价格…')}</p>}

        {catalog.data && (
          <dl className='grid gap-4 text-sm sm:grid-cols-3'>
            <div className='min-w-0 space-y-1'>
              <dt className='text-muted-foreground'>{text('Pricing source', '聚合价格来源')}</dt>
              <dd id='model-prices-source'>
                <a href='https://models.dev/api.json' target='_blank' rel='noopener noreferrer' className='text-primary underline underline-offset-4'>Models.dev</a>
              </dd>
            </div>
            <div className='space-y-1'>
              <dt className='text-muted-foreground'>{text('Reference model count', '参考模型数量')}</dt>
              <dd id='model-prices-count' className='font-medium tabular-nums'>{prices.length.toLocaleString(locale)}</dd>
            </div>
            <div className='space-y-1'>
              <dt className='text-muted-foreground'>{text('Last successful refresh', '最近成功刷新')}</dt>
              <dd id='model-prices-updated-at'>
                {catalog.data.updated_at
                  ? <time dateTime={catalog.data.updated_at}>{new Date(catalog.data.updated_at).toLocaleString(locale)}</time>
                  : text('Never refreshed', '尚未刷新')}
              </dd>
            </div>
          </dl>
        )}

        <form className='space-y-3' onSubmit={(event) => { event.preventDefault(); saveInterval(); }}>
          <div className='space-y-2'>
            <Label htmlFor='model-prices-interval-hours'>{text('Automatic refresh interval (hours)', '自动刷新间隔（小时）')}</Label>
            <Input
              id='model-prices-interval-hours'
              type='number'
              inputMode='numeric'
              min={0}
              max={168}
              step={1}
              value={intervalValue}
              disabled={!catalog.data || busy}
              aria-invalid={invalidDraft}
              aria-describedby={invalidDraft ? 'model-prices-interval-help model-prices-interval-error' : 'model-prices-interval-help'}
              onChange={(event) => setIntervalDraft(event.target.value)}
              className='max-w-xs'
            />
            <p id='model-prices-interval-help' className='text-sm text-muted-foreground'>{text('0 disables automatic updates. Use a whole number from 1 to 168 to refresh on a schedule. Manual updates remain available when disabled.', '0 表示禁用自动更新；填写 1 至 168 的整数可按小时定时刷新。禁用后仍可手动更新。')}</p>
            {invalidDraft && <p id='model-prices-interval-error' role='alert' className='text-sm text-destructive'>{text('Enter 0 or a whole number from 1 to 168.', '请输入 0 或 1 至 168 的整数。')}</p>}
          </div>
          {paused && <p className='text-sm text-muted-foreground'>{text('Automatic price refresh is paused on this instance. Update now is still available.', '本实例的自动刷新已暂停，仍可点「立即更新」。')}</p>}
          <div className='flex flex-wrap gap-2'>
            <Button id='model-prices-save' type='submit' disabled={!canSave}>
              {update.isPending && update.variables?.kind === 'interval' ? <Loader2 className='mr-2 h-4 w-4 animate-spin' aria-hidden='true' /> : <Save className='mr-2 h-4 w-4' aria-hidden='true' />}
              {text('Save interval', '保存间隔')}
            </Button>
            <Button id='model-prices-refresh' type='button' variant='outline' disabled={busy} onClick={refreshCatalog}>
              {update.isPending && update.variables?.kind === 'refresh' ? <Loader2 className='mr-2 h-4 w-4 animate-spin' aria-hidden='true' /> : <RefreshCw className='mr-2 h-4 w-4' aria-hidden='true' />}
              {text('Update now', '立即更新')}
            </Button>
          </div>
          <p className='text-sm text-muted-foreground'>{text('Update now replaces only the reference catalog. It does not modify channel prices or rebuild historical costs.', '立即更新只替换参考价格目录，不修改渠道价格，也不重建历史成本。')}</p>
          {(writing || update.isPending) && <p role='status' className='text-sm text-muted-foreground'>{update.isPending
            ? update.variables?.kind === 'refresh' ? text('Updating the reference catalog…', '正在更新参考价格目录…') : text('Saving refresh interval…', '正在保存刷新间隔…')
            : text('A model pricing update is in progress…', '模型价格更新正在进行…')}</p>}
          {update.isSuccess && !writing && <p role='status' className='text-sm text-muted-foreground'>{update.variables?.kind === 'refresh'
            ? text('Reference catalog updated.', '参考价格目录已更新。')
            : text('Refresh interval saved.', '刷新间隔已保存。')}</p>}
        </form>

        {catalog.data && (
          <section className='min-w-0 space-y-4 border-t pt-6' aria-labelledby='reference-price-heading'>
            <div className='flex flex-wrap items-start justify-between gap-3'>
              <div className='space-y-1'>
                <h3 id='reference-price-heading' className='text-base font-semibold'>{text('Reference price catalog', '参考价格目录')}</h3>
                <p className='text-muted-foreground text-sm'>{text('Prices in USD per million tokens. — means the source did not list a rate.', '美元／百万 token。— 表示来源未提供该项价格。')}</p>
              </div>
              <Badge variant='secondary' role='status' className='tabular-nums'>
                {text(`${groups.length} providers · ${matchCount} models`, `${groups.length} 家服务商 · ${matchCount} 个模型`)}
              </Badge>
            </div>
            {Boolean(snapshot?.issues?.length) && (
              <details className='rounded-lg border px-3 py-2 text-sm'>
                <summary className='cursor-pointer'>{text('Quotes needing review', '待核对的价格')} · {snapshot?.issues?.length}</summary>
                <ul className='mt-2 space-y-1 text-muted-foreground'>
                  {snapshot?.issues?.map((issue) => <li key={`${issue.provider}:${issue.model}`} className='break-words'>
                    {issue.model} · {issue.retained ? text('Previous rate kept', '沿用旧价') : text('Excluded', '已排除')} · {issue.reason}
                  </li>)}
                </ul>
              </details>
            )}
            <div className='relative max-w-md'>
              <Search className='text-muted-foreground pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2' aria-hidden='true' />
              <Input id='model-prices-search' type='search' value={search} aria-label={text('Search models or providers', '搜索模型或服务商')} placeholder={text('Search model ID or provider', '搜索模型 ID 或服务商')} className='pl-9' onChange={(event) => setSearch(event.target.value)} />
            </div>
            {groups.length === 0 ? (
              <p className='text-muted-foreground rounded-lg border border-dashed px-4 py-8 text-center text-sm'>
                {prices.length === 0 ? text('No reference prices yet. Use Update now to fetch the catalog.', '暂无参考价格，请点击立即更新获取价格目录。') : text('No matching models or providers.', '没有匹配的模型或服务商。')}
              </p>
            ) : (
              <div className='space-y-2'>
                {groups.map(({ provider, name, style, matches, total }) => {
                  const Icon = style?.icon ?? Boxes;
                  return (
                    <details key={`${provider}:${needle}`} open={Boolean(needle)} data-price-provider={provider} className='group/price overflow-hidden rounded-lg border'>
                      <summary className='bg-muted/30 hover:bg-muted/60 focus-visible:ring-ring flex cursor-pointer list-none items-center gap-3 px-3 py-3 focus-visible:ring-2 focus-visible:outline-none focus-visible:ring-inset sm:px-4 [&::-webkit-details-marker]:hidden'>
                        <Badge variant='outline' className={style?.color}>
                          <Icon size={16} className='shrink-0' aria-hidden='true' />
                          {name}
                        </Badge>
                        <span className='text-muted-foreground text-xs tabular-nums'>{text(`${matches.length} of ${total} models`, `${matches.length}${matches.length === total ? '' : ` / ${total}`} 个模型`)}</span>
                        <ChevronDown aria-hidden='true' className='text-muted-foreground ml-auto size-4 shrink-0 transition-transform group-open/price:rotate-180 motion-reduce:transition-none' />
                      </summary>
                      <div aria-hidden='true' className={`text-muted-foreground bg-muted/15 hidden gap-3 border-t px-4 py-2 text-xs font-medium md:grid ${PRICE_COLUMNS}`}>
                        <span>{text('Upstream model ID', '上游模型 ID')}</span>
                        {PRICE_FIELDS.map(([key, en, zh]) => <span key={key} className='text-right'>{text(en, zh)}</span>)}
                      </div>
                      <ul className='divide-y border-t' aria-label={text(`${name} model prices`, `${name} 模型价格`)}>
                        {matches.map((price) => (
                          <li key={price.model} data-price-model={price.model} className='hover:bg-muted/20 space-y-2 px-3 py-3 text-sm sm:px-4 md:py-2.5'>
                            {[price, ...(price.tiers ?? [])].map((row) => (
                              <div key={'tier' in row ? row.tier.size : 'base'} className={`grid items-center gap-2 md:gap-3 ${PRICE_COLUMNS}`}>
                                {'tier' in row ? (
                                  <span className='text-xs text-muted-foreground'>{text('Input > ', '输入 > ')}{row.tier.size.toLocaleString(locale)} token</span>
                                ) : (
                                  <span className='min-w-0 font-mono font-medium [overflow-wrap:anywhere]'>{price.model}</span>
                                )}
                                <dl className='grid grid-cols-2 gap-3 md:col-span-4 md:grid-cols-4 md:text-right'>
                                  {PRICE_FIELDS.map(([key, en, zh]) => (
                                    <div key={key} className='min-w-0'>
                                      <dt className='text-muted-foreground text-xs md:sr-only'>{text(en, zh)}</dt>
                                      <dd className='tabular-nums [overflow-wrap:anywhere]'>{formatPrice(row[key])}</dd>
                                    </div>
                                  ))}
                                </dl>
                              </div>
                            ))}
                          </li>
                        ))}
                      </ul>
                    </details>
                  );
                })}
              </div>
            )}
          </section>
        )}
      </CardContent>
    </Card>
  );
}
