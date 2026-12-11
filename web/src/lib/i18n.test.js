import { describe, it, expect, vi, afterEach, beforeEach } from 'vitest';
import { get } from 'svelte/store';

// The shared test setup imports i18n.js before this file's mocks register, so
// load a fresh copy of the module (and its own locale store) here.
vi.resetModules();

vi.mock('../locales/en.json', async (orig) => {
  const m = await orig();
  return { default: { ...m.default, test: { items: { one: '{count} item', other: '{count} items' }, enOnly: 'English only' } } };
});
vi.mock('../locales/ja.json', async (orig) => {
  const m = await orig();
  return { default: { ...m.default, test: { items: { other: '{count}件' } } } };
});

const { locale, t, translate, initLocale, setLocale, SUPPORTED } = await import('./i18n.js');

beforeEach(() => locale.set('en'));

function setLangs(langs) {
  vi.spyOn(navigator, 'languages', 'get').mockReturnValue(langs);
}

afterEach(() => {
  vi.restoreAllMocks();
  document.documentElement.removeAttribute('lang');
});

describe('translate', () => {
  it('exports the supported locales', () => {
    expect(SUPPORTED).toEqual(['en', 'ja']);
  });

  it('interpolates params', () => {
    expect(translate('time.minutesAgo', { count: 5 })).toBe('5m ago');
  });

  it('keeps the placeholder when a param is missing', () => {
    expect(translate('time.minutesAgo')).toBe('{count}m ago');
    expect(translate('time.minutesAgo', {})).toBe('{count}m ago');
  });

  it('chooses plural forms in en', () => {
    expect(translate('test.items', { count: 0 })).toBe('0 items');
    expect(translate('test.items', { count: 1 })).toBe('1 item');
    expect(translate('test.items', { count: 2 })).toBe('2 items');
  });

  it('uses other for ja plurals', () => {
    locale.set('ja');
    expect(translate('test.items', { count: 1 })).toBe('1件');
  });

  it('falls back to en for a key missing in ja', () => {
    locale.set('ja');
    expect(translate('test.enOnly')).toBe('English only');
  });

  it('returns the key when missing everywhere', () => {
    expect(translate('no.such.key')).toBe('no.such.key');
    expect(translate('app')).toBe('app');
  });

  it('exposes a derived store that follows the locale', () => {
    expect(get(t)('status.Succeeded')).toBe('Succeeded');
    locale.set('ja');
    expect(get(t)('status.Succeeded')).toBe('成功');
  });
});

describe('initLocale / setLocale', () => {
  it('uses a stored valid value', () => {
    localStorage.setItem('ucd.locale', 'ja');
    setLangs(['en-US']);
    initLocale();
    expect(get(locale)).toBe('ja');
    expect(document.documentElement.lang).toBe('ja');
  });

  it('ignores an invalid stored value and uses the browser rule', () => {
    localStorage.setItem('ucd.locale', 'fr');
    setLangs(['ja-JP']);
    expect(() => initLocale()).not.toThrow();
    expect(get(locale)).toBe('ja');
  });

  it('picks ja when ja precedes en, without persisting', () => {
    setLangs(['ja-JP', 'en']);
    initLocale();
    expect(get(locale)).toBe('ja');
    expect(localStorage.getItem('ucd.locale')).toBeNull();
  });

  it('picks en when en precedes ja', () => {
    setLangs(['en-US', 'ja']);
    initLocale();
    expect(get(locale)).toBe('en');
  });

  it('setLocale stores the value and sets the html lang', () => {
    setLocale('ja');
    expect(localStorage.getItem('ucd.locale')).toBe('ja');
    expect(document.documentElement.lang).toBe('ja');
    expect(get(locale)).toBe('ja');
  });

  it('setLocale ignores unsupported values', () => {
    setLocale('fr');
    expect(get(locale)).toBe('en');
  });
});
