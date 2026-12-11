import { describe, it, expect } from 'vitest';
import { readdirSync, readFileSync } from 'node:fs';
import { join, relative, sep } from 'node:path';
import en from './en.json';
import ja from './ja.json';

// Guard: every translation key referenced from code must exist in en.json
// (and ja.json), so a typo can never put a raw key on the screen. Two scans:
//  1. the first argument of $t(...), translate(...), translateIn(lang, ...);
//  2. any other string literal shaped like a key under a top-level namespace
//     of en.json, which covers key-holding data such as
//     { key: 'x.y' }, labelKey: 'x.y' and ApiError keys.
// Keys built at runtime are listed in DYNAMIC below with the full set they
// can produce.

const SRC = join(__dirname, '..');
const NAMESPACES = new Set(Object.keys(en));

// Keys built from a template or concatenation. Each entry lists every key the
// code can produce, so the check still covers them.
const DYNAMIC = {
  // statusLabel() in lib/utils.js: 'status.' + one of KNOWN_STATUSES.
  'status.*': () => knownStatuses().map((s) => 'status.' + s),
};

function knownStatuses() {
  const src = readFileSync(join(SRC, 'lib', 'utils.js'), 'utf8');
  const m = src.match(/const KNOWN_STATUSES = \[([^\]]*)\]/);
  if (!m) throw new Error('KNOWN_STATUSES not found in lib/utils.js');
  return [...m[1].matchAll(/'([^']+)'/g)].map((x) => x[1]);
}

function walk(dir, out = []) {
  for (const name of readdirSync(dir, { withFileTypes: true })) {
    const p = join(dir, name.name);
    if (name.isDirectory()) walk(p, out);
    else if (/\.(svelte|js)$/.test(name.name) && !/\.test\.js$/.test(name.name)) out.push(p);
  }
  return out;
}

const CALL = /(?:\$t|translate|translateIn)\(\s*(?:[A-Za-z_$][\w$]*\s*,\s*)?(['"])([^'"]+)\1\s*[,)]/g;
const LITERAL = /(['"])([a-z][A-Za-z0-9]*(?:\.[A-Za-z0-9_]+)+)\1/g;

// extractKeys returns the candidate translation keys referenced in source text.
export function extractKeys(src) {
  const keys = new Set();
  const calls = [...src.matchAll(CALL)];
  for (const m of calls) {
    // translateIn(lang, 'key') has a leading identifier argument; $t('key') and
    // translate('key') do not. The optional group above handles both.
    keys.add(m[2]);
  }
  for (const m of src.matchAll(LITERAL)) {
    if (NAMESPACES.has(m[2].split('.')[0])) keys.add(m[2]);
  }
  return keys;
}

function resolves(messages, key) {
  let node = messages;
  for (const part of key.split('.')) {
    if (node === null || typeof node !== 'object' || !(part in node)) return false;
    node = node[part];
  }
  return typeof node === 'string' || (node !== null && typeof node === 'object' && typeof node.other === 'string');
}

describe('extractKeys', () => {
  it('finds keys in calls and key-holding literals', () => {
    const src = `{$t('a.b')} translate("c.d", {x}) translateIn(lang, 'e.f') { key: 'common.loading' } labelKey: "runDetail.rerun"`;
    expect([...extractKeys(src)].sort()).toEqual(['a.b', 'c.d', 'common.loading', 'e.f', 'runDetail.rerun']);
  });

  it('ignores unrelated dotted strings', () => {
    expect([...extractKeys(`const f = 'podtemplate.yaml'; localStorage.getItem('ucd.locale')`)]).toEqual([]);
  });
});

describe('translation keys used in code', () => {
  const used = new Map(); // key -> first file
  for (const file of walk(SRC)) {
    for (const key of extractKeys(readFileSync(file, 'utf8'))) {
      if (!used.has(key)) used.set(key, relative(SRC, file).split(sep).join('/'));
    }
  }
  for (const make of Object.values(DYNAMIC)) {
    for (const key of make()) if (!used.has(key)) used.set(key, '(dynamic)');
  }

  it('finds a plausible number of keys', () => {
    expect(used.size).toBeGreaterThan(100);
  });

  it('exist in en.json', () => {
    const missing = [...used].filter(([k]) => !resolves(en, k)).map(([k, f]) => `${k} (${f})`);
    expect(missing).toEqual([]);
  });

  it('has no unused keys in en.json', () => {
    const flat = [];
    (function walkMsgs(node, prefix) {
      for (const [k, v] of Object.entries(node)) {
        const key = prefix ? prefix + '.' + k : k;
        if (typeof v === 'string' || 'other' in v) flat.push(key);
        else walkMsgs(v, key);
      }
    })(en, '');
    expect(flat.filter((k) => !used.has(k))).toEqual([]);
  });

  it('exist in ja.json', () => {
    const missing = [...used].filter(([k]) => !resolves(ja, k)).map(([k, f]) => `${k} (${f})`);
    expect(missing).toEqual([]);
  });
});
