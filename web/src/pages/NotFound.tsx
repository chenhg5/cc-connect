import { useTranslation } from 'react-i18next';
import { Link } from 'react-router-dom';
import Page from '@/components/Layout/Page';
import { EmptyState } from '@/components/ui';
import { buttonClass } from '@/components/ui/Button';

export default function NotFound() {
  const { t } = useTranslation();
  return (
    <Page title={t('notFound.title')}>
      <EmptyState title={t('notFound.hint')} action={<Link to="/" className={buttonClass('secondary', 'sm')}>{t('notFound.home')}</Link>} />
    </Page>
  );
}
