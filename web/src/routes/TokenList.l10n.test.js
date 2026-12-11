import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { render, screen } from '@testing-library/svelte';
import { token, serverURL, currentUser } from '../lib/api.js';
import { locale } from '../lib/i18n.js';
import TokenList from './TokenList.svelte';

function jsonResponse(body) {
  return Promise.resolve({ ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) });
}

describe('TokenList in Japanese', () => {
  const origFetch = global.fetch;
  beforeEach(() => {
    token.set('');
    serverURL.set('http://localhost:8080');
    global.fetch = vi.fn(() => jsonResponse([]));
  });
  afterEach(() => {
    currentUser.set(null);
    global.fetch = origFetch;
  });

  it('shows a Japanese heading, empty state and issue button', async () => {
    locale.set('ja');
    render(TokenList);
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('個人アクセストークン');
    expect(await screen.findByText('トークンはありません。')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '発行' })).toBeInTheDocument();
  });
});
