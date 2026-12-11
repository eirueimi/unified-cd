import { describe, it, expect, beforeEach, vi } from 'vitest';
import { render, fireEvent } from '@testing-library/svelte';
import { token, serverURL } from '../lib/api.js';
import JobList from './JobList.svelte';

function jsonResponse(body) {
  return Promise.resolve({
    ok: true,
    status: 200,
    json: async () => body,
    text: async () => JSON.stringify(body),
  });
}

beforeEach(() => {
  token.set('');
  serverURL.set('http://localhost:8080');
  localStorage.clear();
});

// Task 2: JobList shows each job's description (from GET /api/v1/jobs) under
// its name, and shows nothing for jobs without one.
describe('JobList — description display (Task 2)', () => {
  it('shows the description when a job has one', async () => {
    const fetchMock = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/runs/active')) return jsonResponse([]);
      if (u.includes('/api/v1/jobs')) {
        return jsonResponse([
          { name: 'nightly-build', leaf: 'nightly-build', path: '', updatedAt: '2026-07-01T00:00:00Z', description: 'Nightly build' },
        ]);
      }
      return jsonResponse({});
    });
    global.fetch = fetchMock;

    const { container } = render(JobList);

    await vi.waitFor(() => {
      expect(container.textContent).toContain('Nightly build');
    });
  });

  it('shows no description node for a job without one', async () => {
    const fetchMock = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/runs/active')) return jsonResponse([]);
      if (u.includes('/api/v1/jobs')) {
        return jsonResponse([
          { name: 'plain-job', leaf: 'plain-job', path: '', updatedAt: '2026-07-01T00:00:00Z', description: '' },
        ]);
      }
      return jsonResponse({});
    });
    global.fetch = fetchMock;

    const { container } = render(JobList);

    await vi.waitFor(() => {
      expect(container.textContent).toContain('plain-job');
    });
    // The "Updated" column also uses class="meta" on a <td>; the description
    // node this feature adds is a <div class="meta"> inside the name cell —
    // check specifically for that, not the always-present date cell.
    expect(container.querySelector('div.meta')).toBeFalsy();
  });
});

// Task 2: folders collapse by default (persisted expanded set) + pinned
// Running section above the tree.
describe('JobList — collapse-by-default and pinned Running section (Task 2)', () => {
  it('folders collapse by default: a job inside a folder is not shown until expanded', async () => {
    const fetchMock = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/runs/active')) return jsonResponse([]);
      if (u.includes('/api/v1/jobs')) {
        return jsonResponse([
          { name: 'team-a/build', leaf: 'build', path: 'team-a', updatedAt: '2026-07-01T00:00:00Z' },
        ]);
      }
      return jsonResponse({});
    });
    global.fetch = fetchMock;

    const { container, queryByText } = render(JobList);

    await vi.waitFor(() => {
      expect(container.textContent).toContain('team-a');
    });
    expect(queryByText('build')).toBeFalsy();
  });

  it('expanded state persists via localStorage: a previously expanded folder starts open', async () => {
    localStorage.setItem('ucd.joblist.expanded', JSON.stringify(['team-a']));
    const fetchMock = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/runs/active')) return jsonResponse([]);
      if (u.includes('/api/v1/jobs')) {
        return jsonResponse([
          { name: 'team-a/build', leaf: 'build', path: 'team-a', updatedAt: '2026-07-01T00:00:00Z' },
        ]);
      }
      return jsonResponse({});
    });
    global.fetch = fetchMock;

    const { getByText } = render(JobList);

    await vi.waitFor(() => {
      expect(getByText('build')).toBeTruthy();
    });
  });

  it('persists a folder to localStorage when expanded by clicking (write path)', async () => {
    const fetchMock = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/runs/active')) return jsonResponse([]);
      if (u.includes('/api/v1/jobs')) {
        return jsonResponse([
          { name: 'team-a/build', leaf: 'build', path: 'team-a', updatedAt: '2026-07-01T00:00:00Z' },
        ]);
      }
      return jsonResponse({});
    });
    global.fetch = fetchMock;

    const { getByText } = render(JobList);
    // Starts collapsed (nothing stored): the child is hidden until we click.
    // The folder cell's text is "📁 team-a", so match by substring.
    await vi.waitFor(() => expect(getByText('team-a', { exact: false })).toBeTruthy());

    await fireEvent.click(getByText('team-a', { exact: false }));

    expect(JSON.parse(localStorage.getItem('ucd.joblist.expanded') || '[]')).toContain('team-a');
    await vi.waitFor(() => expect(getByText('build')).toBeTruthy());
  });

  it('pins a Running section that mirrors an active job even while its folder is collapsed', async () => {
    const fetchMock = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/runs/active')) {
        return jsonResponse([
          { id: 'r1', jobName: 'team-a/build', status: 'Running', createdAt: '2026-07-01T00:00:00Z' },
        ]);
      }
      if (u.includes('/api/v1/jobs')) {
        return jsonResponse([
          { name: 'team-a/build', leaf: 'build', path: 'team-a', updatedAt: '2026-07-01T00:00:00Z' },
        ]);
      }
      return jsonResponse({});
    });
    global.fetch = fetchMock;

    const { container, queryByText } = render(JobList);

    // Folder stays collapsed (no stored expanded state), so the only way
    // 'team-a/build' and a Running badge can show up is via the pinned section.
    await vi.waitFor(() => {
      expect(container.textContent).toContain('team-a/build');
      expect(container.textContent).toContain('Running');
    });
    expect(queryByText('build')).toBeFalsy();
  });

  it('renders no pinned Running section when there are no active runs', async () => {
    const fetchMock = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/runs/active')) return jsonResponse([]);
      if (u.includes('/api/v1/jobs')) {
        return jsonResponse([
          { name: 'team-a/build', leaf: 'build', path: 'team-a', updatedAt: '2026-07-01T00:00:00Z' },
        ]);
      }
      return jsonResponse({});
    });
    global.fetch = fetchMock;

    const { container } = render(JobList);

    await vi.waitFor(() => {
      expect(container.textContent).toContain('team-a');
    });
    expect(container.textContent).not.toContain('Running');
  });
});

describe('JobList — sorting', () => {
  function mockJobs() {
    global.fetch = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/runs/active')) return jsonResponse([]);
      if (u.includes('/api/v1/jobs')) {
        return jsonResponse([
          { name: 'alpha', leaf: 'alpha', path: '', updatedAt: '2026-07-01T00:00:00Z',
            lastRun: { id: 'r1', status: 'Succeeded', createdAt: '2026-01-01T00:00:00Z', startedAt: '2026-01-01T00:00:00Z', finishedAt: '2026-01-01T00:01:05Z' } },
          { name: 'bravo', leaf: 'bravo', path: '', updatedAt: '2026-07-02T00:00:00Z',
            lastRun: { id: 'r2', status: 'Failed', createdAt: '2026-03-01T00:00:00Z' } },
          { name: 'charlie', leaf: 'charlie', path: '', updatedAt: '2026-07-03T00:00:00Z' },
        ]);
      }
      return jsonResponse({});
    });
  }
  const names = (container) =>
    [...container.querySelectorAll('tbody a:not(.btn)')].map((a) => a.textContent.trim());
  const header = (container, label) =>
    [...container.querySelectorAll('th')].find((th) => th.textContent.includes(label));

  it('sorts by Last run (newest first, then reversed), persists and restores', async () => {
    mockJobs();
    const { container, getByRole, unmount } = render(JobList);
    await vi.waitFor(() => expect(names(container)).toEqual(['alpha', 'bravo', 'charlie']));
    expect(header(container, 'Name').getAttribute('aria-sort')).toBe('ascending');

    await fireEvent.click(getByRole('button', { name: /Last run/ }));
    expect(names(container)).toEqual(['bravo', 'alpha', 'charlie']);
    expect(header(container, 'Last run').getAttribute('aria-sort')).toBe('descending');
    expect(JSON.parse(localStorage.getItem('ucd.joblist.sort'))).toEqual({ key: 'lastRun', dir: 'desc' });

    await fireEvent.click(getByRole('button', { name: /Last run/ }));
    expect(names(container)).toEqual(['alpha', 'bravo', 'charlie']);
    expect(header(container, 'Last run').getAttribute('aria-sort')).toBe('ascending');
    await fireEvent.click(getByRole('button', { name: /Last run/ }));
    unmount();

    mockJobs();
    const again = render(JobList);
    await vi.waitFor(() => expect(names(again.container)).toEqual(['bravo', 'alpha', 'charlie']));
    expect(header(again.container, 'Last run').getAttribute('aria-sort')).toBe('descending');
  });

  it('first click on Name toggles from the default ascending to descending', async () => {
    mockJobs();
    const { container, getByRole } = render(JobList);
    await vi.waitFor(() => expect(names(container)).toEqual(['alpha', 'bravo', 'charlie']));
    await fireEvent.click(getByRole('button', { name: /^Name/ }));
    expect(names(container)).toEqual(['charlie', 'bravo', 'alpha']);
    expect(header(container, 'Name').getAttribute('aria-sort')).toBe('descending');
  });

  it('sorts by Status (worst first), persists, and keeps the badge out of the Last run cell', async () => {
    const statuses = ['Succeeded', 'Pending', 'Queued', 'Running', 'Cancelled', 'Failed'];
    global.fetch = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/runs/active')) return jsonResponse([]);
      if (u.includes('/api/v1/jobs')) {
        return jsonResponse([
          ...statuses.map((s) => ({
            name: 'job-' + s.toLowerCase(), leaf: 'job-' + s.toLowerCase(), path: '',
            updatedAt: '2026-07-01T00:00:00Z',
            lastRun: { id: 'r-' + s, status: s, createdAt: '2026-03-01T00:00:00Z' },
          })),
          { name: 'job-never', leaf: 'job-never', path: '', updatedAt: '2026-07-01T00:00:00Z' },
        ]);
      }
      return jsonResponse({});
    });
    const { container, getByRole } = render(JobList);
    await vi.waitFor(() => expect(names(container)).toHaveLength(7));
    await fireEvent.click(getByRole('button', { name: /^Status/ }));
    expect(names(container)).toEqual([
      'job-failed', 'job-cancelled', 'job-running', 'job-queued', 'job-pending', 'job-succeeded', 'job-never',
    ]);
    expect(header(container, 'Status').getAttribute('aria-sort')).toBe('ascending');
    expect(JSON.parse(localStorage.getItem('ucd.joblist.sort'))).toEqual({ key: 'status', dir: 'asc' });

    // Status badge lives in the Status cell; Last run cell has only the time.
    const firstRow = container.querySelector('tbody tr');
    const cells = firstRow.querySelectorAll('td');
    expect(cells[1].querySelector('.badge').textContent.trim()).toBe('Failed');
    expect(cells[2].querySelector('.badge')).toBeNull();

    await fireEvent.click(getByRole('button', { name: /^Status/ }));
    expect(header(container, 'Status').getAttribute('aria-sort')).toBe('descending');
    expect(names(container)[0]).toBe('job-succeeded');
  });

  it('shows last run badge and compact duration', async () => {
    mockJobs();
    const { container } = render(JobList);
    await vi.waitFor(() => expect(container.textContent).toContain('1m 05s'));
    expect(container.textContent).toContain('Succeeded');
    expect(container.textContent).toContain('Failed');
  });

  it('has a Recent runs toggle button instead of the caret', async () => {
    mockJobs();
    const { container, getAllByRole } = render(JobList);
    await vi.waitFor(() => expect(names(container)).toHaveLength(3));
    expect(container.querySelector('.expand-caret')).toBeNull();

    const btns = getAllByRole('button', { name: 'Recent runs' });
    expect(btns).toHaveLength(3);
    const btn = btns[0];
    expect(btn.getAttribute('aria-expanded')).toBe('false');
    expect(btn.textContent.trim()).toBe('Recent runs ▾');
  });

  it('Recent runs button toggles the panel; name link does not', async () => {
    global.fetch = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/runs/active')) return jsonResponse([]);
      if (u.includes('/api/v1/runs?')) return jsonResponse([{ id: 'abcdef123456', status: 'Succeeded', createdAt: '2026-01-01T00:00:00Z' }]);
      if (u.includes('/api/v1/jobs')) {
        return jsonResponse([{ name: 'solo', leaf: 'solo', path: '', updatedAt: '2026-07-01T00:00:00Z' }]);
      }
      return jsonResponse({});
    });
    const { container, getByRole, getByText } = render(JobList);
    await vi.waitFor(() => getByText('solo'));

    await fireEvent.click(getByText('solo'));
    expect(container.textContent).not.toContain('abcdef12');

    const btn = getByRole('button', { name: 'Recent runs' });
    await fireEvent.click(btn);
    await vi.waitFor(() => expect(container.textContent).toContain('abcdef12'));
    expect(btn.getAttribute('aria-expanded')).toBe('true');
    expect(btn.textContent.trim()).toBe('Recent runs ▴');

    await fireEvent.click(btn);
    await vi.waitFor(() => expect(container.textContent).not.toContain('abcdef12'));
    expect(btn.getAttribute('aria-expanded')).toBe('false');
  });

  it('clicking the job row (not the button) toggles the panel; name link has the expected href', async () => {
    global.fetch = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/runs/active')) return jsonResponse([]);
      if (u.includes('/api/v1/runs?')) return jsonResponse([{ id: 'abcdef123456', status: 'Succeeded', createdAt: '2026-01-01T00:00:00Z' }]);
      if (u.includes('/api/v1/jobs')) {
        return jsonResponse([{ name: 'my job', leaf: 'my job', path: '', updatedAt: '2026-07-01T00:00:00Z' }]);
      }
      return jsonResponse({});
    });
    const { container, getByText, getByRole } = render(JobList);
    await vi.waitFor(() => getByText('my job'));
    expect(getByText('my job').getAttribute('href')).toBe('#/jobs/my%20job');

    const cell = container.querySelector('tbody td.meta');
    await fireEvent.click(cell);
    await vi.waitFor(() => expect(container.textContent).toContain('abcdef12'));
    expect(getByRole('button', { name: 'Recent runs' }).getAttribute('aria-expanded')).toBe('true');
    await fireEvent.click(cell);
    await vi.waitFor(() => expect(container.textContent).not.toContain('abcdef12'));
  });
});

describe('JobList — refresh on active-run change', () => {
  it('re-fetches jobs when an active run finishes, keeping the sort', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      let jobsCalls = 0, activeCalls = 0;
      global.fetch = vi.fn((url) => {
        const u = String(url);
        if (u.includes('/api/v1/runs/active')) {
          return jsonResponse(++activeCalls === 1
            ? [{ id: 'r1', jobName: 'alpha', status: 'Running', createdAt: '2026-01-01T00:00:00Z' }]
            : []);
        }
        if (u.includes('/api/v1/jobs')) {
          jobsCalls++;
          const lastRun = activeCalls < 2
            ? { id: 'r1', status: 'Running', createdAt: '2026-01-01T00:00:00Z', startedAt: '2026-01-01T00:00:00Z' }
            : { id: 'r1', status: 'Succeeded', createdAt: '2026-01-01T00:00:00Z', startedAt: '2026-01-01T00:00:00Z', finishedAt: '2026-01-01T00:01:05Z' };
          return jsonResponse([{ name: 'alpha', leaf: 'alpha', path: '', updatedAt: '2026-07-01T00:00:00Z', lastRun }]);
        }
        return jsonResponse({});
      });
      localStorage.setItem('ucd.joblist.sort', JSON.stringify({ key: 'updated', dir: 'desc' }));
      const { container } = render(JobList);
      await vi.waitFor(() => expect(container.textContent).toContain('Running'));
      expect(container.textContent).not.toContain('1m 05s');

      await vi.advanceTimersByTimeAsync(5000);
      await vi.waitFor(() => expect(container.textContent).toContain('Succeeded'));
      expect(container.textContent).toContain('1m 05s');
      expect(jobsCalls).toBe(2);
      expect(JSON.parse(localStorage.getItem('ucd.joblist.sort'))).toEqual({ key: 'updated', dir: 'desc' });
    } finally {
      vi.useRealTimers();
    }
  });
});
