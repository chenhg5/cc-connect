import { useTranslation } from 'react-i18next';
import { Card, Select } from '@/components/ui';
import { useThemeStore } from '@/store/theme';

const THEMES = ['system', 'light', 'dark'] as const;

const LANGUAGES = [
  { value: 'en', label: 'English' },
  { value: 'zh', label: '简体中文' },
  { value: 'zh-TW', label: '繁體中文' },
  { value: 'ja', label: '日本語' },
  { value: 'ko', label: '한국어' },
  { value: 'es', label: 'Español' },
  { value: 'ru', label: 'Русский' },
];

/** How the web UI looks in this browser. Takes effect at once and isn't sent to the server. */
export default function Appearance() {
  const { t, i18n } = useTranslation();
  const { theme, setTheme } = useThemeStore();

  const changeLanguage = (code: string) => {
    i18n.changeLanguage(code);
    localStorage.setItem('cc_lang', code);
  };

  return (
    <Card>
      <h2 className="mb-4 text-sm font-semibold">{t('settings.appearance')}</h2>
      <div className="max-w-lg space-y-4">
        <Select
          label={t('settings.theme')}
          value={theme}
          onChange={(value) => setTheme(value as typeof theme)}
          options={THEMES.map((value) => ({ value, label: t(`settings.themes.${value}`) }))}
        />
        <Select
          label={t('settings.interfaceLanguage')}
          value={i18n.resolvedLanguage || 'en'}
          onChange={changeLanguage}
          options={LANGUAGES}
        />
      </div>
    </Card>
  );
}
