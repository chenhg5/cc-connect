/** The languages of this web UI, each by its own name. The server knows all of them except Russian. */
export const LANGUAGES = [
  { value: 'en', label: 'English' },
  { value: 'zh', label: '简体中文' },
  { value: 'zh-TW', label: '繁體中文' },
  { value: 'ja', label: '日本語' },
  { value: 'ko', label: '한국어' },
  { value: 'es', label: 'Español' },
  { value: 'ru', label: 'Русский' },
];
export const SERVER_LANGUAGES = LANGUAGES.filter(({ value }) => value !== 'ru');
