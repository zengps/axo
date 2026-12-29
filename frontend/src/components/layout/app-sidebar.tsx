import { useTranslation } from 'react-i18next';
import { Sidebar, SidebarContent, SidebarFooter, SidebarRail, useSidebar } from '@/components/ui/sidebar';
import { NavGroup } from '@/components/layout/nav-group';
import { NavUser } from '@/components/layout/nav-user';
import { SidebarDisplayControl } from './sidebar-display-control';
import { MobileHeaderControls } from './mobile-header-controls';
import { SidebarData } from './types';

type IProps = React.ComponentProps<typeof Sidebar> & {
  sidebarData: SidebarData;
};

export function AppSidebar({ sidebarData, ...props }: IProps) {
  const { isMobile } = useSidebar();
  const { t } = useTranslation();
  const admin = sidebarData.navGroups.find((group) => group.id === 'admin');

  return (
    <Sidebar collapsible='icon' variant='floating' {...props}>
      <SidebarContent>
        <NavGroup title={admin?.title ?? t('sidebar.groups.admin')} items={admin?.items ?? []} headerAction={<SidebarDisplayControl />} />
        {sidebarData.navGroups.filter((group) => group.id !== 'admin').map((group) => (
          <NavGroup key={group.id ?? group.title} {...group} />
        ))}
      </SidebarContent>
      <SidebarFooter>
        {isMobile && <MobileHeaderControls />}
        <NavUser user={sidebarData.user} />
      </SidebarFooter>
      <SidebarRail />
    </Sidebar>
  );
}
