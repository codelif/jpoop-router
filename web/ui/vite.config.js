import { fileURLToPath } from 'node:url';
import { readFileSync, writeFileSync } from 'node:fs';
import { gzipSync, brotliCompressSync, constants as zlibConstants } from 'node:zlib';
import { defineConfig } from 'vite';
import { svelte } from '@sveltejs/vite-plugin-svelte';
import tailwindcss from '@tailwindcss/vite';

// `emptyOutDir` takes the tracked placeholder with it on every build. Put it
// back, because `//go:embed all:dist` needs the directory to exist for the Go
// package to compile — including on a fresh clone, before a build has ever run.
const keepOutDir = () => ({
  name: 'keep-out-dir',
  closeBundle: () => writeFileSync('dist/.gitkeep', ''),
});

// Keep the development URL identical to the production entry. Vite otherwise
// exposes non-HTML source entries under /src only.
const stableWorkerDev = () => ({
  name: 'stable-download-worker-dev',
  apply: 'serve',
  configureServer(server) {
    server.middlewares.use((request, _response, next) => {
      if (request.url?.split('?', 1)[0] === '/download-worker.js') {
        request.url = '/src/browse/download-worker.js';
      }
      next();
    });
  },
});

/**
 * Writes .gz and .br beside every text asset, for the server to hand out
 * instead of compressing per request.
 *
 * This is the largest single saving in the whole console. The file browser's
 * JavaScript and CSS are around 190 kB as emitted and about 55 kB compressed,
 * and every one of those bytes crosses a metered campus uplink in the
 * expensive direction on its way to a visitor arriving through the relay.
 *
 * Precompressed at build time rather than compressed on demand: the router is
 * a Raspberry Pi already spending its cycles on tunnel crypto, and these files
 * never change between deploys, so compressing them once here costs nothing at
 * runtime and gets to use the slowest, smallest settings.
 *
 * Fonts are skipped — woff2 is already a compressed container, and running it
 * through gzip makes it fractionally larger.
 */
const precompress = () => {
  const files = new Set(['index.html', 'admin.html']);

  return {
    name: 'precompress',
    apply: 'build',
    generateBundle(_options, bundle) {
      for (const name of Object.keys(bundle)) {
        if (/\.(js|css|html|svg|json)$/.test(name)) files.add(name);
      }
    },
    // Vite resolves preload placeholders after Rollup's generateBundle hook.
    // Compress files on disk so encoded and identity responses are exact
    // representations of the same final JavaScript.
    closeBundle() {
      for (const name of files) {
        const raw = readFileSync(`dist/${name}`);
        // Shells are first-request bytes and are always emitted; for other files
        // the framing overhead below this size competes with the saving.
        if (raw.length < 1024 && !name.endsWith('.html')) continue;

        writeFileSync(`dist/${name}.gz`, gzipSync(raw, { level: 9 }));
        writeFileSync(
          `dist/${name}.br`,
          brotliCompressSync(raw, {
            params: {
              [zlibConstants.BROTLI_PARAM_QUALITY]: 11,
              [zlibConstants.BROTLI_PARAM_SIZE_HINT]: raw.length,
            },
          }),
        );
      }
    },
  };
};

// The console is served under a strict Content-Security-Policy with no
// 'unsafe-inline'. The only external origin is the relayed font fallback path;
// several Vite defaults would still violate the policy, so they are disabled.
export default defineConfig({
  plugins: [stableWorkerDev(), tailwindcss(), svelte(), precompress(), keepOutDir()],
  resolve: {
    alias: {
      $lib: fileURLToPath(new URL('./src/lib', import.meta.url)),
    },
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    manifest: true,
    // Vite's module-preload polyfill is injected as an inline <script>, which
    // 'script-src self' rejects. Every browser we care about supports module
    // preload natively.
    modulePreload: { polyfill: false },
    // Inlined assets become data: URIs in CSS. Keeping everything as files
    // means the policy needs no data: exception for styles or fonts.
    assetsInlineLimit: 0,
    // Two pages, two stylesheets. The file browser at "/" is read by people on
    // phones over a campus link, and it must not download the dashboard's
    // charting and layout rules to show them a list of files.
    cssCodeSplit: true,
    target: 'es2022',
    reportCompressedSize: false,
    rollupOptions: {
      // The public file browser and the operator's dashboard are separate
      // applications that happen to share a design. Splitting them here is
      // what makes "/" cheap: the dashboard's views, chart components, event
      // stream, and command palette are reachable from admin.html alone, so
      // Rollup leaves all of it out of the browser's bundle. Anything genuinely
      // shared — the shadcn primitives, the formatters, the fetch wrapper —
      // lands in a common chunk both pages load.
      input: {
        index: fileURLToPath(new URL('./index.html', import.meta.url)),
        admin: fileURLToPath(new URL('./admin.html', import.meta.url)),
        downloadWorker: fileURLToPath(new URL('./src/browse/download-worker.js', import.meta.url)),
      },
      output: {
        // Hashed names let the server cache assets immutably while index.html
        // stays uncached, so a deploy never serves a stale bundle reference.
        entryFileNames: (chunk) => {
          if (chunk.name === 'downloadWorker') return 'download-worker.js';
          // The first precompressed admin entry was emitted before Vite replaced
          // preload markers. Give the repaired representation a fresh immutable URL.
          if (chunk.name === 'admin') return 'assets/admin-v2-[hash].js';
          return 'assets/[name]-[hash].js';
        },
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
