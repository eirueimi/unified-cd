import { describe, it, expect, beforeEach } from 'vitest';
import { locale } from './i18n.js';
import { statusLabel, fmtRelative, fmtTime, matchesFilter, buildJobTree, flattenJobTree, collapseCarriageReturns, folderPaths, compareJobs, loadSort, saveSort, fmtDuration, runDurationMs } from './utils.js';

describe('matchesFilter', () => {
  it('matches on partial match', () => {
    expect(matchesFilter('hello-docker', 'docker')).toBe(true);
  });

  it('matches case-insensitively', () => {
    expect(matchesFilter('Hello-Docker', 'docker')).toBe(true);
    expect(matchesFilter('hello-docker', 'DOCKER')).toBe(true);
  });

  it('an empty query always matches', () => {
    expect(matchesFilter('hello-docker', '')).toBe(true);
  });

  it('returns false when there is no match', () => {
    expect(matchesFilter('hello-docker', 'xyz')).toBe(false);
  });

  it('a null/undefined query always matches', () => {
    expect(matchesFilter('hello-docker', null)).toBe(true);
    expect(matchesFilter('hello-docker', undefined)).toBe(true);
  });
});

const jobs = [
  { name: 'team-a/build', path: 'team-a', leaf: 'build' },
  { name: 'team-a/deploy', path: 'team-a', leaf: 'deploy' },
  { name: 'team-b/edge/test', path: 'team-b/edge', leaf: 'test' },
  { name: 'hello', path: '', leaf: 'hello' },
];

describe('job tree', () => {
  it('flattens folders and root jobs (all expanded)', () => {
    const rows = flattenJobTree(buildJobTree(jobs), new Set(), '');
    const shape = rows.map((r) => r.kind === 'folder' ? `D${r.depth}:${r.name}` : `J${r.depth}:${r.job.leaf}`);
    expect(shape).toEqual([
      'D0:team-a', 'J1:build', 'J1:deploy',
      'D0:team-b', 'D1:edge', 'J2:test',
      'J0:hello',
    ]);
  });

  it('hides collapsed folder children', () => {
    const rows = flattenJobTree(buildJobTree(jobs), new Set(['team-a']), '');
    expect(rows.some((r) => r.kind === 'job' && r.job.leaf === 'build')).toBe(false);
    expect(rows.some((r) => r.kind === 'folder' && r.name === 'team-a')).toBe(true);
  });

  it('filter keeps matches and their ancestor folders, ignoring collapse', () => {
    const rows = flattenJobTree(buildJobTree(jobs), new Set(['team-b', 'team-b/edge']), 'test');
    const shape = rows.map((r) => r.kind === 'folder' ? `D:${r.name}` : `J:${r.job.leaf}`);
    expect(shape).toEqual(['D:team-b', 'D:edge', 'J:test']);
  });
});

describe('collapseCarriageReturns', () => {
  it('keeps the final redraw of \r progress output (git clone style)', () => {
    expect(collapseCarriageReturns('Updating files:  90% (700/773)\rUpdating files: 100% (773/773)\rUpdating files: 100% (773/773), done.'))
      .toBe('Updating files: 100% (773/773), done.');
  });

  it('returns plain lines unchanged', () => {
    expect(collapseCarriageReturns('Cloning into \'src\'...')).toBe('Cloning into \'src\'...');
  });

  it('ignores trailing carriage returns', () => {
    expect(collapseCarriageReturns('50%\r100%\r')).toBe('100%');
  });

  it('passes through empty and null-ish values', () => {
    expect(collapseCarriageReturns('')).toBe('');
    expect(collapseCarriageReturns(undefined)).toBe(undefined);
  });
});

describe('folderPaths', () => {
  it('lists every folder path depth-first, excluding root and leaf jobs', () => {
    const jobs = [
      { name: 'team-a/build', path: 'team-a' },
      { name: 'team-a/edge/x', path: 'team-a/edge' },
      { name: 'top', path: '' },
    ];
    const paths = folderPaths(buildJobTree(jobs));
    expect(paths.sort()).toEqual(['team-a', 'team-a/edge']);
  });

  it('returns an empty array when there are no folders', () => {
    expect(folderPaths(buildJobTree([{ name: 'a', path: '' }]))).toEqual([]);
  });
});

describe('compareJobs / sorted flattenJobTree', () => {
  const jobs = [
    { name: 'a', leaf: 'a', path: '', updatedAt: '2026-01-03T00:00:00Z',
      lastRun: { id: 'r1', status: 'Succeeded', createdAt: '2026-02-01T00:00:00Z', startedAt: '2026-02-01T00:00:00Z', finishedAt: '2026-02-01T00:01:00Z' } },
    { name: 'b', leaf: 'b', path: '', updatedAt: '2026-01-01T00:00:00Z',
      lastRun: { id: 'r2', status: 'Failed', createdAt: '2026-03-01T00:00:00Z', startedAt: '2026-03-01T00:00:00Z', finishedAt: '2026-03-01T00:05:00Z' } },
    { name: 'c', leaf: 'c', path: '', updatedAt: '2026-01-02T00:00:00Z' },
  ];
  const order = (sort, js = jobs, q = '') =>
    flattenJobTree(buildJobTree(js), new Set(), q, sort).filter((r) => r.kind === 'job').map((r) => r.job.name);

  it('defaults to name ascending when sort is omitted', () => {
    expect(flattenJobTree(buildJobTree(jobs), new Set(), '').map((r) => r.job.name)).toEqual(['a', 'b', 'c']);
  });
  it('sorts by name asc and desc', () => {
    expect(order({ key: 'name', dir: 'asc' })).toEqual(['a', 'b', 'c']);
    expect(order({ key: 'name', dir: 'desc' })).toEqual(['c', 'b', 'a']);
  });
  it('sorts by updated', () => {
    expect(order({ key: 'updated', dir: 'asc' })).toEqual(['b', 'c', 'a']);
    expect(order({ key: 'updated', dir: 'desc' })).toEqual(['a', 'c', 'b']);
  });
  it('sorts by lastRun with never-run last in both directions', () => {
    expect(order({ key: 'lastRun', dir: 'asc' })).toEqual(['a', 'b', 'c']);
    expect(order({ key: 'lastRun', dir: 'desc' })).toEqual(['b', 'a', 'c']);
  });
  it('sorts by status with never-run last in both directions', () => {
    expect(order({ key: 'status', dir: 'asc' })).toEqual(['b', 'a', 'c']);
    expect(order({ key: 'status', dir: 'desc' })).toEqual(['a', 'b', 'c']);
  });
  it('status ascending follows Failed, Cancelled, Running, Queued, Pending, Succeeded, never-run', () => {
    const st = (name, status) => ({ name, leaf: name, path: '', lastRun: status && { id: name, status, createdAt: '2026-01-01T00:00:00Z' } });
    const js = [st('n', null), st('s', 'Succeeded'), st('p', 'Pending'), st('q', 'Queued'), st('r', 'Running'), st('x', 'Cancelled'), st('f', 'Failed')];
    expect(order({ key: 'status', dir: 'asc' }, js)).toEqual(['f', 'x', 'r', 'q', 'p', 's', 'n']);
    expect(order({ key: 'status', dir: 'desc' }, js)).toEqual(['s', 'p', 'q', 'r', 'x', 'f', 'n']);
  });
  it('sorts by duration; a Running job (no finishedAt) sorts with never-run', () => {
    const js = [
      ...jobs,
      { name: 'd', leaf: 'd', path: '', lastRun: { id: 'r4', status: 'Running', createdAt: '2026-03-02T00:00:00Z', startedAt: '2026-03-02T00:00:00Z' } },
    ];
    expect(order({ key: 'duration', dir: 'asc' }, js)).toEqual(['a', 'b', 'c', 'd']);
    expect(order({ key: 'duration', dir: 'desc' }, js)).toEqual(['b', 'a', 'c', 'd']);
  });
  it('breaks ties by name ascending', () => {
    const t = '2026-01-01T00:00:00Z';
    const js = ['z', 'm', 'a'].map((n) => ({ name: n, leaf: n, path: '', updatedAt: t }));
    expect(order({ key: 'updated', dir: 'asc' }, js)).toEqual(['a', 'm', 'z']);
    expect(order({ key: 'updated', dir: 'desc' }, js)).toEqual(['a', 'm', 'z']);
  });
  it('keeps folders first and name-ordered under updated desc', () => {
    const js = [
      { name: 'zz', leaf: 'zz', path: '', updatedAt: '2026-05-01T00:00:00Z' },
      { name: 'b/x', leaf: 'x', path: 'b', updatedAt: '2026-01-01T00:00:00Z' },
      { name: 'a/y', leaf: 'y', path: 'a', updatedAt: '2026-09-01T00:00:00Z' },
    ];
    const rows = flattenJobTree(buildJobTree(js), new Set(), '', { key: 'updated', dir: 'desc' });
    expect(rows.map((r) => (r.kind === 'folder' ? 'D:' + r.name : r.job.name))).toEqual(['D:a', 'a/y', 'D:b', 'b/x', 'zz']);
  });
  it('keeps the chosen order for filter matches', () => {
    expect(order({ key: 'lastRun', dir: 'desc' }, jobs, 'b')).toEqual(['b']);
    const js = [...jobs, { name: 'ab', leaf: 'ab', path: '', lastRun: { id: 'r9', status: 'Failed', createdAt: '2026-04-01T00:00:00Z' } }];
    expect(order({ key: 'lastRun', dir: 'desc' }, js, 'b')).toEqual(['ab', 'b']);
  });
});

describe('loadSort / saveSort', () => {
  beforeEach(() => localStorage.clear());
  const def = { key: 'name', dir: 'asc' };
  it('returns the default when unset', () => expect(loadSort()).toEqual(def));
  it('returns the default for bad JSON', () => {
    localStorage.setItem('ucd.joblist.sort', '{bad');
    expect(loadSort()).toEqual(def);
  });
  it('returns the default for unknown key or dir', () => {
    localStorage.setItem('ucd.joblist.sort', '{"key":"nope","dir":"asc"}');
    expect(loadSort()).toEqual(def);
    localStorage.setItem('ucd.joblist.sort', '{"key":"name","dir":"sideways"}');
    expect(loadSort()).toEqual(def);
  });
  it('round-trips a saved choice', () => {
    saveSort({ key: 'status', dir: 'desc' });
    expect(JSON.parse(localStorage.getItem('ucd.joblist.sort'))).toEqual({ key: 'status', dir: 'desc' });
    expect(loadSort()).toEqual({ key: 'status', dir: 'desc' });
  });
});

describe('fmtDuration', () => {
  it('formats compactly', () => {
    expect(fmtDuration(0)).toBe('0s');
    expect(fmtDuration(5000)).toBe('5s');
    expect(fmtDuration(65000)).toBe('1m 05s');
    expect(fmtDuration(3600000 + 120000)).toBe('1h 02m');
    expect(fmtDuration(-1)).toBe('');
    expect(fmtDuration(NaN)).toBe('');
  });
  it('formats in English and Japanese when a language is given', () => {
    expect(fmtDuration(65000, 'en')).toBe('1m 05s');
    expect(fmtDuration(38 * 60000, 'en')).toBe('38m 00s');
    expect(fmtDuration(23000, 'ja')).toBe('23秒');
    expect(fmtDuration(65000, 'ja')).toBe('1分05秒');
    expect(fmtDuration(38 * 60000, 'ja')).toBe('38分00秒');
    expect(fmtDuration(3600000 + 120000, 'ja')).toBe('1時間02分');
  });
});

describe('runDurationMs', () => {
  it('returns null for a missing run or timestamps', () => {
    expect(runDurationMs(null)).toBeNull();
    expect(runDurationMs({})).toBeNull();
    expect(runDurationMs({ startedAt: '2026-01-01T00:00:00Z' })).toBeNull();
    expect(runDurationMs({ finishedAt: '2026-01-01T00:00:00Z' })).toBeNull();
  });
  it('returns null for unparsable timestamps', () => {
    expect(runDurationMs({ startedAt: 'nope', finishedAt: '2026-01-01T00:00:00Z' })).toBeNull();
  });
  it('returns milliseconds for valid timestamps', () => {
    expect(runDurationMs({ startedAt: '2026-01-01T00:00:00Z', finishedAt: '2026-01-01T00:01:05Z' })).toBe(65000);
  });
});

describe('statusLabel', () => {
  it('translates known statuses', () => {
    expect(statusLabel('Succeeded')).toBe('Succeeded');
    locale.set('ja');
    expect(statusLabel('Succeeded')).toBe('成功');
    expect(statusLabel('WaitingApproval')).toBe('承認待ち');
  });
  it('accepts an explicit lang', () => {
    expect(statusLabel('Failed', 'ja')).toBe('失敗');
  });
  it('returns unknown statuses raw', () => {
    locale.set('ja');
    expect(statusLabel('Weird')).toBe('Weird');
  });
});

describe('fmtRelative', () => {
  const ago = (ms) => new Date(Date.now() - ms).toISOString();
  it('formats in en by default', () => {
    expect(fmtRelative(ago(5 * 60000 + 500))).toBe('5m ago');
    expect(fmtRelative(ago(3 * 3600000 + 500))).toBe('3h ago');
    expect(fmtRelative('')).toBe('');
  });
  it('follows the current locale and an explicit lang', () => {
    locale.set('ja');
    expect(fmtRelative(ago(5 * 60000 + 500))).toBe('5分前');
    expect(fmtRelative(ago(2 * 86400000 + 500), 'en')).toBe('2d ago');
  });
});

describe('fmtTime', () => {
  it('formats per locale', () => {
    const ts = '2026-12-11T01:02:03Z';
    const nav = navigator.language.toLowerCase().startsWith('en') ? navigator.language : 'en-US';
    expect(fmtTime(ts, 'en')).toBe(new Date(ts).toLocaleString(nav));
    expect(fmtTime(ts, 'ja')).toBe(new Date(ts).toLocaleString('ja-JP'));
    expect(fmtTime('')).toBe('');
  });
});
