import type { Config } from 'tailwindcss'

const token = (name: string) => `rgb(var(--${name}) / <alpha-value>)`

// Every ramp below is muted on purpose: nothing in the UI is highly saturated.
// 400 and 500 are used as text in both themes, so those steps follow the theme.
const slate = {
  50: '#f2f4f6', 100: '#e7eaee', 200: '#d3d9e0', 300: '#b3bfce', 400: token('tint'), 500: token('tint'),
  600: '#465264', 700: '#3a4554', 800: '#2d3642', 900: '#262d37', 950: '#1c2129',
}
const red = {
  50: '#f8f2f1', 100: '#f1e5e3', 200: '#e3ccc8', 300: '#cfa19a', 400: token('bad'), 500: token('bad'),
  600: '#9c443c', 700: '#863a33', 800: '#6b2f29', 900: '#4a2420', 950: '#2f1815',
}
const amber = {
  50: '#f7f4ec', 100: '#efe8d8', 200: '#dfd2b5', 300: '#cfb58a', 400: token('warn'), 500: token('warn'),
  600: '#7a5c28', 700: '#694f22', 800: '#533f1c', 900: '#3d3018', 950: '#282011',
}

export default {
  content: ['./index.html', './src/**/*.{js,ts,jsx,tsx}'],
  darkMode: 'class',
  theme: {
    // The whole type scale. Add no other sizes.
    fontSize: {
      xs: ['12px', '16px'],
      ui: ['13px', '20px'],
      sm: ['14px', '20px'],
      base: ['16px', '24px'],
      lg: ['16px', '24px'],
      xl: ['22px', '28px'],
      '2xl': ['22px', '28px'],
    },
    // The whole palette. It replaces Tailwind's own, so a colour that isn't listed here makes no CSS.
    colors: {
      transparent: 'transparent',
      current: 'currentColor',
      white: '#ffffff',
      black: '#000000',
      canvas: token('canvas'),
      card: token('card'),
      side: token('side'),
      group: token('group'),
      control: { DEFAULT: token('control'), line: token('control-line') },
      menu: token('menu'),
      line: token('line'),
      ink: { DEFAULT: token('ink'), 2: token('ink-2'), 3: token('ink-3') },
      accent: {
        DEFAULT: token('accent'),
        dim: token('accent-dim'),
        press: token('accent-press'),
        on: token('accent-on'),
      },
      tint: token('tint'),
      'switch-off': token('switch-off'),
      bad: token('bad'),
      ok: token('ok'),
      warn: token('warn'),
      // Overlays that work on any surface.
      hover: 'var(--hover)',
      press: 'var(--press)',
      selected: 'var(--selected)',
      scrim: 'var(--scrim)',
      gray: Object.fromEntries(
        [50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950].map((step) => [step, token(`gray-${step}`)]),
      ),
      red, rose: red,
      amber, yellow: amber, orange: amber,
      green: slate, emerald: slate, teal: slate, cyan: slate, sky: slate, blue: slate,
      indigo: slate, violet: slate, purple: slate, pink: slate,
    },
    extend: {
      // The one column that every page is set in, with the space at its sides.
      maxWidth: { page: '904px' },
      ringColor: { DEFAULT: slate[600] },
      // Controls 8, boxes and lists 12, dialogs 16. What lies in a box with 4px of space is 8 again.
      borderRadius: { DEFAULT: '6px', md: '8px', lg: '12px', xl: '12px', '2xl': '16px' },
      boxShadow: { lg: 'var(--shadow-pop)', xl: 'var(--shadow-pop)', '2xl': 'var(--shadow-pop)', pop: 'var(--shadow-pop)' },
      fontFamily: {
        sans: ['system-ui', '-apple-system', '"Segoe UI"', 'Inter', '"PingFang SC"', '"Microsoft YaHei"', '"Hiragino Sans"', '"Noto Sans CJK SC"', 'sans-serif'],
      },
      animation: {
        'fade-in': 'fadeIn 0.15s ease-out',
        toast: 'toast 0.2s ease-out',
      },
      keyframes: {
        toast: { from: { opacity: '0', transform: 'translateY(12px) scale(0.96)' } },
        fadeIn: { from: { opacity: '0' }, to: { opacity: '1' } },
      },
      typography: {
        DEFAULT: {
          css: Object.fromEntries(
            ['', 'invert-'].flatMap((variant) => Object.entries({
              body: 'ink', headings: 'ink', lead: 'ink-2', links: 'tint', bold: 'ink', counters: 'ink-2',
              bullets: 'ink-3', hr: 'line', quotes: 'ink-2', 'quote-borders': 'control-line', captions: 'ink-2',
              code: 'ink', 'pre-code': 'ink', 'pre-bg': 'group', 'th-borders': 'control-line', 'td-borders': 'line',
            }).map(([part, name]) => [`--tw-prose-${variant}${part}`, `rgb(var(--${name}))`])),
          ),
        },
      },
    },
  },
  plugins: [require('@tailwindcss/typography')],
} satisfies Config
