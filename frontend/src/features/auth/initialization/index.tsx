import { useTranslation } from 'react-i18next';
import AuthLayout from '../auth-layout';
import AuthCard from '../components/auth-card';
import AnimatedLineBackground from '../sign-in/components/animated-line-background';
import { InitializationForm } from './components/initialization-form';

export default function Initialization() {
  const { t } = useTranslation();

  return (
    <AuthLayout>
      <AnimatedLineBackground key='optimized-layout' />
      <AuthCard title={t('initialization.title')} description={t('initialization.description')} maxWidthClassName='max-w-2xl'>
        <InitializationForm />
      </AuthCard>
    </AuthLayout>
  );
}
