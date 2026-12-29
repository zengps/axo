import { useTranslation } from 'react-i18next';
import AuthLayout from '../auth-layout';
import AuthCard from '../components/auth-card';
import AnimatedLineBackground from './components/animated-line-background';
import { UserAuthForm } from './components/user-auth-form';
import './login-styles.css';

export default function SignIn() {
  const { t } = useTranslation();

  return (
    <AuthLayout>
      <div data-testid='sign-in-animation-layer'>
        <AnimatedLineBackground key='optimized-layout' />
      </div>
      <AuthCard
        title={t('auth.signIn.title')}
        description={t('auth.signIn.subtitle')}
      >
        <UserAuthForm />
      </AuthCard>
    </AuthLayout>
  );
}
