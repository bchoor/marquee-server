import tailwindcss from '@tailwindcss/vite';
import react from '@vitejs/plugin-react';
import { defineConfig } from 'vite';

export default defineConfig({
  base: '/',
  plugins: [react(), tailwindcss()],
  build: { outDir: 'dist', chunkSizeWarningLimit: 99999 },
  server: { proxy: { '^/(search|tmdb|radarr|server\\.json|events)': 'https://marquee-server.lan.homeyfy.com' } },
});
