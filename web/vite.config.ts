import react from '@vitejs/plugin-react';
import { defineConfig } from 'vite';

export default defineConfig({
  plugins: [react()],
  build: {
    assetsInlineLimit: 0, // the page's security policy allows no data: fonts
    emptyOutDir: false, // dist/.gitkeep must stay, or the Go build fails; `make ui` clears the rest
  },
  server: { proxy: { '/api': 'http://127.0.0.1:8421' } },
});
