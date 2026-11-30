import { createTheme } from '@mantine/core'

// One token set for the whole app (Mantine CSS variables). assistant-ui's
// primitives are unstyled and pick these variables up in styles.css, so the
// chat and the admin pages share colours, radius and type.
export const theme = createTheme({
  primaryColor: 'dark',
  primaryShade: { light: 8, dark: 1 },
  defaultRadius: 'md',
  fontFamily: 'ui-sans-serif, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Noto Sans TC", sans-serif',
  fontFamilyMonospace: 'ui-monospace, SFMono-Regular, Menlo, monospace',
  headings: { fontWeight: '600' },
  components: {
    Button: { defaultProps: { radius: 'xl' } },
    Badge: { defaultProps: { variant: 'light', radius: 'xl' } },
    Modal: { defaultProps: { radius: 'lg', centered: true, overlayProps: { backgroundOpacity: 0.45, blur: 2 } } },
    Paper: { defaultProps: { radius: 'lg', withBorder: true } },
  },
})
