import {
  IconLayoutDashboard,
  IconSettings,
  IconRobot,
  IconMessages,
  IconShield,
  IconWorldShare,
  IconKey,
  IconActivity,
  IconRadar2,
  IconDatabase,
  IconAB2,
  IconBaselineDensityMedium,
  IconAi,
  IconFlask,
  IconTrophy,
  IconHeartbeat,
  IconRoute,
  IconNetwork,
  IconChartBar,
  IconNote,
} from '@tabler/icons-react';
import { useTranslation } from 'react-i18next';
import { useAuthStore } from '@/stores/authStore';
import { useRoutePermissions } from '@/hooks/useRoutePermissions';
import { isBenchEnabled } from '@/config/bench';
import { formatUserName, isCJKName } from '@/lib/utils';
import { useMe } from '@/features/auth/data/auth';
import { useMonitorEnabled } from '@/features/auth/data/initialization';
import { filterSidebarGroups, useSidebarPreferences } from '@/stores/sidebarPreferences';
import { type SidebarData, type NavGroup, type NavLink } from './components/layout/types';

export function useAvailableSidebarData(): SidebarData & { userId: string | undefined } {
  const { t } = useTranslation();
  const { accessToken, user: authUser } = useAuthStore((state) => state.auth);
  const { data: meData } = useMe();
  const { filterNavGroups } = useRoutePermissions();
  const monitorEnabled = useMonitorEnabled();
  const localBenchEnabled = isBenchEnabled();

  // /me may arrive before the auth store is populated on session restore.
  const user = accessToken ? (meData ?? authUser) : null;

  // Generate user initials for avatar
  const getInitials = (firstName?: string, lastName?: string, email?: string) => {
    if (firstName && lastName) {
      const [first, second] = isCJKName(firstName, lastName) ? [lastName, firstName] : [firstName, lastName];
      return `${first.charAt(0)}${second.charAt(0)}`.toUpperCase();
    }
    if (firstName) {
      return firstName.slice(0, 2).toUpperCase();
    }
    if (email) {
      return email.split('@')[0].slice(0, 2).toUpperCase();
    }
    return 'U';
  };

  // Generate user display name
  const getDisplayName = (firstName?: string, lastName?: string, email?: string) => {
    if (firstName && lastName) {
      return formatUserName(firstName, lastName);
    }
    if (firstName) {
      return firstName;
    }
    if (email) {
      const username = email.split('@')[0];
      return username.charAt(0).toUpperCase() + username.slice(1);
    }
    return 'User';
  };

  // 原始导航组配置
  const rawNavGroups: NavGroup[] = [
    {
      id: 'admin',
      title: t('sidebar.groups.admin'),
      items: [
        {
          title: t('sidebar.items.dashboard'),
          url: '/',
          icon: IconLayoutDashboard,
        } as NavLink,
        {
          title: t('sidebar.items.channels'),
          url: '/channels',
          icon: IconAi,
        } as NavLink,
        ...(localBenchEnabled
          ? [
              { title: t('sidebar.items.bench'), url: '/bench', icon: IconFlask } as NavLink,
              { title: t('sidebar.items.benchWorks'), url: '/bench-works', icon: IconTrophy } as NavLink,
              { title: t('sidebar.items.keepalive'), url: '/keepalive', icon: IconHeartbeat } as NavLink,
            ]
          : []),
        {
          title: t('sidebar.items.models'),
          url: '/models',
          icon: IconRobot,
        } as NavLink,
        {
          title: t('sidebar.items.promptProtectionRules'),
          url: '/prompt-protection-rules',
          icon: IconShield,
        } as NavLink,
        {
          title: t('sidebar.items.dataStorages'),
          url: '/data-storages',
          icon: IconDatabase,
        } as NavLink,
        {
          title: t('sidebar.items.groups'),
          url: '/groups',
          icon: IconRoute,
        } as NavLink,
        {
          title: t('sidebar.items.egress'),
          url: '/egress',
          icon: IconWorldShare,
        } as NavLink,
        {
          title: t('sidebar.items.proxyPresets'),
          url: '/proxy-presets',
          icon: IconNetwork,
        } as NavLink,
        ...(monitorEnabled ? [{ title: t('sidebar.items.monitor'), url: '/monitor', icon: IconRadar2 } as NavLink] : []),
        {
          title: t('sidebar.items.system'),
          url: '/system',
          icon: IconSettings,
        } as NavLink,
      ],
    },
    {
      id: 'project',
      title: t('sidebar.groups.project'),
      items: [
        {
          title: t('sidebar.items.apiKeys'),
          url: '/project/api-keys',
          icon: IconKey,
        } as NavLink,
        {
          title: t('sidebar.items.prompts'),
          url: '/project/prompts',
          icon: IconNote,
        } as NavLink,
        {
          title: t('sidebar.items.requests'),
          url: '/project/requests',
          icon: IconActivity,
        } as NavLink,
        {
          title: t('sidebar.items.usageStats'),
          url: '/project/usage-stats',
          icon: IconChartBar,
        } as NavLink,
        {
          title: t('sidebar.items.traces'),
          url: '/project/traces',
          icon: IconAB2,
        } as NavLink,
        {
          title: t('sidebar.items.threads'),
          url: '/project/threads',
          icon: IconBaselineDensityMedium,
        } as NavLink,
        {
          title: t('sidebar.items.playground'),
          url: '/project/playground',
          icon: IconMessages,
        } as NavLink,
      ],
    },
  ];

  // Apply permission and capability filtering here; saved display preferences are applied only by useSidebarData.
  const filteredNavGroups = filterNavGroups(rawNavGroups);

  return {
    userId: user?.id,
    user: {
      name: getDisplayName(user?.firstName, user?.lastName, user?.email),
      email: user?.email || 'user@example.com',
      avatar: user?.avatar || getInitials(user?.firstName, user?.lastName, user?.email),
    },
    navGroups: filteredNavGroups,
  };
}

export function useSidebarData(): SidebarData {
  const { userId, user, navGroups } = useAvailableSidebarData();
  const { hiddenRoutes } = useSidebarPreferences(userId);
  return { user, navGroups: filterSidebarGroups(navGroups, hiddenRoutes) };
}
