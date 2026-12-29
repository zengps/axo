import { useState, useEffect, useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import { BarChart3, Brain, Key, Zap, ChevronDown, ChevronRight, TrendingUp } from 'lucide-react';
import { motion, AnimatePresence } from 'framer-motion';
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { getRouteApi, Link } from '@tanstack/react-router';
import { Header } from '@/components/layout/header';
import { TimePeriodSelector, type TimePeriod } from '@/components/time-period-selector';
import { ChannelSuccessRate } from './components/channel-success-rate';
import { DailyRequestStats } from './components/daily-requests-stats';
import { RequestsByChannelChart } from './components/requests-by-channel-chart';
import { RequestsByModelChart } from './components/requests-by-model-chart';
import { RequestsByAPIKeyChart } from './components/requests-by-api-key-chart';
import { TokensByAPIKeyChart } from './components/tokens-by-api-key-chart';
import { TokensByChannelChart } from './components/tokens-by-channel-chart';
import { TokensByModelChart } from './components/tokens-by-model-chart';
import { SuccessRateCard } from './components/success-rate-card';
import { SuccessfulRequestsCard } from './components/successful-requests-card';
import { TokenStatsCard } from './components/token-stats-card';
import { TotalRequestsCard } from './components/total-requests-card';
import { FastestChannelsCard } from './components/fastest-channels-card';
import { FastestModelsCard } from './components/fastest-models-card';
import { ModelPerformanceStats } from './components/model-performance-stats';
import { ChannelPerformanceStats } from './components/channel-performance-stats';
import { DEFAULT_DASHBOARD_SCOPE } from './utils/scope';

const dashboardRoute = getRouteApi('/_authenticated/');

interface CollapsibleSectionProps {
  title: string;
  icon: React.ReactNode;
  children: React.ReactNode;
  storageKey: string;
  defaultOpen?: boolean;
}

function CollapsibleSection({ title, icon, children, storageKey, defaultOpen = false }: CollapsibleSectionProps) {
  const [isOpen, setIsOpen] = useState(() => {
    try {
      const stored = localStorage.getItem(`dashboard-section-${storageKey}`);
      return stored !== null ? stored === 'true' : defaultOpen;
    } catch {
      return defaultOpen;
    }
  });

  useEffect(() => {
    try {
      localStorage.setItem(`dashboard-section-${storageKey}`, isOpen.toString());
    } catch {
      // Silently fail - persistence is a nice-to-have, not critical
    }
  }, [isOpen, storageKey]);

  return (
    <div className='space-y-4'>
      <button
        type="button"
        onClick={() => setIsOpen(!isOpen)}
        className='flex w-full items-center justify-between rounded-lg border bg-card p-4 text-left transition-colors hover:bg-accent/50'
      >
        <div className='flex items-center gap-3'>
          <div className='flex h-8 w-8 items-center justify-center rounded-md bg-primary/10'>
            {icon}
          </div>
          <span className='text-lg font-semibold'>{title}</span>
        </div>
        <motion.div
          animate={{ rotate: isOpen ? 180 : 0 }}
          transition={{ duration: 0.2, ease: 'easeInOut' }}
        >
          <ChevronDown className='h-5 w-5 text-muted-foreground' />
        </motion.div>
      </button>
      <AnimatePresence initial={false}>
        {isOpen && (
          <motion.div
            initial={{ opacity: 0 }}
            animate={{ opacity: 1 }}
            exit={{ opacity: 0 }}
            transition={{ duration: 0.15, ease: 'easeInOut' }}
          >
            <div className='space-y-4'>{children}</div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function ScopeLabel({ scope }: { scope: TimePeriod }) {
  const { t } = useTranslation();
  return (
    <span className='bg-primary/10 text-primary dark:bg-primary/20 rounded-md px-2 py-1 text-xs'>
      {t(`dashboard.scope.${scope}`)}
    </span>
  );
}

export default function DashboardPage() {
  const { t } = useTranslation();
  const { scope = DEFAULT_DASHBOARD_SCOPE } = dashboardRoute.useSearch();
  const navigate = dashboardRoute.useNavigate();
  const setScope = (scope: TimePeriod) => void navigate({ search: { scope }, replace: true, resetScroll: false });
  const [modelTotalRequests, setModelTotalRequests] = useState(0);
  const [channelTotalRequests, setChannelTotalRequests] = useState(0);

  const modelPerformanceDescription = useMemo(() => {
    return t('dashboard.charts.performanceDescription', { count: modelTotalRequests });
  }, [t, modelTotalRequests]);

  const channelPerformanceDescription = useMemo(() => {
    return t('dashboard.charts.performanceDescription', { count: channelTotalRequests });
  }, [t, channelTotalRequests]);

  return (
    <div className='flex-1 space-y-6 p-8 pt-6'>
      <Header />

      {/* 顶部唯一切换：整个仪表盘共用同一范围 */}
      <div className='flex flex-wrap items-center justify-between gap-3'>
        <h2 className='text-lg font-semibold tracking-tight'>{t('dashboard.sections.overview')}</h2>
        <TimePeriodSelector value={scope} onChange={setScope} />
      </div>

      {/* 概览部分 - 始终展示 */}
      <section className='space-y-4'>
        <div className='grid gap-6 md:grid-cols-2 lg:grid-cols-4'>
          <TotalRequestsCard scope={scope} />
          <SuccessRateCard scope={scope} />
          <TokenStatsCard scope={scope} />
          <SuccessfulRequestsCard scope={scope} />
        </div>
        <div className='grid gap-4 md:grid-cols-2 lg:grid-cols-7'>
          <Card className='hover-card col-span-1 lg:col-span-4'>
            <CardHeader>
              <CardTitle>
                {t(scope === 'day' ? 'dashboard.charts.hourlyRequestOverview' : 'dashboard.charts.dailyRequestOverview')}
              </CardTitle>
            </CardHeader>
            <CardContent className='pl-2'>
              <DailyRequestStats scope={scope} />
            </CardContent>
          </Card>
          <Card className='hover-card col-span-1 lg:col-span-3'>
            <CardHeader>
              <CardTitle>{t('dashboard.charts.channelSuccessRate')}</CardTitle>
              <CardDescription>{t('dashboard.charts.channelSuccessRateDescription')}</CardDescription>
              <CardAction>
                <Link
                  to='/dashboard/channel-success-rates'
                  search={{ scope }}
                  className='text-sm text-primary hover:underline'
                >
                  {t('dashboard.viewAll')}
                </Link>
              </CardAction>
            </CardHeader>
            <CardContent>
              <ChannelSuccessRate scope={scope} />
            </CardContent>
          </Card>
        </div>
      </section>

      {/* 使用详情分析 - 导航卡片 */}
      <Link
        to='/analytics'
        className='flex w-full items-center justify-between rounded-lg border bg-card p-4 text-left transition-colors hover:bg-accent/50'
      >
        <div className='flex items-center gap-3'>
          <div className='flex h-8 w-8 items-center justify-center rounded-md bg-primary/10'>
            <TrendingUp className='h-4 w-4 text-primary' />
          </div>
          <div>
            <span className='text-lg font-semibold'>{t('dashboard.sections.analytics')}</span>
            <p className='text-sm text-muted-foreground'>{t('dashboard.sections.analyticsDescription')}</p>
          </div>
        </div>
        <ChevronRight className='h-5 w-5 text-muted-foreground' />
      </Link>

      {/* 渠道分析 - 可折叠 */}
      <CollapsibleSection
        title={t('dashboard.sections.channels')}
        icon={<BarChart3 className='h-4 w-4 text-primary' />}
        storageKey='channels'
      >
        <div className='grid gap-4 md:grid-cols-2'>
          <Card className='hover-card'>
            <CardHeader>
              <CardTitle>{t('dashboard.charts.requestsCostByChannel')}</CardTitle>
              <CardDescription>{t('dashboard.charts.requestsCostByChannelDescription')}</CardDescription>
              <CardAction>
                <ScopeLabel scope={scope} />
              </CardAction>
            </CardHeader>
            <CardContent>
              <RequestsByChannelChart timePeriod={scope} />
            </CardContent>
          </Card>
          <Card className='hover-card'>
            <CardHeader>
              <CardTitle>{t('dashboard.charts.tokensByChannel')}</CardTitle>
              <CardDescription>{t('dashboard.charts.tokensByChannelDescription')}</CardDescription>
              <CardAction>
                <ScopeLabel scope={scope} />
              </CardAction>
            </CardHeader>
            <CardContent>
              <TokensByChannelChart timePeriod={scope} />
            </CardContent>
          </Card>
        </div>
      </CollapsibleSection>

      {/* 模型分析 - 可折叠 */}
      <CollapsibleSection
        title={t('dashboard.sections.models')}
        icon={<Brain className='h-4 w-4 text-primary' />}
        storageKey='models'
      >
        <div className='grid gap-4 md:grid-cols-2'>
          <Card className='hover-card'>
            <CardHeader>
              <CardTitle>{t('dashboard.charts.requestsCostByModel')}</CardTitle>
              <CardDescription>{t('dashboard.charts.requestsCostByModelDescription')}</CardDescription>
              <CardAction>
                <ScopeLabel scope={scope} />
              </CardAction>
            </CardHeader>
            <CardContent>
              <RequestsByModelChart timePeriod={scope} />
            </CardContent>
          </Card>
          <Card className='hover-card'>
            <CardHeader>
              <CardTitle>{t('dashboard.charts.tokensByModel')}</CardTitle>
              <CardDescription>{t('dashboard.charts.tokensByModelDescription')}</CardDescription>
              <CardAction>
                <ScopeLabel scope={scope} />
              </CardAction>
            </CardHeader>
            <CardContent>
              <TokensByModelChart timePeriod={scope} />
            </CardContent>
          </Card>
        </div>
      </CollapsibleSection>

      {/* API密钥分析 - 可折叠 */}
      <CollapsibleSection
        title={t('dashboard.sections.apiKeys')}
        icon={<Key className='h-4 w-4 text-primary' />}
        storageKey='apiKeys'
      >
        <div className='grid gap-4 md:grid-cols-2'>
          <Card className='hover-card'>
            <CardHeader>
              <CardTitle>{t('dashboard.charts.requestsCostByAPIKey')}</CardTitle>
              <CardDescription>{t('dashboard.charts.requestsCostByAPIKeyDescription')}</CardDescription>
              <CardAction>
                <ScopeLabel scope={scope} />
              </CardAction>
            </CardHeader>
            <CardContent>
              <RequestsByAPIKeyChart timePeriod={scope} />
            </CardContent>
          </Card>
          <Card className='hover-card'>
            <CardHeader>
              <CardTitle>{t('dashboard.charts.tokensByAPIKey')}</CardTitle>
              <CardDescription>{t('dashboard.charts.tokensByAPIKeyDescription')}</CardDescription>
              <CardAction>
                <ScopeLabel scope={scope} />
              </CardAction>
            </CardHeader>
            <CardContent>
              <TokensByAPIKeyChart timePeriod={scope} />
            </CardContent>
          </Card>
        </div>
      </CollapsibleSection>

      {/* 性能分析 - 可折叠 */}
      <CollapsibleSection
        title={t('dashboard.sections.performance')}
        icon={<Zap className='h-4 w-4 text-primary' />}
        storageKey='performance'
      >
        <div className='grid gap-4 md:grid-cols-1 lg:grid-cols-7'>
          <Card className='hover-card col-span-1 lg:col-span-4'>
            <CardHeader>
              <CardTitle>{t('dashboard.charts.modelPerformance')}</CardTitle>
              <CardDescription>{modelPerformanceDescription}</CardDescription>
            </CardHeader>
            <CardContent>
              <ModelPerformanceStats scope={scope} onTotalRequestsChange={setModelTotalRequests} />
            </CardContent>
          </Card>
          <div className='col-span-1 lg:col-span-3'>
            <FastestModelsCard scope={scope} />
          </div>
        </div>
        <div className='grid gap-4 md:grid-cols-1 lg:grid-cols-7'>
          <Card className='hover-card col-span-1 lg:col-span-4'>
            <CardHeader>
              <CardTitle>{t('dashboard.charts.channelPerformance')}</CardTitle>
              <CardDescription>{channelPerformanceDescription}</CardDescription>
            </CardHeader>
            <CardContent>
              <ChannelPerformanceStats scope={scope} onTotalRequestsChange={setChannelTotalRequests} />
            </CardContent>
          </Card>
          <div className='col-span-1 lg:col-span-3'>
            <FastestChannelsCard scope={scope} />
          </div>
        </div>
      </CollapsibleSection>
    </div>
  );
}
