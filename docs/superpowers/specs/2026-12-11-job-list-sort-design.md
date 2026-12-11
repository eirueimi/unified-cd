# Job list: sortable columns and a clearer recent-runs toggle

Status: approved by owner (2026-12-11). Small change.

## Intent

The Web UI job list (`web/src/routes/JobList.svelte`) always sorts by name
(`flattenJobTree` in `web/src/lib/utils.js`). The owner wants to sort it by
other keys, chiefly last update and last run time. The small `▸` caret that
opens a job's recent runs is hard to recognise, because the same glyph opens
folders.

## Goals

- The user can sort the "All jobs" table by:
  - name (today's order, the default);
  - last updated (`updatedAt`);
  - last run time (the start of the job's most recent run);
  - last run status (my proposal: groups failed jobs together);
  - last run duration (my proposal).
- Each key sorts ascending or descending. Clicking a column header sorts by it;
  clicking it again reverses the direction. The header shows the active key and
  direction.
- Sorting happens within each folder. Folders stay before jobs and stay sorted
  by name, so the tree keeps its shape.
- A job that has never run sorts after jobs that have, in both directions, for
  the run-based keys.
- The chosen key and direction persist in `localStorage`, like the folder
  expand state (`ucd.joblist.expanded`).
- The recent-runs toggle becomes an explicit control in the row's actions
  column, next to "Runs →": a button labelled "Recent runs ▾" / "Recent runs ▴".
  The caret before the job name is removed. Clicking elsewhere in the row keeps
  its current behaviour (it also toggles).

## Non-goals

- Server-side sorting or paging. The job list is fetched whole today and is
  sorted in the browser.
- Sorting the "Running" table at the top; it keeps Running-before-Queued, then
  name.
- Changing the filter box.

## Data

`GET /api/v1/jobs` does not carry run information. Each `api.Job` gains an
optional `lastRun` object, filled in `listJobsDecorated`:

```json
"lastRun": {"id": "…", "status": "Succeeded", "createdAt": "…", "startedAt": "…", "finishedAt": "…"}
```

- Absent when the job has no run in the `runs` table.
- The API path is `/api/v1/jobs`.
- `startedAt` maps to the run's `claimed_at`; `finishedAt` maps to its
  `updated_at`, set only for terminal statuses.
- One query for all jobs (for example `DISTINCT ON (job_name) … ORDER BY
  job_name, created_at DESC`, or a lateral join), using the existing
  `runs_job_name_created_idx (job_name, created_at DESC)`. Not one query per
  job.
- "Last run time" sorts by `createdAt`: a queued run counts as the latest
  activity. Duration is `finishedAt - startedAt`; a run still in progress or
  never started has no duration and sorts with the never-run jobs.
- Permission: the same `canReadJob` filter as today; the run summary belongs to
  a job the caller can already read.

## Display

- The table gains "Last run" (relative time plus status badge) and "Duration"
  columns. Columns: Name, Last run, Duration, Updated, actions.
- Sorting by last-run status orders failure-type statuses first (Failed,
  Error, Cancelled, …), then running/queued, then Succeeded, then never run.
  The exact status grouping is left to the builder, from the status values the
  UI already knows (`statusBadge`).

## Left to the builder

- Store method name and query shape.
- Header markup (`aria-sort` on the active header is expected).
- Tests: `utils.test.js` cases for each key and direction, never-run
  placement, folders staying first; a store test for the last-run query;
  an API test that `lastRun` is present/absent.

## Docs

- `docs/user-guide/` page for the Web UI job list, if one describes the list
  (the builder greps for it); `docs/reference/` API page if `GET /api/jobs` is
  documented field by field.
