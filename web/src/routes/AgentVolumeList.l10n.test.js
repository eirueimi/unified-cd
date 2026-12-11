import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { render, screen } from '@testing-library/svelte';
import { token, serverURL, currentUser } from '../lib/api.js';
import { locale } from '../lib/i18n.js';
import AgentVolumeList from './AgentVolumeList.svelte';

function jsonResponse(body) {
  return Promise.resolve({ ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) });
}

describe('AgentVolumeList in Japanese', () => {
  const origFetch = global.fetch;
  beforeEach(() => {
    token.set('');
    serverURL.set('http://localhost:8080');
    currentUser.set(null);
    global.fetch = vi.fn(() => jsonResponse([]));
  });
  afterEach(() => {
    global.fetch = origFetch;
  });

  it('shows a Japanese heading and empty state', async () => {
    locale.set('ja');
    render(AgentVolumeList);
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('ボリューム');
    expect(await screen.findByText('宣言されたボリュームはまだありません。')).toBeInTheDocument();
  });

  it('shows Japanese column headers when volumes exist', async () => {
    locale.set('ja');
    global.fetch = vi.fn(() => jsonResponse([{ name: 'cache', spec: { mode: 'shared', size: '1Gi' } }]));
    render(AgentVolumeList);
    expect(await screen.findByText('モード')).toBeInTheDocument();
  });
});
