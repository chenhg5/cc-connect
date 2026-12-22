import { useTranslation } from 'react-i18next';
import { Fields, Section, Select } from '@/components/ui';
import { LANGUAGES } from '@/lib/languages';
import { useThemeStore } from '@/store/theme';

const THEMES = ['system', 'light', 'dark'] as const;

/** The two choices about how the web UI looks in this browser. They take effect at once and aren't sent to the server. */
export function useAppearance() {
  const { t, i18n } = useTranslation();
  const { theme, setTheme } = useThemeStore();
  return {
    theme: {
      value: theme,
      onChange: (value: string) => setTheme(value as typeof theme),
      options: THEMES.map((value) => ({ value, label: t(`settings.themes.${value}`) })),
    },
    language: {
      value: i18n.resolvedLanguage || 'en',
      onChange: (code: string) => {
        i18n.changeLanguage(code);
        localStorage.setItem('cc_lang', code);
      },
      options: LANGUAGES,
    },
  };
}

export default function Appearance() {
  const { t } = useTranslation();
  const { theme, language } = useAppearance();
  return (
    <Section title={t('settings.appearance')}>
      <Fields>
        <Select label={t('settings.theme')} {...theme} />
        <Select label={t('settings.interfaceLanguage')} {...language} />
      </Fields>
    </Section>
  );
}
