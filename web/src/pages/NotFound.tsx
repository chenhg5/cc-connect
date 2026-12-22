import { useTranslation } from 'react-i18next';
import { Link } from 'react-router-dom';

export default function NotFound() {
  const { t } = useTranslation();
  return (
    <div className="flex flex-col items-center py-16 text-center text-sm">
      <h2 className="text-lg font-semibold text-gray-900 dark:text-white">{t('notFound.title')}</h2>
      <p className="mt-1 text-gray-600 dark:text-gray-400">{t('notFound.hint')}</p>
      <Link to="/" className="mt-4 font-medium text-accent hover:underline">{t('notFound.home')}</Link>
    </div>
  );
}
