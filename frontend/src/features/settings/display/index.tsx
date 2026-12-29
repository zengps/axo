import { useTranslation } from 'react-i18next';
import ContentSection from '../components/content-section';
import { DisplayForm } from './display-form';

export default function SettingsDisplay() {
  const { t } = useTranslation();

  return (
    <ContentSection title={t('sidebarDisplay.title')} desc={t('sidebarDisplay.description')}>
      <DisplayForm />
    </ContentSection>
  );
}
