import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import { token, serverURL, currentUser } from '../lib/api.js';
import AccountList from './AccountList.svelte';

const accounts = [
  { id: 'h1', kind: 'human', name: 'alice@example.com', email: 'alice@example.com', disabled: false, createdAt: '2026-01-01T00:00:00Z', patCount: 2 },
  { id: 'h2', kind: 'human', name: 'bob@example.com', email: 'bob@example.com', disabled: true, createdAt: '2026-01-01T00:00:00Z', patCount: 0 },
  { id: 'me', kind: 'human', name: 'a@example.com', email: 'a@example.com', disabled: false, createdAt: '2026-01-01T00:00:00Z', patCount: 0 },
  { id: 's1', kind: 'service', name: 'ci', disabled: false, createdAt: '2026-01-01T00:00:00Z', patCount: 1 },
];

describe('AccountList', () => {
  const origFetch = global.fetch;
  let calls, deleteResponse;
  beforeEach(() => {
    token.set('');
    serverURL.set('http://localhost:8080');
    currentUser.set({ email: 'a@example.com', accountId: 'me', role: 'admin', permissions: { global: ['account.manage'], folders: {} } });
    calls = [];
    deleteResponse = null;
    global.fetch = vi.fn((url, opts = {}) => {
      calls.push({ url, method: opts.method || 'GET' });
      if (opts.method === 'DELETE' && deleteResponse) return Promise.resolve(deleteResponse);
      const noBody = opts.method === 'POST' || opts.method === 'DELETE';
      const body = noBody ? null : accounts;
      return Promise.resolve({
        ok: true,
        status: noBody ? 204 : 200,
        json: async () => body,
        text: async () => JSON.stringify(body),
      });
    });
  });
  afterEach(() => {
    currentUser.set(null);
    global.fetch = origFetch;
    vi.restoreAllMocks();
  });

  it('lists accounts with kind and name', async () => {
    const { findByText } = render(AccountList);
    expect(await findByText('alice@example.com')).toBeTruthy();
    expect(await findByText('ci')).toBeTruthy();
  });

  it('offers Disable/Enable for humans only', async () => {
    const { findByText, getAllByText, queryAllByText } = render(AccountList);
    await findByText('alice@example.com');
    expect(getAllByText('Disable')).toHaveLength(2);
    expect(getAllByText('Enable')).toHaveLength(1);
    expect(queryAllByText('Disable').length + queryAllByText('Enable').length).toBe(3);
  });

  it('the Disable button POSTs to /api/v1/accounts/<id>/disable', async () => {
    const { findByText, getAllByText } = render(AccountList);
    await findByText('alice@example.com');
    await fireEvent.click(getAllByText('Disable')[0]);
    await waitFor(() => {
      expect(calls.some((c) => c.method === 'POST' && c.url === 'http://localhost:8080/api/v1/accounts/h1/disable')).toBe(true);
    });
  });

  it('the Enable button POSTs to /api/v1/accounts/<id>/enable', async () => {
    const { findByText } = render(AccountList);
    await fireEvent.click(await findByText('Enable'));
    await waitFor(() => {
      expect(calls.some((c) => c.method === 'POST' && c.url === 'http://localhost:8080/api/v1/accounts/h2/enable')).toBe(true);
    });
  });

  const deleteCalls = () => calls.filter((c) => c.method === 'DELETE');

  it('offers Delete for other human accounts only, not service accounts or the own account', async () => {
    const { findByText, getAllByText, getByLabelText, queryByLabelText } = render(AccountList);
    await findByText('alice@example.com');
    expect(getAllByText('Delete')).toHaveLength(2);
    expect(getByLabelText('Delete alice@example.com')).toBeTruthy();
    expect(getByLabelText('Delete bob@example.com')).toBeTruthy();
    expect(queryByLabelText('Delete a@example.com')).toBeNull();
    expect(queryByLabelText('Delete ci')).toBeNull();
  });

  it('hides Delete without account.manage', async () => {
    currentUser.set({ email: 'v@example.com', accountId: 'v', role: 'viewer', permissions: { global: ['job.read'], folders: {} } });
    const { findByText, queryAllByText } = render(AccountList);
    await findByText('alice@example.com');
    expect(queryAllByText('Delete')).toHaveLength(0);
  });

  it('confirms with the account name and the consequences, then DELETEs and reloads', async () => {
    const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(true);
    const { findByLabelText } = render(AccountList);
    await fireEvent.click(await findByLabelText('Delete alice@example.com'));
    expect(confirmSpy).toHaveBeenCalledTimes(1);
    const msg = confirmSpy.mock.calls[0][0];
    expect(msg).toContain('alice@example.com');
    expect(msg).toMatch(/tokens and sessions/);
    expect(msg).toMatch(/sign in again as a new account/);
    await waitFor(() => {
      expect(deleteCalls().map((c) => c.url)).toEqual(['http://localhost:8080/api/v1/accounts/h1']);
    });
    await waitFor(() => {
      expect(calls.filter((c) => c.method === 'GET' && c.url.endsWith('/api/v1/accounts')).length).toBeGreaterThanOrEqual(2);
    });
  });

  it('does nothing when the confirmation is declined', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(false);
    const { findByLabelText } = render(AccountList);
    await fireEvent.click(await findByLabelText('Delete alice@example.com'));
    expect(deleteCalls()).toHaveLength(0);
  });

  it('shows the server error body when the delete fails', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    deleteResponse = { ok: false, status: 400, text: async () => 'an account cannot delete itself' };
    const { findByLabelText, findByText } = render(AccountList);
    await fireEvent.click(await findByLabelText('Delete bob@example.com'));
    expect(await findByText('an account cannot delete itself')).toBeTruthy();
  });
});
