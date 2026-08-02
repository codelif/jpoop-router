import { defineConfig } from 'vite';
import { svelte } from '@sveltejs/vite-plugin-svelte';

// The console is served under a strict Content-Security-Policy with no
// 'unsafe-inline' and no external origins. Several Vite defaults would violate
// it, so they are turned off deliberately rather than by accident.
export default defineConfig({
  plugins: [svelte()],
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    // Vite's module-preload polyfill is injected as an inline <script>, which
    // 'script-src self' rejects. Every browser we care about supports module
    // preload natively.
    modulePreload: { polyfill: false },
    // Inlined assets become data: URIs in CSS. Keeping everything as files
    // means the policy needs no data: exception for styles or fonts.
    assetsInlineLimit: 0,
    cssCodeSplit: false,
    target: 'es2022',
    reportCompressedSize: false,
    rollupOptions: {
      output: {
        // Hashed names let the server cache assets immutably while index.html
        // stays uncached, so a deploy never serves a stale bundle reference.
        entryFileNames: 'assets/[name]-[hash].js',
        chunkFileNames: 'assets/[name]-[hash].js',
        assetFileNames: 'assets/[name]-[hash][extname]',
      },
    },
  },
  server: {
    proxy: {
      // `npm run dev` against a real router: point at it with
      // VITE_ROUTER=https://192.168.50.1
      '/api': {
        target: process.env.VITE_ROUTER || 'https://192.168.50.1',
        changeOrigin: true,
        secure: false,
      },
    },
  },
});
