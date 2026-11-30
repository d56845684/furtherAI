import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { MantineProvider } from '@mantine/core'
import '@mantine/core/styles.css'
import App from './App'
import { theme } from './theme'
import './styles.css'

// dev: ?scheme=dark|light forces the colour scheme (screenshots)
const scheme = (import.meta.env.DEV && (new URLSearchParams(window.location.search).get('scheme') as 'dark' | 'light' | null)) || undefined

const boot = () =>
  createRoot(document.getElementById('root')!).render(
    <StrictMode>
      <MantineProvider theme={theme} defaultColorScheme="auto" forceColorScheme={scheme}>
        <App />
      </MantineProvider>
    </StrictMode>,
  )

if (import.meta.env.VITE_MOCK) void import('./mock').then(boot)
else boot()
