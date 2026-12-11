import '@testing-library/jest-dom';
import { afterEach, beforeEach } from 'vitest';
import { cleanup } from '@testing-library/svelte';
import { locale } from './lib/i18n.js';

beforeEach(() => {
  locale.set('en');
  document.documentElement.lang = 'en';
});

afterEach(() => {
  cleanup();
  localStorage.clear();
});
