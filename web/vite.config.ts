import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// Dev: the SPA runs on 5173 and proxies API/auth to bff (20080). Cookies are
// per host (not port), so the bff session cookie is sent through the proxy.
const bff = process.env.BFF_URL ?? 'http://localhost:20080'

export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: { '/v1': bff, '/auth': bff, '/healthz': bff },
  },
  build: { outDir: 'dist', sourcemap: false },
})
