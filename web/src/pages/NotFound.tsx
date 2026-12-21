import { useTranslation } from 'react-i18next';
import { Link } from 'react-router-dom';
import Page from '@/components/Layout/Page';

export default function NotFound() {
  const { t } = useTranslation();
  return (
    <Page title={t('notFound.title')} className="flex flex-col items-center text-center text-sm">
      <p className="mt-10 text-gray-600 dark:text-gray-400">{t('notFound.hint')}</p>
      <Link to="/" className="mt-4 font-medium text-accent hover:underline">{t('notFound.home')}</Link>
    </Page>
  );
}
