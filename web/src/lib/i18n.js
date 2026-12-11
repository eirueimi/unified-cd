import { writable, derived, get } from 'svelte/store';
import en from '../locales/en.json';
import ja from '../locales/ja.json';

export const SUPPORTED = ['en', 'ja'];
const STORAGE_KEY = 'ucd.locale';
const MESSAGES = { en, ja };

export const locale = writable('en');

function readStored() {
  try {
    const v = localStorage.getItem(STORAGE_KEY);
    return SUPPORTED.includes(v) ? v : null;
  } catch {
    return null;
  }
}

function saveLocale(lang) {
  try {
    localStorage.setItem(STORAGE_KEY, lang);
  } catch {
    // localStorage unavailable (private mode, etc.); continue without persisting.
  }
}

// Pick the first-visit language: ja if a ja* tag precedes any en* tag.
function browserLocale() {
  if (typeof navigator === 'undefined') return 'en';
  const langs = navigator.languages && navigator.languages.length ? navigator.languages : [navigator.language];
  for (const tag of langs) {
    const base = String(tag || '').toLowerCase().split('-')[0];
    if (base === 'ja') return 'ja';
    if (base === 'en') return 'en';
  }
  return 'en';
}

function applyLang(lang) {
  if (typeof document !== 'undefined') document.documentElement.lang = lang;
}

export function initLocale() {
  let lang = readStored();
  if (lang === null) {
    // Derived from the browser; persisted only on an explicit setLocale().
    lang = browserLocale();
  }
  locale.set(lang);
  applyLang(lang);
}

export function setLocale(lang) {
  if (!SUPPORTED.includes(lang)) return;
  locale.set(lang);
  saveLocale(lang);
  applyLang(lang);
}

function lookup(lang, key) {
  let node = MESSAGES[lang];
  for (const part of key.split('.')) {
    if (node === null || typeof node !== 'object' || !(part in node)) return undefined;
    node = node[part];
  }
  return node;
}

function resolve(lang, key, params) {
  const node = lookup(lang, key);
  if (typeof node === 'string') return node;
  if (node !== null && typeof node === 'object' && typeof node.other === 'string') {
    let form = 'other';
    if (params && typeof params.count === 'number') {
      try {
        form = new Intl.PluralRules(lang).select(params.count);
      } catch {
        form = 'other';
      }
    }
    return typeof node[form] === 'string' ? node[form] : node.other;
  }
  return undefined;
}

function interpolate(msg, params) {
  if (!params) return msg;
  return msg.replace(/\{(\w+)\}/g, (m, name) =>
    Object.prototype.hasOwnProperty.call(params, name) && params[name] != null ? String(params[name]) : m,
  );
}

export function translateIn(lang, key, params) {
  const msg = resolve(lang, key, params) ?? resolve('en', key, params);
  return msg === undefined ? key : interpolate(msg, params);
}

export const t = derived(locale, ($locale) => (key, params) => translateIn($locale, key, params));

export function translate(key, params) {
  return translateIn(get(locale), key, params);
}
