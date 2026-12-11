# Frontend Development Guide

The unified-cd UI is built with **Svelte + Vite**.

## Directory Layout

Illustrative — see `web/src` for the current, complete set of files.

```
web/                         # Svelte + Vite project
├── index.html               # Vite entry point
├── package.json
├── vite.config.js
└── src/
    ├── main.js              # mount
    ├── App.svelte           # nav + router
    ├── app.css              # global styles
    ├── lib/
    │   ├── api.js           # Svelte stores, apiFetch
    │   ├── theme.js         # theme (light/dark) store + toggle
    │   ├── i18n.js          # locale store, t(), translate(), setLocale()
    │   └── utils.js         # statusBadge, fmtTime, etc.
    ├── locales/
    │   ├── en.json          # source strings
    │   ├── ja.json          # Japanese translation (must mirror en.json)
    │   ├── parity.test.js   # key and placeholder parity
    │   └── literals.test.js # forbids hard-coded UI text
    ├── components/
    │   └── AuthSetup.svelte # Bearer token / OIDC SSO input
    └── routes/
        ├── JobList.svelte
        ├── JobDetail.svelte
        ├── ...              # see the Routing table below for the full list
        └── AgentMonitor.svelte
```

`web/dist/` (Vite's build output directory) is **not committed** — it is
built fresh for each deployment mode; see Production Build below.

## Dev Setup

```bash
cd web
npm install
```

## Development (two options)

### Option A: Local dev (recommended)

Open **2 terminals** and run one command in each.

**Terminal 1 — Go backend (hot-reload with air)**

```bash
# Install air first
go install github.com/air-verse/air@latest

make dev-go   # starts on :8080
```

**Terminal 2 — Svelte dev server (Vite HMR)**

```bash
make dev-ui   # starts on :5173
```

Open `http://localhost:5173/ui/` in your browser. The page updates instantly whenever you save a `.svelte` file.

Requests to `/api` and `/webhook` are automatically proxied to `:8080` (see `vite.config.js`).

### Option B: Docker Compose

```bash
# First time only
docker compose build

# Start
docker compose up -d
docker compose logs -f  # watch logs

# Then open
http://localhost:5173/ui/
```

Vite auto-reloads on `.svelte` saves (HMR). Air auto-rebuilds and restarts on Go code changes.

**Stop**
```bash
docker compose down
```

## Production Build

There is **no `go:embed`** — the UI is not compiled into the controller
binary. The controller serves the built UI at **runtime** from a directory on
disk, and the Go binaries are built independently of the frontend:

```bash
make build
# builds web/dist (Vite) and the Go binaries (cmd/controller, cmd/unified-cd-agent, ...)
# as separate, independent artifacts — neither embeds the other
```

Run the controller pointing `--web-dir` (or `UNIFIED_WEB_DIR`) at the built
`web/dist` directory (see `internal/controller/server.go`,
`cmd/controller/main.go`):

```bash
cd web && npm run build     # produces web/dist
./controller --web-dir ./web/dist ...
```

The Docker image (`docker/controller.Dockerfile`) builds `web/dist` in a
Node stage and copies it into the runtime image, setting
`UNIFIED_WEB_DIR=/ui` so the controller serves it without any extra flags.

## How It Works

unified-cd's controller can serve the UI three ways, selected by
`--web-dir` / `UNIFIED_WEB_DIR` and `--ui-proxy-target` / `UNIFIED_UI_PROXY_TARGET`
(`internal/controller/server.go`):

```
1. Local dev (Option A):
   Browser → :5173/ui/*  → Vite dev server (HMR)
                  /api/*  → proxy → :8080 (Go)

2. Production / Docker image:
   Browser → :8080/ui/*  → Go http.FileServer over --web-dir (built web/dist)
             :8080/api/* → Go API

3. Docker Compose dev stack:
   Browser → :8080/ui/*  → Go reverse-proxies to UI_PROXY_TARGET (a live Vite dev server)
             :8080/api/* → Go API
```

Mode 3 is used when `--web-dir`/`UNIFIED_WEB_DIR` is **empty** but
`--ui-proxy-target`/`UNIFIED_UI_PROXY_TARGET` is set: the Go server reverse-proxies
every `/ui/*` request to that target instead of serving files itself, so
`docker compose up` can point the controller at the Vite dev server container
and still get HMR through the controller's own port. If neither is set,
`/ui/*` returns `404`.

Vite's `base: '/ui/'` setting makes built asset URLs `/ui/assets/...`, matching the Go server's `/ui` prefix.

## Routing

Hash routing via `svelte-spa-router` (`#/` format).

| URL | Component |
|-----|-----------|
| `#/` | JobList |
| `#/jobs/:name` | JobDetail |
| `#/jobs/:name/run` | JobRun |
| `#/jobs/:name/yaml` | JobYaml |
| `#/runs/:id` | RunDetail |
| `#/runs/:id/yaml` | RunYaml |
| `#/agents` | AgentMonitor |
| `#/agents/:id` | AgentDetail |
| `#/tokens` | TokenList |
| `#/resources/schedules` | ScheduleList |
| `#/resources/webhooks` | WebhookList |
| `#/resources/gitcredentials` | GitCredentialList |
| `#/resources/appsources` | AppSourceList |
| `#/resources/secrets` | SecretList |

(See `web/src/App.svelte` for the authoritative route table.)

## Adding a New Page

1. Create `web/src/routes/MyPage.svelte`
2. Add the path to the `routes` object in `web/src/App.svelte`
3. If a nav link is needed, add `<a href="#/my-page">` to `<nav>`

## Localization

The UI ships in English (the source language) and Japanese. The language is
chosen from, in order: the saved choice (`localStorage` key `ucd.locale`, set
by the language selector in the header), the browser language (`ja` if a `ja*`
tag precedes any `en*` tag in `navigator.languages`), then English.

### Adding or changing a string

1. Add the key to **both** `web/src/locales/en.json` and `web/src/locales/ja.json`,
   nested by screen (`jobList.filterPlaceholder`, `runDetail.rerun`; shared
   labels go under `common`).
2. In markup use the `t` store: `{$t('jobList.title')}`, also inside attributes
   (`placeholder={$t('...')}`). Import it with `import { t } from '../lib/i18n.js'`.
   In plain JS (`lib/`, event handlers that run outside markup) use
   `translate('key', params)`. Format helpers take the language as an optional
   last argument; components pass `$locale` so values re-render on a switch
   (`fmtTime(ts, $locale)`, `fmtRelative`, `statusLabel`, `fmtDuration`,
   `requiresText(permission, job, $locale)`). A string computed once with
   `translate()` and stored in a variable keeps the language it was built in
   after a switch; store the key and params instead and render them with `$t`.
3. Placeholders are named: `"requiresOn": "requires {permission} on {job}"`, called
   as `$t('x.requiresOn', { permission, job })`. Both languages must use the same
   placeholder names.
4. Plurals are an object with an `other` form (and `one` where the language needs
   it), selected by a numeric `count` parameter:
   `"runs": { "one": "{count} run", "other": "{count} runs" }`. Japanese needs only `other`.
5. Lookup falls back from the current language to English, then to the raw key;
   a raw key reaching the screen is a bug.

Use the Japanese glossary so one concept has one term: Job ジョブ, Run 実行,
Step ステップ, Stage ステージ, Agent エージェント, Queued 待機中, Running 実行中,
Succeeded 成功, Failed 失敗, Cancelled キャンセル, Approve/Approval 承認,
Token トークン, Secret シークレット, Folder フォルダー. Sentences use the
です・ます form; labels and buttons are plain nouns or verbs.

What stays untranslated: server-produced text (API errors, logs), user content
(job names, YAML), and technical identifiers (capability and permission names
such as `run.trigger`, resource kinds such as `PodTemplate`). Status labels
translate for display only; status values, CSS classes and filters keep the
English enum values.

### Tests that enforce this

- `web/src/locales/parity.test.js`: both files have the same keys, the same
  placeholders per key, and every plural category the language needs (`one` and
  `other` for English).
- `web/src/locales/keys.test.js`: every key used in code (`$t('...')`,
  `translate('...')`, `translateIn(lang, '...')`, and key-holding literals such as
  `{ key: '...' }` or `labelKey: '...'`) exists in both locale files, and no key in
  `en.json` is unused. Keys built at runtime must be listed in `DYNAMIC` in that
  file with the full set they can produce.
- `web/src/locales/literals.test.js`: fails on English text left in `.svelte`
  markup (text nodes and `placeholder`/`title`/`aria-label` values) and on literal
  strings passed to `confirm()`, `alert()`, `prompt()` or assigned to
  `document.title`. If a literal is genuinely not translatable (a symbol, a
  protocol name), add it to the small `ALLOWED` list at the top of that file
  with a comment saying why.
  It also flags literals passed to `new Error(`/`new ApiError(`/`throw` and
  literals assigned to variables named like `error`, `msg`, `message`, `*Error`
  (`.svelte` and `lib/*.js`). `ALLOWED` entries are exact-match and apply to
  every file. The guard does not catch English built through other variable
  names, string concatenation, or JS data tables rendered later; review those by
  hand. UI-generated `ApiError`s carry an i18n `key`; their message is translated
  when thrown, so an error banner already on screen keeps the language it was
  raised in.
- Per-screen `*.l10n.test.js` files render screens in Japanese. The test setup
  resets the locale to English before each test.

## API Calls

Use `apiFetch` from `web/src/lib/api.js`. It handles auth header injection, 401→SSO redirect, and error handling.

```js
import { apiFetch } from '../lib/api.js';

const jobs = await apiFetch('/api/v1/jobs');
await apiFetch('/api/v1/runs', { method: 'POST', body: JSON.stringify({ jobName, params }) });
```

## Permissions in the UI

The server authorizes every request. The UI only decides what to **show**, from
the caller's grants, and a UI control is **never the only enforcement**: a
hidden button that is called anyway (devtools, a stale page, a crafted request)
gets the same `403`/`404` the CLI would, and the UI renders it as an ordinary
error without retrying.

### Where the grants come from

`GET /api/v1/auth/me` returns the caller's effective grants under
`permissions` (`{global: [...], folders: {"team-a": [...]}}`; folder keys
appear only where a grant matched the caller). `web/src/lib/api.js` loads it
into the `currentUser` store and exposes the derived `grants` store, and it
re-reads `/auth/me` once after any `403` so a page left open across a config
change converges without a reload.

### `can()` and `allows()`

`web/src/lib/authz.js` mirrors the Go rule (`internal/authz`
`Grants.Can`): permission `P` is held on job `J` if it is in `global` or in the
grants of any proper ancestor folder of `J` (`team-a` covers `team-a/x` and
`team-a/sub/x`, not `team-ab/x`, and not a root job named `team-a`).

- `can(grants, permission, jobName)` is the exact check.
- `canAnywhere(grants, permission)` asks whether the permission is held
  globally or on any folder (use it for navigation and global pages).
- `allows(grants, permission, jobName?)` is what components call. While the
  grants are not yet known (`null`) it is permissive so the page renders as it
  used to and the server decides; with a job name it calls `can`, without one
  `canAnywhere`.
- `requiresText(permission, jobName?)` builds the tooltip, for example
  `requires run.approve on team-a/prod`.

### The shared fixture

The JS rule and the Go rule are tested against one file,
`web/src/lib/authz-cases.json`, a list of `(grants, permission, job) -> want`
cases. `internal/authz/grants_test.go` (`TestCanFixture`) and
`web/src/lib/authz.test.js` both read it, so the file is the specification of
the prefix and union rule. Change the rule in both languages and add a case.

### Hide versus disable

- A control for an action the caller could never take anywhere is **hidden**:
  navigation to Secrets, GitCredentials, AppSources, Webhooks and Schedules, the
  Agents and Tokens links (`allows($grants, 'secret.list')`, ...).
- A per-job control the caller lacks on *this* job is **disabled** with a
  tooltip naming the permission, so a user can tell why the button is greyed
  out: the Run link on a job, Cancel, Rerun, Edit & rerun and Approve/Reject on a run. The
  token page offers only ceilings the caller holds.
- Lists (jobs, active runs, agent run history, schedules) come from filtered
  server responses, so unreadable jobs never reach the browser; a direct link to
  an unreadable job or run is a `404` and renders the ordinary not-found view.

### The UI action inventory

`web/src/lib/ui-actions.json` lists every state-changing call the UI makes:
file, action, method, route and permission. `web/src/lib/ui-actions.test.js`
scans the source for `method:` assignments and fails when one is missing from
the inventory, and `TestUIActionInventoryIsEnforced`
(`internal/controller/ui_actions_test.go`) proves each listed route is
classified and refuses a caller without its permission. **When you add a UI
action, add its row** to the inventory, gate the control with `allows()`, and
make sure the route is in `routeTable`. Edit & rerun is gated like Rerun but
makes no call of its own: it only navigates to `/jobs/<name>/run?from=<runId>`,
which is why it has no inventory row (the trigger itself is the `JobRun.svelte`
row).
