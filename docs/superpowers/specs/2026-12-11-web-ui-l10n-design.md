# Web UI localization (English and Japanese)

Status: draft for owner review (2026-12-11).

## Intent

The Web UI (`web/`, Svelte 5) is English only, with every string written
inline in the components. The owner wants the UI's fixed text available in
Japanese as well as English. Documentation translation is a separate, later
piece of work.

## Goals

- Two languages: English (`en`, the source language) and Japanese (`ja`).
- Every fixed string the UI itself writes is translatable: page titles,
  headings, table headers, buttons, labels, placeholders, tooltips
  (`title`), `aria-label`s, empty states, confirmation dialogs, banners,
  client-side validation messages, and the strings built in `web/src/lib/`
  (for example `requiresText` in `authz.js`, `fmtRelative` in `utils.js`).
- Language choice:
  - First visit: Japanese if the browser's preferred languages
    (`navigator.languages`) put a `ja*` tag before any `en*` tag, otherwise
    English.
  - A switcher in the top bar, next to the theme toggle: a `<select>` with
    accessible name "Language" / "言語" and the options `English` and `日本語`
    (each option always in its own language). (My call.)
  - The choice is saved in `localStorage` (key `ucd.locale`) and wins over
    the browser setting afterwards.
  - Switching takes effect immediately, without a reload.
  - `<html lang>` follows the current language.
- Dates and numbers are formatted for the current UI language, not only the
  browser's: `fmtTime`, `fmtRelative` and the `toLocaleString` calls take the
  current locale. Relative times are translated (`5m ago` / `5分前`).
- Run and step status names shown in badges get translated display labels:
  the run statuses (`Pending`, `Queued`, `Running`, `Succeeded`, `Failed`,
  `Cancelled`) and the step statuses (`Skipped`, `WaitingApproval` in
  addition); the builder confirms the full set from the Go constants. An
  unknown status shows its raw value. The underlying values, CSS classes and
  filters keep the English enum values. (My call.)

## Non-goals

- Text produced by the server: API error messages, schedulability reasons,
  run-log lines (including System lines), audit details. They stay as the
  server sends them. Showing them inside a translated sentence is fine
  ("この Job はスケジュールできません: requires a Kubernetes agent: …").
- User content: job names, descriptions, parameter names, labels, YAML.
- Technical identifiers: capability names, YAML field names, permission
  names (`run.trigger`), resource kinds (`PodTemplate`, `AgentVolume`),
  HTTP methods, file paths.
- The CLI, agents, controller and documentation site.
- Languages other than English and Japanese (the mechanism must not prevent
  adding one later by adding a file).
- Right-to-left layouts.

## Anti-goals

- Existing behaviour for English users must not change, apart from the new
  switcher. Existing tests that assert English text keep passing unchanged
  (jsdom's default language is English).
- No new runtime dependency (owner choice: approach A).
- A missing Japanese string must never show a raw key or an empty label: it
  falls back to the English text.

## Approaches considered

- **A. A small in-house mechanism** (chosen). Message files plus a `t()`
  function and a locale store, built on the browser's `Intl` APIs. No new
  dependency, which suits the project's security-updates-only dependency
  policy, and the UI is small (about 3,600 lines across 17 routes and one
  component).
- **B. Paraglide JS.** Compile-time message functions with typed keys, but a
  new dependency and a build plugin.
- **C. svelte-i18n.** Popular, but store-based in a Svelte 4 style and larger
  than this UI needs.

## Design

### Messages

- `web/src/locales/en.json` and `web/src/locales/ja.json`, nested by screen
  (`jobList.filterPlaceholder`, `runDetail.cancelConfirm`, `common.save`, …).
- Interpolation with named placeholders: `"requiresOn": "requires {permission} on {job}"`.
- Plurals with `Intl.PluralRules`: a message may be an object
  `{"one": "…", "other": "…"}` selected by a numeric `count` parameter.
  (Japanese has only `other`.)
- Lookup order: current language, then English, then the key itself (the
  last only as a programming-error signal; a test prevents it, see Tests).

### Runtime

- `web/src/lib/i18n.js` (my call on names, the builder may adjust):
  - `locale` — a writable store holding `'en'` or `'ja'`;
  - `t` — a derived store whose value is a function
    `(key, params?) => string`, used in markup as `$t('jobList.title')`;
  - `translate(key, params?)` — a plain function reading the current locale,
    for non-component code in `lib/`;
  - `initLocale()` — called once from `App.svelte` like `initTheme()`;
  - `setLocale(lang)` — saves to `localStorage` and updates `<html lang>`.
- Pattern follows `web/src/lib/theme.js`.
- Formatting: `fmtTime(ts, lang?)` and `fmtRelative(ts, lang?)` take an
  optional language and default to the current one. Components pass
  `$locale` so the values re-render on a switch; existing calls without the
  argument keep working. (My call.)
- Existing scanners over the UI sources (`ui-actions.test.js`, the Go
  `ui_actions_test.go`) may be adjusted so they still do their job once text
  moves into `$t(...)`; their purpose must not weaken.

### Terminology (Japanese)

Use one term per concept across the UI. Starting glossary (the builder
extends it in a short table at the top of `ja.json`'s companion notes or in
the plan):

| English | Japanese |
|---|---|
| Job | ジョブ |
| Run | 実行 |
| Step | ステップ |
| Stage | ステージ |
| Agent | エージェント |
| Queued | 待機中 |
| Running | 実行中 |
| Succeeded | 成功 |
| Failed | 失敗 |
| Cancelled | キャンセル |
| Approve / Approval | 承認 |
| Token | トークン |
| Secret | シークレット |
| Folder | フォルダー |

Resource kind names (PodTemplate, AgentVolume, AppSource, …) stay in English.
Japanese text uses です・ます in sentences and plain nouns in labels and
buttons.

## Tests

- Key parity: every key in `en.json` exists in `ja.json` and vice versa;
  placeholders (`{name}`) match per key; plural objects have the categories
  each language needs.
- `t()`: interpolation, plural selection, fallback to English for a missing
  `ja` key.
- Test isolation: the shared Vitest setup (`web/src/test-setup.js`) resets
  the locale to English and clears `ucd.locale` before each test.
- Locale choice: stored value wins; `navigator.languages` with `ja-JP` first
  gives `ja`; `['en-US', 'ja']` gives `en`; garbage stored value falls back.
- Switching: a component test renders a screen, switches to `ja`, and sees a
  Japanese heading without a reload; `<html lang>` changes.
- No untranslated literals: a test (or script run in CI with the web tests)
  scans `web/src/**/*.svelte` markup for text nodes and `placeholder`,
  `title`, `aria-label` attributes containing letters outside `{…}`
  expressions, with a small allowlist (brand name, symbols). On the script
  side it checks only user-facing sinks: string literals or template
  literals passed to `confirm(`, `alert(`, `prompt(` or assigned to
  `document.title`, in `.svelte` and `web/src/lib/*.js`. A general
  string-literal scan is out of scope. (My call.) This keeps new
  screens from adding raw English. The builder decides the exact scanning
  method; it must run in `npm test`.

## Documentation

- The Web UI section of the user guide (the builder greps `docs/user-guide`
  for where the UI is described) gets one paragraph on the language switcher.
- `docs/contributing/frontend-development.md`: new UI text goes in both
  message files, the glossary, and that the parity and literal tests
  enforce it.

## Translation review

Claude drafts the Japanese text, following the glossary and writing natural
Japanese. The owner reviews `ja.json` in the pull request, helped by
screenshots of the main screens in Japanese.

## Left to the builder

- Key naming within the nested scheme, and how screens are split across
  plan tasks (for example one task for the mechanism and switcher, then a
  few tasks each converting a group of routes).
- The literal-scan implementation and its allowlist.
- Japanese wording beyond the glossary, written naturally (not word-for-word
  from English).
