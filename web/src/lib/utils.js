import { get } from 'svelte/store';
import { locale, translateIn } from './i18n.js';
export function statusBadge(status) {
  const map = { Succeeded: 'badge-success', Running: 'badge-running', Failed: 'badge-failed', Pending: 'badge-pending', Queued: 'badge-queued', Cancelled: 'badge-cancelled' };
  return 'badge ' + (map[status] || 'badge-pending');
}
// English uses the browser's own English locale (e.g. en-GB) when it has one.
function dateLocale(lang) {
  if (lang === 'ja') return 'ja-JP';
  const nav = typeof navigator !== 'undefined' ? navigator.language : '';
  return nav && nav.toLowerCase().startsWith('en') ? nav : 'en-US';
}

export function fmtTime(ts, lang = get(locale)) {
  if (!ts) return '';
  return new Date(ts).toLocaleString(dateLocale(lang));
}
export function fmtRelative(ts, lang = get(locale)) {
  if (!ts) return '';
  const diff = Date.now() - new Date(ts).getTime();
  const s = Math.floor(diff / 1000);
  const tr = (key, count) => translateIn(lang, key, { count });
  if (s < 60) return tr('time.secondsAgo', s);
  if (s < 3600) return tr('time.minutesAgo', Math.floor(s / 60));
  if (s < 86400) return tr('time.hoursAgo', Math.floor(s / 3600));
  return tr('time.daysAgo', Math.floor(s / 86400));
}

const KNOWN_STATUSES = ['Pending', 'Queued', 'Running', 'Succeeded', 'Failed', 'Cancelled', 'Skipped', 'WaitingApproval'];
// statusLabel returns the translated display label for a run/step status.
// The status value itself (and statusBadge classes) stay English.
export function statusLabel(status, lang = get(locale)) {
  return KNOWN_STATUSES.includes(status) ? translateIn(lang, 'status.' + status) : status;
}
// Git and similar tools redraw progress in place with carriage returns
// ("50%\r60%\r100%, done."), so a whole progress sequence arrives as one
// stored log line. A terminal would show only the final redraw; approximate
// that by keeping the text after the last \r (trailing \r stripped).
export function collapseCarriageReturns(line) {
  if (!line || !line.includes('\r')) return line;
  const parts = line.replace(/\r+$/, '').split('\r');
  return parts[parts.length - 1];
}
export function matchesFilter(name, query) {
  if (!query) return true;
  return name.toLowerCase().includes(query.toLowerCase());
}

// buildJobTree groups a flat job list into a nested folder tree keyed by the
// job's `path`. Root-level jobs (empty path) attach to the returned root node.
export function buildJobTree(jobs) {
  const root = { name: '', path: '', folders: new Map(), jobs: [] };
  for (const j of jobs) {
    const segs = j.path ? j.path.split('/') : [];
    let node = root, acc = '';
    for (const seg of segs) {
      acc = acc ? acc + '/' + seg : seg;
      if (!node.folders.has(seg)) node.folders.set(seg, { name: seg, path: acc, folders: new Map(), jobs: [] });
      node = node.folders.get(seg);
    }
    node.jobs.push(j);
  }
  return root;
}

// flattenJobTree produces ordered display rows. Folders come before their
// sibling jobs and are always sorted by name; jobs follow `sort`
// ({key, dir}, default name ascending). A folder is open when the query is
// non-empty (search auto-expands) or its path is not in `collapsed`. With a
// query, only matching jobs and their ancestor folders are emitted.
export function flattenJobTree(root, collapsed, query, sort) {
  const rows = [];
  const q = (query || '').toLowerCase();
  const jobMatches = (j) => !q || j.name.toLowerCase().includes(q);
  const folderHasMatch = (node) =>
    node.jobs.some(jobMatches) || [...node.folders.values()].some(folderHasMatch);
  function walk(node, depth) {
    for (const name of [...node.folders.keys()].sort()) {
      const f = node.folders.get(name);
      if (q && !folderHasMatch(f)) continue;
      rows.push({ kind: 'folder', name, path: f.path, depth });
      const open = q ? true : !collapsed.has(f.path);
      if (open) walk(f, depth + 1);
    }
    for (const j of [...node.jobs].filter(jobMatches).sort((a, b) => compareJobs(a, b, sort))) {
      rows.push({ kind: 'job', job: j, depth });
    }
  }
  walk(root, 0);
  return rows;
}

// folderPaths lists every folder path in the tree, depth-first. Used to seed
// the initial collapsed set so folders default to collapsed.
export function folderPaths(root) {
  const paths = [];
  function walk(node) {
    for (const f of node.folders.values()) {
      paths.push(f.path);
      walk(f);
    }
  }
  walk(root);
  return paths;
}

export const SORT_KEYS = ['name', 'updated', 'lastRun', 'status', 'duration'];
const DEFAULT_SORT = { key: 'name', dir: 'asc' };
// Ascending status order; descending reverses it. Never-run jobs always last.
const STATUS_ORDER = ['Failed', 'Cancelled', 'Running', 'Queued', 'Pending', 'Succeeded'];

function timeOf(ts) {
  const t = ts ? new Date(ts).getTime() : NaN;
  return Number.isNaN(t) ? null : t;
}

// runDurationMs returns finishedAt - startedAt in ms for a run, or null when
// either timestamp is missing or unparsable.
export function runDurationMs(run) {
  const s = run && timeOf(run.startedAt), f = run && timeOf(run.finishedAt);
  return s == null || f == null ? null : f - s;
}

// sortValue returns a number for the key, or null when the job has no value
// (never run, no finished run). Null values sort after all others.
function sortValue(job, key) {
  const r = job.lastRun;
  switch (key) {
    case 'updated': return timeOf(job.updatedAt);
    case 'lastRun': return r ? timeOf(r.createdAt) : null;
    case 'status': {
      if (!r) return null;
      const i = STATUS_ORDER.indexOf(r.status);
      return i < 0 ? STATUS_ORDER.length : i;
    }
    case 'duration': return runDurationMs(r);
    default: return null;
  }
}

// compareJobs orders two jobs by sort = {key, dir}. Jobs without a value for
// the key come last in both directions; ties break by name ascending.
export function compareJobs(a, b, sort) {
  const { key, dir } = sort || DEFAULT_SORT;
  const sign = dir === 'desc' ? -1 : 1;
  if (key !== 'name') {
    const av = sortValue(a, key), bv = sortValue(b, key);
    if (av == null && bv != null) return 1;
    if (av != null && bv == null) return -1;
    if (av != null && av !== bv) return (av - bv) * sign;
    return a.name.localeCompare(b.name);
  }
  return a.name.localeCompare(b.name) * sign;
}

const SORT_STORAGE_KEY = 'ucd.joblist.sort';
export function loadSort() {
  try {
    const v = JSON.parse(localStorage.getItem(SORT_STORAGE_KEY));
    if (v && SORT_KEYS.includes(v.key) && (v.dir === 'asc' || v.dir === 'desc')) {
      return { key: v.key, dir: v.dir };
    }
  } catch { /* fall through to default */ }
  return { ...DEFAULT_SORT };
}
export function saveSort(sort) {
  try { localStorage.setItem(SORT_STORAGE_KEY, JSON.stringify({ key: sort.key, dir: sort.dir })); } catch { /* ignore */ }
}

// fmtDuration renders milliseconds compactly: 5s, 1m 05s, 1h 02m.
export function fmtDuration(ms, lang = get(locale)) {
  if (typeof ms !== 'number' || !Number.isFinite(ms) || ms < 0) return '';
  const pad = (n) => String(n).padStart(2, '0');
  const s = Math.floor(ms / 1000);
  if (s < 60) return translateIn(lang, 'time.durationS', { s });
  const m = Math.floor(s / 60);
  if (m < 60) return translateIn(lang, 'time.durationMS', { m, s: pad(s % 60) });
  return translateIn(lang, 'time.durationHM', { h: Math.floor(m / 60), m: pad(m % 60) });
}
