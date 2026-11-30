import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { render, fireEvent } from '@testing-library/svelte';
import { token, serverURL, currentUser } from '../lib/api.js';
import JobRun from './JobRun.svelte';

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
});

// choices-carrying inputs (Layer 3 / Web UI): a job input that carries a
// non-empty `choices` array must render as a <select> dropdown instead of
// the usual text/number input, with a blank placeholder option so an
// optional choices param can represent "unset".
describe('JobRun — choices dropdown for job inputs', () => {
  it('renders a <select> (not a text input) for a string input with choices', async () => {
    const fetchMock = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/jobs/')) {
        return jsonResponse({
          name: 'deploy',
          inputs: [
            { name: 'env', type: 'string', required: true, choices: ['staging', 'prod'] },
          ],
        });
      }
      return jsonResponse({});
    });
    global.fetch = fetchMock;

    const { container } = render(JobRun, { props: { params: { name: 'deploy' } } });

    await vi.waitFor(() => {
      expect(container.querySelector('select')).toBeTruthy();
    });

    // No plain text input for this choices-carrying param.
    expect(container.querySelector('input[type="text"]')).toBeFalsy();

    const select = container.querySelector('select');
    const options = [...select.querySelectorAll('option')];
    // Blank placeholder + one option per choice.
    expect(options.length).toBe(3);
    expect(options[0].value).toBe('');
    expect(options.map((o) => o.value)).toEqual(expect.arrayContaining(['staging', 'prod']));
    expect(options.map((o) => o.textContent)).toEqual(
      expect.arrayContaining(['staging', 'prod']),
    );
  });

  it('sends the selected choice value in the POST body to /api/v1/runs', async () => {
    let capturedBody = null;
    const fetchMock = vi.fn((url, options) => {
      const u = String(url);
      if (u.includes('/api/v1/jobs/')) {
        return jsonResponse({
          name: 'deploy',
          inputs: [
            { name: 'env', type: 'string', required: true, choices: ['staging', 'prod'] },
          ],
        });
      }
      if (u.includes('/api/v1/runs')) {
        capturedBody = JSON.parse(options.body);
        return jsonResponse({ id: 'run-1' });
      }
      return jsonResponse({});
    });
    global.fetch = fetchMock;

    const { container } = render(JobRun, { props: { params: { name: 'deploy' } } });

    await vi.waitFor(() => {
      expect(container.querySelector('select')).toBeTruthy();
    });

    const select = container.querySelector('select');
    await fireEvent.change(select, { target: { value: 'prod' } });

    // AuthSetup also renders a "button.btn" ("Save"), so find the Run button
    // by its label rather than assuming it's the only/first .btn on the page.
    const button = [...container.querySelectorAll('button.btn')].find((b) =>
      b.textContent.includes('Run'),
    );
    await fireEvent.click(button);

    await vi.waitFor(() => {
      expect(capturedBody).toBeTruthy();
    });
    expect(capturedBody).toEqual({ jobName: 'deploy', params: { env: 'prod' } });
  });

  it('pre-selects the default option when the input carries both default and choices', async () => {
    const fetchMock = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/jobs/')) {
        return jsonResponse({
          name: 'deploy',
          inputs: [
            {
              name: 'env',
              type: 'string',
              required: false,
              default: 'staging',
              choices: ['staging', 'prod'],
            },
          ],
        });
      }
      return jsonResponse({});
    });
    global.fetch = fetchMock;

    const { container } = render(JobRun, { props: { params: { name: 'deploy' } } });

    await vi.waitFor(() => {
      expect(container.querySelector('select')).toBeTruthy();
    });

    const select = container.querySelector('select');
    expect(select.value).toBe('staging');
  });

  it('still renders a plain text/number/checkbox input for params without choices (regression)', async () => {
    const fetchMock = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/jobs/')) {
        return jsonResponse({
          name: 'deploy',
          inputs: [
            { name: 'name', type: 'string', required: false },
            { name: 'count', type: 'int', required: false, default: 3 },
            { name: 'force', type: 'bool', required: false, default: false },
          ],
        });
      }
      return jsonResponse({});
    });
    global.fetch = fetchMock;

    const { container } = render(JobRun, { props: { params: { name: 'deploy' } } });

    await vi.waitFor(() => {
      expect(container.querySelector('input[type="text"]')).toBeTruthy();
    });
    expect(container.querySelector('input[type="number"]')).toBeTruthy();
    expect(container.querySelector('input[type="checkbox"]')).toBeTruthy();
    expect(container.querySelector('select')).toBeFalsy();
  });

  it('leaves the Run button enabled when an optional choices input is left on the blank placeholder', async () => {
    const fetchMock = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/jobs/')) {
        return jsonResponse({
          name: 'deploy',
          inputs: [
            { name: 'env', type: 'string', required: false, choices: ['staging', 'prod'] },
          ],
        });
      }
      return jsonResponse({});
    });
    global.fetch = fetchMock;

    const { container } = render(JobRun, { props: { params: { name: 'deploy' } } });

    await vi.waitFor(() => {
      expect(container.querySelector('select')).toBeTruthy();
    });

    const button = [...container.querySelectorAll('button.btn')].find((b) =>
      b.textContent.includes('Run'),
    );
    expect(button.disabled).toBe(false);
  });
});

describe('JobRun — permission-aware submit', () => {
  const origFetch = global.fetch;
  afterEach(() => {
    currentUser.set(null);
    global.fetch = origFetch;
  });

  it('disables Run without run.trigger on the job and names the permission', async () => {
    currentUser.set({ email: 'a@example.com', permissions: { global: [], folders: { 'team-a': ['job.read'] } } });
    global.fetch = vi.fn(() => jsonResponse({ name: 'team-a/deploy', inputs: [] }));
    const { container } = render(JobRun, { props: { params: { name: 'team-a/deploy' } } });
    await vi.waitFor(() => expect(container.querySelector('button.btn')).toBeTruthy());
    const btn = container.querySelector('button.btn');
    expect(btn.disabled).toBe(true);
    expect(btn.title).toBe('requires run.trigger on team-a/deploy');
  });

  it('enables Run with run.trigger on the job folder', async () => {
    currentUser.set({ email: 'a@example.com', permissions: { global: [], folders: { 'team-a': ['run.trigger'] } } });
    global.fetch = vi.fn(() => jsonResponse({ name: 'team-a/deploy', inputs: [] }));
    const { container } = render(JobRun, { props: { params: { name: 'team-a/deploy' } } });
    await vi.waitFor(() => expect(container.querySelector('button.btn')).toBeTruthy());
    expect(container.querySelector('button.btn').disabled).toBe(false);
  });
});

// "Edit & rerun": /jobs/:name/run?from=<runId> prefills the form from an
// earlier run's params, matched against the job's CURRENT inputs.
describe('JobRun — prefill from a previous run (?from=)', () => {
  const inputs = [
    { name: 'env', type: 'string', required: true, default: 'staging', choices: ['staging', 'prod'] },
    { name: 'tag', type: 'string', default: 'latest' },
    { name: 'count', type: 'int', default: 1 },
    { name: 'verbose', type: 'bool', default: false },
    { name: 'fresh', type: 'string', default: 'new-default' },
  ];

  function mockApi({ runBody, runFails = false, jobInputs = inputs }) {
    global.fetch = vi.fn((url) => {
      const u = String(url);
      if (u.includes('/api/v1/jobs/')) return jsonResponse({ name: 'deploy', inputs: jobInputs });
      if (u.includes('/api/v1/runs/run-9abcdef')) {
        if (runFails) return Promise.resolve({ ok: false, status: 404, text: async () => 'not found', json: async () => ({}) });
        return jsonResponse(runBody);
      }
      return jsonResponse({});
    });
  }

  async function renderFrom() {
    window.location.hash = '#/jobs/deploy/run?from=run-9abcdef';
    // svelte-spa-router updates its stores on the (async) hashchange event.
    await new Promise((res) => setTimeout(res, 20));
    const r = render(JobRun, { props: { params: { name: 'deploy' } } });
    await vi.waitFor(() => expect(r.container.querySelector('.loading')).toBeFalsy());
    return r;
  }

  afterEach(async () => {
    window.location.hash = '';
    await new Promise((res) => setTimeout(res, 20));
  });

  it('prefills from run params, drops stale params, defaults new inputs, normalises bools', async () => {
    mockApi({
      runBody: {
        id: 'run-9abcdef',
        jobName: 'deploy',
        params: { env: 'prod', tag: 'v1', count: '5', verbose: 'true', removed: 'x' },
      },
    });
    const { container } = await renderFrom();
    await vi.waitFor(() => expect(container.querySelector('select').value).toBe('prod'));
    const texts = [...container.querySelectorAll('input[type="text"]')].map((i) => i.value);
    expect(texts).toEqual(['v1', 'new-default']);
    expect(container.querySelector('input[type="number"]').value).toBe('5');
    expect(container.querySelector('input[type="checkbox"]').checked).toBe(true);
    expect(container.textContent).not.toContain('removed');
    expect(container.textContent).toContain('Prefilled from run');
    expect(container.querySelector('a[href="#/runs/run-9abcdef"]')).toBeTruthy();
  });

  it('normalises typed boolean params', async () => {
    mockApi({ runBody: { id: 'run-9abcdef', jobName: 'deploy', params: { verbose: true } } });
    const { container } = await renderFrom();
    await vi.waitFor(() => expect(container.querySelector('input[type="checkbox"]').checked).toBe(true));
  });

  it('falls back to the default when the old choice is no longer valid', async () => {
    mockApi({ runBody: { id: 'run-9abcdef', jobName: 'deploy', params: { env: 'qa' } } });
    const { container } = await renderFrom();
    expect(container.querySelector('select').value).toBe('staging');
  });

  it('uses defaults and shows a notice when the run fetch fails', async () => {
    mockApi({ runFails: true });
    const { container } = await renderFrom();
    expect(container.querySelector('select').value).toBe('staging');
    expect(container.querySelector('input[type="number"]').value).toBe('1');
    expect(container.textContent).toContain('Could not load run');
    expect(container.textContent).not.toContain('Prefilled from run');
  });

  it('uses defaults and shows a notice when the run belongs to another job', async () => {
    mockApi({ runBody: { id: 'run-9abcdef', jobName: 'other', params: { env: 'prod' } } });
    const { container } = await renderFrom();
    expect(container.querySelector('select').value).toBe('staging');
    expect(container.textContent).toContain('different job');
  });

  it('submits the prefilled values', async () => {
    mockApi({ runBody: { id: 'run-9abcdef', jobName: 'deploy', params: { env: 'prod', tag: 'v1' } } });
    const { container, getByText } = await renderFrom();
    await vi.waitFor(() => expect(container.querySelector('select').value).toBe('prod'));
    let body = null;
    const prev = global.fetch;
    global.fetch = vi.fn((url, opts) => {
      if (opts?.method === 'POST') {
        body = JSON.parse(opts.body);
        return jsonResponse({ id: 'run-new' });
      }
      return prev(url, opts);
    });
    await fireEvent.click(getByText('▶ Run', { selector: 'button' }));
    await vi.waitFor(() => expect(body).toBeTruthy());
    expect(body.params).toMatchObject({ env: 'prod', tag: 'v1', count: '1', fresh: 'new-default' });
  });

  it('resets to defaults when the querystring is dropped on the same page', async () => {
    mockApi({ runBody: { id: 'run-9abcdef', jobName: 'deploy', params: { env: 'prod' } } });
    const { container } = await renderFrom();
    await vi.waitFor(() => expect(container.querySelector('select').value).toBe('prod'));
    window.location.hash = '#/jobs/deploy/run';
    await vi.waitFor(() => expect(container.querySelector('select').value).toBe('staging'));
    expect(container.textContent).not.toContain('Prefilled from run');
  });
});
