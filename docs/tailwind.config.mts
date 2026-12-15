import { type Config } from 'tailwindcss'

import typographyStyles from './typography'

// Loaded from src/styles/tailwind.css with @config. The rest of the theme lives
// in that file; @tailwindcss/typography only reads custom prose styles from a
// JavaScript config.
export default {
  theme: {
    typography: typographyStyles,
  },
} satisfies Config
