import { create } from 'zustand';

type Theme = 'light' | 'dark' | 'system';

interface ThemeState {
  theme: Theme;
  resolved: 'light' | 'dark';
  setTheme: (t: Theme) => void;
  init: () => void;
}

const STORAGE_KEY = 'cc_theme';
const DARK_QUERY = '(prefers-color-scheme: dark)';

function resolveTheme(theme: Theme): 'light' | 'dark' {
  if (theme === 'system') return window.matchMedia(DARK_QUERY).matches ? 'dark' : 'light';
  return theme;
}

function savedTheme(): Theme {
  const saved = localStorage.getItem(STORAGE_KEY);
  return saved === 'light' || saved === 'dark' ? saved : 'system';
}

export const useThemeStore = create<ThemeState>((set, get) => {
  const apply = (theme: Theme) => {
    const resolved = resolveTheme(theme);
    document.documentElement.classList.toggle('dark', resolved === 'dark');
    set({ theme, resolved });
  };
  return {
    theme: 'system',
    resolved: 'light',
    setTheme: (theme) => {
      localStorage.setItem(STORAGE_KEY, theme);
      apply(theme);
    },
    // Called once at startup, so the listener lives as long as the page.
    init: () => {
      apply(savedTheme());
      window.matchMedia(DARK_QUERY).addEventListener('change', () => {
        if (get().theme === 'system') apply('system');
      });
    },
  };
});
