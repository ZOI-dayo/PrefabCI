import { defineConfig } from 'vite';
import { svelte } from '@sveltejs/vite-plugin-svelte';

export default defineConfig({
  plugins: [svelte()],
  build: {
    outDir: '../files/unity-ci-ctl/dist',
    emptyOutDir: true,
  },
});
