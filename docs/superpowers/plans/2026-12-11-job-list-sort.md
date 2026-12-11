# Sortable Job List Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let users sort the Web UI job list by name, last updated, last run time, last run status and last run duration, and replace the hard-to-spot recent-runs caret with an explicit button.

**Architecture:** The controller adds an optional `lastRun` summary to each job in `GET /api/v1/jobs`, computed by one store query over `runs`. The Web UI sorts within each folder in `flattenJobTree`, persists the choice in `localStorage`, and renders sortable headers plus a "Recent runs" button.

**Tech Stack:** Go (pgx, Postgres), Svelte 4 + Vitest + @testing-library/svelte.

**Spec:** `docs/superpowers/specs/2026-12-11-job-list-sort-design.md`

## Global Constraints

- English only in code, comments, docs and UI strings.
- Default order stays name ascending; with no stored choice the list looks as today apart from the new columns and button.
- Folders always come before sibling jobs and stay sorted by name; sorting applies to jobs within each folder.
- Jobs with no value for a run-based key (never run; no duration) sort after jobs that have one, in both directions.
- `lastRun` is omitted (not null) from JSON when the job has no run.
- One query for all jobs, using `runs_job_name_created_idx (job_name, created_at DESC)`; no per-job query.
- Sort choice persists under `localStorage` key `ucd.joblist.sort` as JSON `{"key": "...", "dir": "asc"|"desc"}`; keys are `name`, `updated`, `lastRun`, `status`, `duration`.
- The "Running" table at the top keeps its current order.

## Rulings (plan-level)

- The `runs` table has no `started_at` / `finished_at`. `startedAt` = `claimed_at`; `finishedAt` = `updated_at` only when status is terminal (`Succeeded`, `Failed`, `Cancelled`), else omitted. Duration = `finishedAt - startedAt` when both exist.
- `lastRun` comes from a new store method, not from `ListJobs`, because `ListJobs` also feeds custom metrics and must not get slower.
- Status sort order (ascending): `Failed`, `Cancelled`, `Running`, `Queued`, `Pending`, `Succeeded`, then never-run. Descending reverses the five-plus-one groups but never-run stays last.

## Review Focus

- A job renamed or deleted leaves runs under an old `job_name`: the summary map is keyed by current job name and extra keys are ignored (test in Task 1: runs for a job not in `jobs` do not break `ListJobs` decoration).
- Stored sort value from an older/garbled `localStorage` (bad JSON, unknown key) must fall back to name ascending, not throw (test in Task 2).
- Filter query active while sorted: matching jobs keep the chosen sort (test in Task 2).
- Two jobs with equal sort values must have a stable order: tie-break by name ascending (test in Task 2).
- A run still `Running` has `startedAt` but no `finishedAt`: duration sort treats it as no value (test in Task 2).

---

### Task 1: `lastRun` in `GET /api/v1/jobs`

**Files:**
- Modify: `internal/api/types.go` (type `Job`, new type `JobLastRun`)
- Modify: `internal/store/store.go` (interface), `internal/store/postgres.go` (method)
- Modify: `internal/controller/api_jobs.go` (`listJobsDecorated`)
- Modify: every other type that implements `store.Store` (grep `ListJobs(ctx context.Context)` in `*_test.go` and fakes)
- Test: `internal/store/postgres_jobs_test.go`, `internal/controller/api_jobs_test.go`

**Interfaces:**
- Produces:
  - `type JobLastRun struct { ID string \`json:"id"\`; Status RunStatus \`json:"status"\`; CreatedAt time.Time \`json:"createdAt"\`; StartedAt *time.Time \`json:"startedAt,omitempty"\`; FinishedAt *time.Time \`json:"finishedAt,omitempty"\` }`
  - `api.Job.LastRun *JobLastRun \`json:"lastRun,omitempty"\``
  - `Store.LastRunsByJob(ctx context.Context) (map[string]api.JobLastRun, error)`
  - JSON consumed by Task 2: `job.lastRun.{id,status,createdAt,startedAt?,finishedAt?}`

- [ ] **Step 1: Store test `TestPostgres_LastRunsByJob`** in `postgres_jobs_test.go`: jobs `a`, `b`, `c`; two runs for `a` (the later one must win, compare `CreatedAt` order), one run for `b` moved to `Succeeded` with a claim, none for `c`; one run for job name `gone` with no job row. Assert: map has keys `a`, `b`, `gone` and not `c`; `a` is the newer run id; `b.Status == Succeeded`, `b.StartedAt != nil`, `b.FinishedAt != nil`; a Queued run has `StartedAt == nil` and `FinishedAt == nil`. Use the store's existing claim/finish helpers to move runs (see other `postgres_*_test.go` for how tests claim and finish a run).
- [ ] **Step 2:** `go test ./internal/store -run TestPostgres_LastRunsByJob` → fails (method missing).
- [ ] **Step 3: Implement `LastRunsByJob`** with one query: `SELECT DISTINCT ON (job_name) job_name, id, status, created_at, claimed_at, updated_at FROM runs ORDER BY job_name, created_at DESC, id DESC`. Set `FinishedAt` from `updated_at` only for terminal statuses. Add the method to the interface and to every other implementer.
- [ ] **Step 4:** store test passes.
- [ ] **Step 5: API test** in `api_jobs_test.go` (extend `TestAPI_ListJobs` or add `TestAPI_ListJobs_LastRun`): one job with a run, one without; decode the raw JSON and assert the first has `lastRun.id` equal to the run id and the second has no `lastRun` key at all.
- [ ] **Step 6:** In `listJobsDecorated`, call `LastRunsByJob` once and set `jobs[i].LastRun` for names present. A store error fails the request like a `ListJobs` error does.
- [ ] **Step 7:** `go test ./internal/store ./internal/controller -run 'ListJobs|LastRuns'` passes; `go build ./...` and `go vet ./internal/...` clean.
- [ ] **Step 8: Docs:** if `docs/reference/` documents the `GET /api/v1/jobs` response fields, add `lastRun` (grep `updatedAt` under `docs/reference`). Commit `feat(api): include each job's last run in the job list`.

### Task 2: Sorting in the Web UI

**Files:**
- Modify: `web/src/lib/utils.js` (`flattenJobTree`, new `compareJobs`)
- Modify: `web/src/routes/JobList.svelte`
- Test: `web/src/lib/utils.test.js`, `web/src/routes/JobList.test.js`

**Interfaces:**
- Consumes: `job.lastRun` from Task 1.
- Produces:
  - `export function compareJobs(a, b, sort)` where `sort = {key, dir}`; returns a number; implements the Global Constraints and Rulings above.
  - `flattenJobTree(root, collapsed, query, sort)`: `sort` optional; omitted means `{key:'name', dir:'asc'}` (existing callers and tests keep working).
  - `export function loadSort()` / `export function saveSort(sort)` in `utils.js`, using key `ucd.joblist.sort`; `loadSort` returns `{key:'name',dir:'asc'}` for missing, unparsable, or unknown values.

- [ ] **Step 1: Unit tests** in `utils.test.js`:
  - each key asc and desc on three jobs (one never run) gives the expected order, never-run last in both directions;
  - `status` asc order follows the Rulings list;
  - `duration`: a Running job (no `finishedAt`) sorts with never-run;
  - ties broken by name ascending;
  - folders still precede jobs and stay name-ordered under `{key:'updated',dir:'desc'}`;
  - with a filter query, matches keep the chosen order;
  - `loadSort` returns the default for `'{bad'`, for `{"key":"nope","dir":"asc"}`, and when unset.
- [ ] **Step 2:** `cd web && npx vitest run src/lib/utils.test.js` → fails.
- [ ] **Step 3:** Implement `compareJobs`, the `sort` parameter, `loadSort`/`saveSort`.
- [ ] **Step 4:** unit tests pass.
- [ ] **Step 5: Component test** in `JobList.test.js`: render with three jobs carrying `lastRun`; click the "Last run" header; assert row order changes and the header has `aria-sort="descending"` (first click on a time column sorts newest first; first click on Name sorts ascending); click again → reversed; `localStorage.getItem('ucd.joblist.sort')` holds the choice; a fresh render restores it.
- [ ] **Step 6:** In `JobList.svelte`: headers Name, Last run, Duration, Updated, (actions) as buttons inside `<th>` with `aria-sort` on the active one and an ▲/▼ marker; first click on Name sorts asc, on any other column desc; Last run cell shows `fmtRelative(lastRun.createdAt)` plus `statusBadge(lastRun.status)`; Duration cell shows a compact duration (`1m 05s` style; add `fmtDuration(ms)` to `utils.js` with a unit test) or empty. Folder rows `colspan` updates to the new column count.
- [ ] **Step 7:** `cd web && npx vitest run` all pass; `npm run build` succeeds.
- [ ] **Step 8:** Commit `feat(web): sort the job list by name, update, last run, status or duration`.

### Task 3: Recent-runs button

**Files:**
- Modify: `web/src/routes/JobList.svelte`
- Test: `web/src/routes/JobList.test.js`

- [ ] **Step 1: Component test:** the job row has a button with accessible name "Recent runs" and `aria-expanded="false"`; clicking it shows the recent-runs panel and sets `aria-expanded="true"` and the label to "Recent runs ▴"; the old `.expand-caret` element no longer exists; clicking the job name link still navigates and does not toggle (existing `stopPropagation`). Update any existing test that relied on `.expand-caret`.
- [ ] **Step 2:** run → fails.
- [ ] **Step 3:** Remove the caret span before the job name; add `<button class="btn" aria-expanded=… on:click|stopPropagation={() => toggleExpand(name)}>Recent runs ▾/▴</button>` in the actions cell before "Runs →". Row click keeps toggling.
- [ ] **Step 4:** `cd web && npx vitest run` passes; `npm run build` succeeds.
- [ ] **Step 5: Docs:** grep `docs/` for the job list description (`Filter jobs`, `recent runs`, `job list`) and update to mention sortable columns and the Recent runs button. If nothing describes the list, say so in the report. Commit `feat(web): explicit Recent runs toggle in the job list`.
