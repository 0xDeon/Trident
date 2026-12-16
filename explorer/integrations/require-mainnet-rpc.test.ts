import { afterEach, describe, expect, it, vi } from 'vitest';
import requireMainnetRpc, { MAINNET_RPC_VAR, mainnetRpcProblem } from './require-mainnet-rpc.mjs';

describe('mainnetRpcProblem', () => {
  it('rejects a missing, empty or blank URL', () => {
    expect(mainnetRpcProblem({})).toMatch(/is not set/);
    expect(mainnetRpcProblem({ [MAINNET_RPC_VAR]: '' })).toMatch(/is not set/);
    expect(mainnetRpcProblem({ [MAINNET_RPC_VAR]: '  ' })).toMatch(/is not set/);
  });

  it('rejects a malformed URL without echoing it', () => {
    const problem = mainnetRpcProblem({ [MAINNET_RPC_VAR]: 'rpc.example/secret-key' });
    expect(problem).toMatch(/not a valid http\(s\) URL/);
    expect(problem).not.toContain('secret-key');
  });

  it('accepts an explicit URL', () => {
    expect(mainnetRpcProblem({ [MAINNET_RPC_VAR]: 'https://rpc.example/key' })).toBeNull();
  });
});

describe('requireMainnetRpc', () => {
  afterEach(() => vi.unstubAllEnvs());

  // An empty directory, so a developer's own .env cannot satisfy the check.
  const config = { root: new URL('./no-env-here/', import.meta.url) };
  const run = (command: string) => {
    const logger = { warn: vi.fn() };
    const hook = requireMainnetRpc().hooks['astro:config:setup'] as (ctx: unknown) => void;
    hook({ command, config, logger });
    return logger;
  };

  it('fails a build without the URL', () => {
    vi.stubEnv(MAINNET_RPC_VAR, '');
    expect(() => run('build')).toThrow(MAINNET_RPC_VAR);
  });

  it('only warns in dev', () => {
    vi.stubEnv(MAINNET_RPC_VAR, '');
    expect(run('dev').warn).toHaveBeenCalledOnce();
  });

  it('builds when the URL is configured', () => {
    vi.stubEnv(MAINNET_RPC_VAR, 'https://rpc.example');
    expect(run('build').warn).not.toHaveBeenCalled();
  });
});
