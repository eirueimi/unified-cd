import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { render, screen } from '@testing-library/svelte';
import { token, serverURL } from '../lib/api.js';
import { locale } from '../lib/i18n.js';
import JobList from './JobList.svelte';
import JobDetail from './JobDetail.svelte';
import JobRun from './JobRun.svelte';

function jsonResponse(body) {
  return Promise.resolve({ ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) });
}

const origFetch = global.fetch;
beforeEach(() => {
  token.set('');
  serverURL.set('http://localhost:8080');
  localStorage.clear();
});
afterEach(() => {
  global.fetch = origFetch;
});

describe('JobList in Japanese', () => {
  it('translates the filter placeholder, sort headers and Recent runs button', async () => {
    const job = {
      name: 'deploy', leaf: 'deploy', path: '', updatedAt: '2026-07-01T00:00:00Z',
      lastRun: { id: 'r1', status: 'Failed', createdAt: new Date(Date.now() - 300000).toISOString() },
    };
    global.fetch = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/runs/active')) return jsonResponse([]);
      if (u.includes('/api/v1/jobs')) return jsonResponse([job]);
      return jsonResponse([]);
    });
    locale.set('ja');
    const { container } = render(JobList);
    expect(await screen.findByPlaceholderText('ジョブを絞り込み...')).toBeInTheDocument();
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('ジョブ');
    const heads = [...container.querySelectorAll('th')].map((th) => th.textContent.trim());
    expect(heads.slice(0, 5)).toEqual(['名前▲', '状態', '最終実行', '所要時間', '更新日時']);
    const btn = screen.getByRole('button', { name: '最近の実行' });
    expect(btn).toHaveTextContent('最近の実行 ▾');
    expect(container.textContent).toContain('失敗');
    expect(container.textContent).toContain('5分前');
  });
});

describe('JobDetail in Japanese', () => {
  it('translates the wrapper text and keeps server text and paths verbatim', async () => {
    global.fetch = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/schedulability')) {
        return jsonResponse({ satisfiable: false, reason: 'no agent provides [native]', ignoredOnHost: ['podTemplate "gpu" sets nodeSelector'] });
      }
      if (u.includes('/runs')) return jsonResponse([]);
      return jsonResponse({});
    });
    locale.set('ja');
    render(JobDetail, { props: { params: { name: 'team-a/deploy' } } });
    const banner = await screen.findByRole('alert');
    expect(banner.textContent).toContain('このジョブは現在スケジュールできません: no agent provides [native]。');
    const note = await screen.findByTestId('ignored-on-host');
    expect(note.textContent).toContain('ホストエージェントでは次の設定は無視されます:');
    expect(note.textContent).toContain('podTemplate "gpu" sets nodeSelector');
    expect(await screen.findByText('実行はまだありません。')).toBeInTheDocument();
    expect(screen.getByText('履歴')).toBeInTheDocument();
  });
});

describe('JobRun in Japanese', () => {
  afterEach(async () => {
    window.location.hash = '';
    await new Promise((res) => setTimeout(res, 20));
  });

  it('translates the form and the different-job notice with the run id', async () => {
    window.location.hash = '#/jobs/deploy/run?from=run-9abcdef';
    global.fetch = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/runs/')) return jsonResponse({ id: 'run-9abcdef', jobName: 'other', params: {} });
      return jsonResponse({ name: 'deploy', inputs: [{ name: 'env', type: 'string', choices: ['a'] }] });
    });
    locale.set('ja');
    const { container } = render(JobRun, { props: { params: { name: 'deploy' } } });
    await vi.waitFor(() => expect(container.querySelector('.loading')).toBeFalsy());
    expect(container.textContent).toContain('実行 run-9abc は別のジョブのものです。既定値を表示しています。');
    expect(screen.getByText('-- 選択 --')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '▶ 実行' })).toBeInTheDocument();
  });
});
