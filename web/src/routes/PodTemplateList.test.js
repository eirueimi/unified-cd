import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { render, waitFor } from '@testing-library/svelte';
import { token, serverURL, currentUser } from '../lib/api.js';
import PodTemplateList from './PodTemplateList.svelte';

function jsonResponse(body) {
  return Promise.resolve({ ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) });
}

const templates = [
  {
    name: 'build',
    class: 'portable',
    spec: { template: { containers: [{ name: 'sidecar' }, { name: 'job' }] } },
    updatedAt: '2026-12-01T00:00:00Z',
  },
  {
    name: 'deploy',
    class: 'kubernetes-only',
    reason: 'podTemplate "deploy" sets serviceAccountName',
    spec: { template: { serviceAccountName: 'deployer', containers: [{ name: 'job' }] } },
    updatedAt: '2026-12-02T00:00:00Z',
  },
];

describe('PodTemplateList', () => {
  const origFetch = global.fetch;
  beforeEach(() => {
    token.set('');
    serverURL.set('http://localhost:8080');
    currentUser.set({ email: 'a@example.com', permissions: { global: ['podtemplate.read'], folders: {} } });
  });
  afterEach(() => {
    currentUser.set(null);
    global.fetch = origFetch;
  });

  it('renders a row per template with class, reason, containers and service account', async () => {
    global.fetch = vi.fn(() => jsonResponse(templates));
    const { findByText, getByText, container } = render(PodTemplateList);
    await findByText('build');
    const build = getByText('build').closest('tr');
    expect(build.textContent).toContain('Portable');
    expect(build.querySelector('td[data-label="Containers"]').textContent.trim()).toBe('job, sidecar');
    expect(build.querySelector('td[data-label="Service account"]').textContent.trim()).toBe('—');
    const deploy = getByText('deploy').closest('tr');
    expect(deploy.textContent).toContain('Kubernetes-only');
    expect(deploy.textContent).toContain('podTemplate "deploy" sets serviceAccountName');
    expect(deploy.querySelector('td[data-label="Service account"]').textContent.trim()).toBe('deployer');
    expect(container.querySelectorAll('tbody tr').length).toBe(2);
  });

  it('shows the empty state for an empty list', async () => {
    global.fetch = vi.fn(() => jsonResponse([]));
    const { findByText } = render(PodTemplateList);
    expect(await findByText('No pod templates. Apply one with unified-cli apply -f podtemplate.yaml.')).toBeTruthy();
  });

  it('shows the error banner when the fetch fails', async () => {
    global.fetch = vi.fn(() => Promise.resolve({ ok: false, status: 500, json: async () => ({ error: 'boom' }), text: async () => 'boom' }));
    const { container, queryByText } = render(PodTemplateList);
    await waitFor(() => expect(container.querySelector('.error')).toBeTruthy());
    expect(queryByText(/No pod templates/)).toBeNull();
    expect(container.querySelector('table')).toBeNull();
  });
});
