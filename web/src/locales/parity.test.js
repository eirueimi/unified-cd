import { describe, it, expect } from 'vitest';
import en from './en.json';
import ja from './ja.json';

function flatten(obj, prefix = '', out = {}) {
  for (const [k, v] of Object.entries(obj)) {
    const key = prefix ? prefix + '.' + k : k;
    if (typeof v === 'string') out[key] = v;
    else if (v && typeof v === 'object' && 'other' in v) out[key] = v;
    else if (v && typeof v === 'object') flatten(v, key, out);
    else throw new Error('invalid leaf at ' + key);
  }
  return out;
}

function placeholders(s) {
  return [...s.matchAll(/\{(\w+)\}/g)].map((m) => m[1]).sort().join(',');
}

function leafStrings(v) {
  return typeof v === 'string' ? [v] : Object.values(v);
}

const fen = flatten(en);
const fja = flatten(ja);

describe('locale parity', () => {
  it('has the same key set', () => {
    expect(Object.keys(fja).sort()).toEqual(Object.keys(fen).sort());
  });

  it('has the same placeholders per key', () => {
    for (const key of Object.keys(fen)) {
      const other = (v) => (typeof v === 'string' ? v : v.other);
      expect(placeholders(other(fja[key])), key).toBe(placeholders(other(fen[key])));
      for (const lang of [fen, fja]) {
        const allowed = placeholders(other(lang[key])).split(',');
        for (const form of leafStrings(lang[key])) {
          for (const name of placeholders(form).split(',').filter(Boolean)) {
            expect(allowed, key).toContain(name);
          }
        }
      }
    }
  });

  it('has an other form in every plural object', () => {
    for (const [key, v] of [...Object.entries(fen), ...Object.entries(fja)]) {
      if (typeof v !== 'string') expect(typeof v.other, key).toBe('string');
    }
  });

  it('has every plural category the language needs', () => {
    for (const [lang, flat] of [['en', fen], ['ja', fja]]) {
      const needed = new Intl.PluralRules(lang).resolvedOptions().pluralCategories;
      for (const [key, v] of Object.entries(flat)) {
        if (typeof v === 'string') continue;
        for (const cat of needed) expect(typeof v[cat], `${lang} ${key} ${cat}`).toBe('string');
      }
    }
  });
});
