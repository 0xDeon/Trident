import { fileURLToPath } from 'node:url';
import { loadEnv } from 'vite';

export const MAINNET_RPC_VAR = 'TRIDENT_MAINNET_SOROBAN_RPC_URL';

/**
 * Returns why the mainnet Soroban RPC URL is unusable, or null when it is fine.
 * The value is never echoed back: provider URLs commonly embed an API key.
 *
 * @param {Record<string, string | undefined>} env
 * @returns {string | null}
 */
export function mainnetRpcProblem(env) {
  const raw = env[MAINNET_RPC_VAR]?.trim();
  const hint =
    'There is no default, so production never depends on an endpoint nobody chose. ' +
    'See "Mainnet RPC provider" in explorer/README.md.';
  if (!raw) return `${MAINNET_RPC_VAR} is not set. ${hint}`;
  if (!/^https?:$/.test(URL.canParse(raw) ? new URL(raw).protocol : '')) {
    return `${MAINNET_RPC_VAR} is not a valid http(s) URL. ${hint}`;
  }
  return null;
}

/**
 * Fails `astro build` when the mainnet RPC URL is missing (issue #785). Astro
 * inlines `import.meta.env` values at build time, so the build is where a
 * missing value has to be caught. `astro dev` only warns.
 *
 * @returns {import('astro').AstroIntegration}
 */
export default function requireMainnetRpc() {
  return {
    name: 'require-mainnet-rpc',
    hooks: {
      'astro:config:setup': ({ command, config, logger }) => {
        if (command !== 'build' && command !== 'dev') return;
        const mode = command === 'build' ? 'production' : 'development';
        const env = loadEnv(mode, fileURLToPath(config.root), '');
        const problem = mainnetRpcProblem(env);
        if (!problem) return;
        if (command === 'build') throw new Error(problem);
        logger.warn(`${problem} Mainnet on-chain probes will be skipped.`);
      },
    },
  };
}
