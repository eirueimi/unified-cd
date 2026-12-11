import { describe, it, expect } from 'vitest';
import cases from './authz-cases.json';
import { can, canAnywhere, allows, requiresText } from './authz.js';

describe('can() fixture (shared with the Go test)', () => {
  it.each(cases)('$name', (c) => {
    expect(can(c.grants, c.permission, c.job)).toBe(c.want);
  });
});

describe('canAnywhere', () => {
  it('sees folder-only grants', () => {
    const g = { global: [], folders: { 'team-a': ['run.trigger'] } };
    expect(canAnywhere(g, 'run.trigger')).toBe(true);
    expect(canAnywhere(g, 'secret.write')).toBe(false);
  });
});

it('allows() is permissive only while grants are unknown', () => {
  expect(allows(null, 'secret.write')).toBe(true);
  expect(allows(undefined, 'secret.write', 'a/b')).toBe(true);
  expect(allows({ global: [], folders: {} }, 'secret.write')).toBe(false);
  const g = { global: [], folders: { 'team-a': ['run.trigger'] } };
  expect(allows(g, 'run.trigger')).toBe(true);
  expect(allows(g, 'run.trigger', 'team-a/x')).toBe(true);
  expect(allows(g, 'run.trigger', 'team-b/x')).toBe(false);
});

it('requiresText', () => {
  expect(requiresText('run.approve', 'team-a/prod/deploy')).toBe('requires run.approve on team-a/prod/deploy');
  expect(requiresText('secret.write')).toBe('requires secret.write');
});

it('requiresText follows an explicit language argument', () => {
  expect(requiresText('run.trigger', 'a/b', 'en')).toBe('requires run.trigger on a/b');
  expect(requiresText('run.trigger', 'a/b', 'ja')).not.toBe('requires run.trigger on a/b');
  expect(requiresText('secret.write', undefined, 'ja')).toContain('secret.write');
});

it('requiresText keeps the permission and job name verbatim in ja', async () => {
  const { locale } = await import('./i18n.js');
  locale.set('ja');
  const text = requiresText('run.trigger', 'a/b');
  expect(text).toContain('run.trigger');
  expect(text).toContain('a/b');
  expect(text).not.toBe('requires run.trigger on a/b');
  expect(requiresText('secret.write')).toContain('secret.write');
  locale.set('en');
});
