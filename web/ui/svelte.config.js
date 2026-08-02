import { vitePreprocess } from '@sveltejs/vite-plugin-svelte';

// The application is written in JavaScript, but the shadcn-svelte components
// copied into src/lib/components/ui are TypeScript. vitePreprocess strips the
// types so both compile from the same pipeline.
export default {
  preprocess: vitePreprocess(),
};
