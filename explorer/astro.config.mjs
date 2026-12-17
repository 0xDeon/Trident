import { defineConfig } from 'astro/config';
import tailwindcss from '@tailwindcss/vite';
import react from '@astrojs/react';
import node from '@astrojs/node';
import requireMainnetRpc from './integrations/require-mainnet-rpc.mjs';

export default defineConfig({
  output: 'server',
  adapter: node({ mode: 'standalone' }),
  integrations: [react(), requireMainnetRpc()],
  server: { port: 4321 },
  vite: {
    plugins: [tailwindcss()],
  },
});
