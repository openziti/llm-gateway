import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// for `npm run dev`: the address a running client logs for its window.
const client = process.env.LLM_GATEWAY_DESKTOP_WINDOW ?? 'http://127.0.0.1:1'

export default defineConfig({
  plugins: [react()],
  build: { outDir: 'dist', emptyOutDir: true },
  server: {
    port: 5174,
    proxy: {
      // the client refuses a Host or an Origin that is not its own, so the dev
      // proxy presents both as the client's.
      '/api': { target: client, changeOrigin: true, headers: { origin: client } },
    },
  },
})
