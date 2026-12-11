import { describe, it, expect } from 'vitest';
import { readdirSync, readFileSync, statSync } from 'node:fs';
import { join, relative, sep } from 'node:path';

// Guard: user-visible text must go through the i18n layer. This scanner flags
// hard-coded English in Svelte markup (text nodes and placeholder/title/aria-label
// attributes) and in confirm()/alert()/prompt()/document.title arguments.

// Exact strings that may stay untranslated in markup. Keep this list small.
const ALLOWED = new Set([
  'unified-cd', // product name
  '/webhook/', // URL path prefix shown before the webhook name
  'SSE', // protocol name
  'OS', // technical column header
  'ID', // technical column header
  'YAML', // format name
  '.tar.gz', // file extension
]);

// Exact-match internal tokens thrown as errors that never reach the screen.
const ALLOWED_THROWN = new Set([
  'sso-redirect', // sentinel for a browser redirect to the IdP; callers swallow it
]);

const ATTRS = ['placeholder', 'title', 'aria-label'];

// blankBraces replaces every balanced {...} expression with spaces so that
// only static markup remains. Strings inside expressions are honoured.
function blankBraces(src) {
  let out = '';
  let depth = 0;
  let quote = null;
  for (let i = 0; i < src.length; i++) {
    const c = src[i];
    if (depth === 0) {
      if (c === '{') {
        depth = 1;
        out += ' ';
      } else out += c;
      continue;
    }
    if (quote) {
      if (c === '\\') i++;
      else if (c === quote) quote = null;
    } else if (c === '"' || c === "'" || c === '`') quote = c;
    else if (c === '{') depth++;
    else if (c === '}') depth--;
    out += c === '\n' ? '\n' : ' ';
  }
  return out;
}

function hasLetters(s) {
  return /[A-Za-z]/.test(s);
}

function stripAllowed(s) {
  const trimmed = s.replace(/&[a-z]+;|&#\d+;/gi, ' ').trim();
  return ALLOWED.has(trimmed) ? '' : trimmed;
}

export function findMarkupLiterals(source) {
  let src = source
    .replace(/<!--[\s\S]*?-->/g, (m) => m.replace(/[^\n]/g, ' '))
    .replace(/<script[\s\S]*?<\/script>/g, (m) => m.replace(/[^\n]/g, ' '))
    .replace(/<style[\s\S]*?<\/style>/g, (m) => m.replace(/[^\n]/g, ' '));
  src = blankBraces(src);
  const found = [];
  const tagRe = /<\/?([A-Za-z][\w:.-]*)((?:"[^"]*"|'[^']*'|[^>"'])*)>/g;
  let last = 0;
  let m;
  const pushText = (text) => {
    const t = stripAllowed(text);
    if (t && hasLetters(t)) found.push(t);
  };
  while ((m = tagRe.exec(src)) !== null) {
    pushText(src.slice(last, m.index));
    last = m.index + m[0].length;
    const attrRe = new RegExp('(?:^|\\s)(' + ATTRS.join('|') + ')\\s*=\\s*(?:"([^"]*)"|\'([^\']*)\')', 'g');
    let a;
    while ((a = attrRe.exec(m[2])) !== null) {
      const v = stripAllowed(a[2] ?? a[3] ?? '');
      if (v && hasLetters(v)) found.push(a[1] + '=' + v);
    }
  }
  pushText(src.slice(last));
  return found;
}

// findDialogLiterals returns string/template literals passed straight to
// confirm(), alert() or prompt(), or assigned to document.title.
export function findDialogLiterals(source) {
  const found = [];
  const re = /(?:\b(?:confirm|alert|prompt)\s*\(\s*|\bdocument\.title\s*=\s*)(["'`])((?:\\.|(?!\1)[^\\])*)\1/g;
  let m;
  while ((m = re.exec(source)) !== null) {
    if (hasLetters(m[2].replace(/\$\{[^}]*\}/g, ''))) found.push(m[2]);
  }
  return found;
}

// findThrownLiterals returns string literals passed to `new Error(`,
// `new ApiError(` or thrown directly, plus literals assigned to variables whose
// name marks them as user-facing messages (`error`, `msg`, `message`, `*Error`,
// `*Message`). Empty strings and ALLOWED_THROWN tokens are ignored.
export function findThrownLiterals(source) {
  const found = [];
  const lit = '(["\'`])((?:\\\\.|(?!\\1)[^\\\\])*)\\1';
  const res = [
    new RegExp('\\bnew\\s+(?:Api)?Error\\s*\\(\\s*' + lit, 'g'),
    new RegExp('\\bthrow\\s+' + lit, 'g'),
    new RegExp('\\b(?:[A-Za-z_$]*(?:[Ee]rror|[Mm]sg|[Mm]essage)|msg|message|error)\\s*=\\s*' + lit, 'g'),
  ];
  for (const re of res) {
    let m;
    while ((m = re.exec(source)) !== null) {
      const text = m[2];
      if (hasLetters(text.replace(/\$\{[^}]*\}/g, '')) && !ALLOWED_THROWN.has(text)) found.push(text);
    }
  }
  return found;
}

function files(dir, exts, out = []) {
  for (const name of readdirSync(dir)) {
    const p = join(dir, name);
    if (statSync(p).isDirectory()) files(p, exts, out);
    else if (exts.some((e) => name.endsWith(e)) && !/\.test\.js$/.test(name)) out.push(p);
  }
  return out;
}

const srcDir = join(import.meta.dirname, '..');
const rel = (p) => relative(srcDir, p).split(sep).join('/');

describe('markup literal scanner', () => {
  it('flags a text node and attributes', () => {
    expect(findMarkupLiterals('<button>Save</button>')).toEqual(['Save']);
    expect(findMarkupLiterals('<input placeholder="Search jobs" />')).toEqual(['placeholder=Search jobs']);
    expect(findMarkupLiterals('<a title="Open" aria-label="Go">x</a>')).toEqual(['title=Open', 'aria-label=Go', 'x']);
  });

  it('ignores expressions, symbols, comments, scripts and allowed tokens', () => {
    expect(findMarkupLiterals('<button>{$t("a.b")}</button>')).toEqual([]);
    expect(findMarkupLiterals('<button title={$t("a")}>▲ — …</button>')).toEqual([]);
    expect(findMarkupLiterals('<!-- Save --><script>let a = "Save";</script><style>a { color: red }</style>')).toEqual([]);
    expect(findMarkupLiterals('<b>unified-cd</b><th>SSE</th>{#if x}<i>{y}</i>{/if}')).toEqual([]);
    expect(findMarkupLiterals('<button onclick={() => { go({a: 1}); }}>{$t("x")}</button>')).toEqual([]);
  });

  it('flags literal text beside an expression', () => {
    expect(findMarkupLiterals('<p>Total: {n}</p>')).toEqual(['Total:']);
  });
});

describe('dialog literal scanner', () => {
  it('flags literals in confirm/alert/prompt/document.title', () => {
    expect(findDialogLiterals('if (!confirm("Delete it?")) return;')).toEqual(['Delete it?']);
    expect(findDialogLiterals('alert(`Failed: ${e}`)')).toEqual(['Failed: ${e}']);
    expect(findDialogLiterals("document.title = 'Jobs'")).toEqual(['Jobs']);
  });

  it('accepts translated calls', () => {
    expect(findDialogLiterals('confirm(translate("a.b", { n }))')).toEqual([]);
    expect(findDialogLiterals('document.title = translate("app.title")')).toEqual([]);
  });
});

describe('thrown/assigned message scanner', () => {
  it('flags error constructors, throws and message assignments', () => {
    expect(findThrownLiterals("throw new ApiError('Unauthorized', 401);")).toEqual(['Unauthorized']);
    expect(findThrownLiterals('throw new Error(`Bad ${x}`)')).toEqual(['Bad ${x}']);
    expect(findThrownLiterals("catch (e) { actionError = 'Could not save'; }")).toEqual(['Could not save']);
    expect(findThrownLiterals("msg = \"Done\"")).toEqual(['Done']);
  });

  it('accepts translated, empty and internal-token values', () => {
    expect(findThrownLiterals("throw new ApiError(translate('api.unauthorized'), 401);")).toEqual([]);
    expect(findThrownLiterals("throw new Error('sso-redirect');")).toEqual([]);
    expect(findThrownLiterals("error = ''; loading = true; error = e.message;")).toEqual([]);
  });
});

describe('no hard-coded UI literals in the tree', () => {
  it('has no untranslated text in .svelte markup', () => {
    const bad = [];
    for (const f of files(srcDir, ['.svelte'])) {
      for (const lit of findMarkupLiterals(readFileSync(f, 'utf8'))) bad.push(rel(f) + ': ' + lit);
    }
    expect(bad).toEqual([]);
  });

  it('has no literal dialog text or document.title', () => {
    const bad = [];
    for (const f of [...files(srcDir, ['.svelte']), ...files(join(srcDir, 'lib'), ['.js'])]) {
      for (const lit of findDialogLiterals(readFileSync(f, 'utf8'))) bad.push(rel(f) + ': ' + lit);
    }
    expect(bad).toEqual([]);
  });

  it('has no literal error or message text in code', () => {
    const bad = [];
    for (const f of [...files(srcDir, ['.svelte']), ...files(join(srcDir, 'lib'), ['.js'])]) {
      for (const lit of findThrownLiterals(readFileSync(f, 'utf8'))) bad.push(rel(f) + ': ' + lit);
    }
    expect(bad).toEqual([]);
  });
});
