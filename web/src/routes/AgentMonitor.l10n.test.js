import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, screen, waitFor, fireEvent } from '@testing-library/svelte';
import { locale } from '../lib/i18n.js';
import { currentUser, browserSSOEnabled, allowTokenEntry } from '../lib/api.js';
import AgentMonitor from './AgentMonitor.svelte';

describe('AgentMonitor — language switch without remount', () => {
  const originalFetch = global.fetch;
  afterEach(() => {
    global.fetch = originalFetch;
  });

  it('re-renders relative times in place: no refetch, typed input kept', async () => {
    currentUser.set(null);
    browserSSOEnabled.set(false);
    allowTokenEntry.set(true);
    const lastSeenAt = new Date(Date.now() - 5 * 60000 - 500).toISOString();
    global.fetch = vi.fn(() =>
      Promise.resolve({
        ok: true,
        status: 200,
        headers: { get: () => 'application/json' },
        json: async () => [{ id: 'a1', hostname: 'h1', os: 'linux', labels: [], lastSeenAt }],
      }),
    );

    render(AgentMonitor);
    expect(await screen.findByText('5m ago')).toBeInTheDocument();
    const calls = global.fetch.mock.calls.length;

    const input = screen.getByPlaceholderText('Bearer token or PAT');
    await fireEvent.input(input, { target: { value: 'typed-token' } });

    locale.set('ja');

    await waitFor(() => expect(screen.getByText('5分前')).toBeInTheDocument());
    expect(screen.queryByText('5m ago')).not.toBeInTheDocument();
    expect(screen.getByPlaceholderText('ベアラートークンまたはPAT')).toHaveValue('typed-token');
    expect(global.fetch.mock.calls.length).toBe(calls);
  });
});
