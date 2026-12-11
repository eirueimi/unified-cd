import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { render, screen } from '@testing-library/svelte';
import { token, serverURL, currentUser } from '../lib/api.js';
import { locale } from '../lib/i18n.js';
import RunDetail from './RunDetail.svelte';

function jsonResponse(body) {
  return Promise.resolve({ ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) });
}

// An /events stream that delivers the given log lines in one chunk, then ends.
function eventsWith(lines) {
  const enc = new TextEncoder();
  const payload = lines
    .map((l, i) => `data: ${JSON.stringify({ type: 'log', seq: i + 1, stream: 'stdout', ...l })}\n\n`)
    .join('');
  let sent = false;
  return Promise.resolve({
    ok: true,
    status: 200,
    body: {
      getReader: () => ({
        read: async () => {
          if (sent) return { done: true, value: undefined };
          sent = true;
          return { done: false, value: enc.encode(payload) };
        },
      }),
    },
  });
}

describe('RunDetail in Japanese', () => {
  const origFetch = global.fetch;
  beforeEach(() => {
    token.set('');
    serverURL.set('http://localhost:8080');
    currentUser.set({ permissions: { global: ['run.trigger', 'run.approve'] } });
  });
  afterEach(() => {
    currentUser.set(null);
    global.fetch = origFetch;
  });

  function mockRun(status = 'Succeeded') {
    global.fetch = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/events')) {
        return eventsWith([
          { stepIndex: -1, line: 'System: run claimed by agent-1' },
          { stepIndex: 0, line: 'Cloning into build ...' },
        ]);
      }
      if (u.includes('/logs/stats')) return jsonResponse({ count: 2, minSeq: 1, maxSeq: 2 });
      if (u.includes('/logs/range')) return jsonResponse([]);
      if (u.includes('/steps')) {
        return jsonResponse([
          { index: 0, stageIndex: 0, name: 'checkout', status: 'Succeeded', kind: 'run', exitCode: 3 },
          { index: 1, stageIndex: 1, name: 'gate', status: 'WaitingApproval', kind: 'approval' },
        ]);
      }
      if (u.includes('/approvals')) return jsonResponse([]);
      if (u.includes('/artifacts')) return jsonResponse([{ name: 'dist' }]);
      return jsonResponse({ id: 'run-9', status, jobName: 'team-a/deploy', triggeredBy: 'alice', createdAt: null, params: {}, displayName: 'Nightly build' });
    });
  }

  it('shows translated headings, labels and status while server log text stays verbatim', async () => {
    locale.set('ja');
    mockRun();
    const { container } = render(RunDetail, { props: { params: { id: 'run-9' } } });
    expect(await screen.findByRole('heading', { level: 1 })).toHaveTextContent('実行の詳細');
    expect((await screen.findAllByText('成功')).length).toBeGreaterThan(0);
    expect(screen.getByRole('heading', { level: 2, name: 'ステップ' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { level: 2, name: '成果物' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { level: 2, name: 'ログ' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '↺ 再実行' })).toBeInTheDocument();
    expect(screen.getByPlaceholderText('ログを検索…')).toBeInTheDocument();
    expect(screen.getByText('終了コード 3')).toBeInTheDocument();
    // Server-produced log lines (including System lines) are never translated.
    await vi.waitFor(() => {
      const rows = Array.from(container.querySelectorAll('.log-row')).map((r) => r.textContent);
      expect(rows.some((r) => r.includes('System: run claimed by agent-1'))).toBe(true);
      expect(rows.some((r) => r.includes('Cloning into build ...'))).toBe(true);
    });
  });

  it('shows the approval controls in Japanese', async () => {
    locale.set('ja');
    mockRun('Running');
    render(RunDetail, { props: { params: { id: 'run-9' } } });
    expect(await screen.findByRole('button', { name: '承認' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '却下' })).toBeInTheDocument();
    expect(screen.getByPlaceholderText('コメント(任意)')).toBeInTheDocument();
  });

  it('re-renders in place when the language is switched', async () => {
    mockRun();
    render(RunDetail, { props: { params: { id: 'run-9' } } });
    expect(await screen.findByRole('heading', { level: 1 })).toHaveTextContent('Run Detail');
    locale.set('ja');
    await vi.waitFor(() => expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('実行の詳細'));
  });

  it('re-renders a disabled-control requires tooltip in place when the language is switched', async () => {
    currentUser.set({ permissions: { global: [] } });
    mockRun();
    render(RunDetail, { props: { params: { id: 'run-9' } } });
    const rerun = await screen.findByRole('button', { name: /Rerun/ });
    expect(rerun).toBeDisabled();
    expect(rerun).toHaveAttribute('title', 'requires run.trigger on team-a/deploy');
    locale.set('ja');
    await vi.waitFor(() => {
      const title = screen.getByRole('button', { name: /^↺ 再実行$/ }).getAttribute('title');
      expect(title).toContain('run.trigger');
      expect(title).toContain('team-a/deploy');
      expect(title).not.toBe('requires run.trigger on team-a/deploy');
    });
  });
});
