<script>
  import { onMount, onDestroy } from 'svelte';
  import AuthSetup from '../components/AuthSetup.svelte';
  import { apiFetch } from '../lib/api.js';
  import { locale, t } from '../lib/i18n.js';
  import { fmtTime, fmtRelative, fmtDuration, statusBadge, statusLabel, buildJobTree, flattenJobTree, folderPaths, loadSort, saveSort, runDurationMs } from '../lib/utils.js';

  let jobs = [], loading = true, error = '';
  let filterQuery = '';
  // jobName → Run[] (active Runs only)
  let activeRunsByJob = {};
  // Name of the currently expanded job
  let expandedJob = null;
  // Recent runs for the expanded job (up to 5)
  let expandedRuns = [];
  let expandedLoading = false;

  const EXPANDED_KEY = 'ucd.joblist.expanded';
  function loadExpanded() {
    try { return new Set(JSON.parse(localStorage.getItem(EXPANDED_KEY) || '[]')); }
    catch { return new Set(); }
  }
  function saveExpanded(s) {
    try { localStorage.setItem(EXPANDED_KEY, JSON.stringify([...s])); } catch { /* ignore */ }
  }
  // Folders default to collapsed: a folder is open only if the user has
  // expanded it (persisted). collapsed = every folder minus the expanded set,
  // so folders that appear later also default collapsed.
  let expanded = loadExpanded();
  $: tree = buildJobTree(jobs);
  $: collapsed = new Set(folderPaths(tree).filter((p) => !expanded.has(p)));
  let sort = loadSort();
  $: rows = flattenJobTree(tree, collapsed, filterQuery, sort);

  const COLUMNS = [
    { key: 'name', labelKey: 'jobList.columns.name' },
    { key: 'status', labelKey: 'jobList.columns.status' },
    { key: 'lastRun', labelKey: 'jobList.columns.lastRun' },
    { key: 'duration', labelKey: 'jobList.columns.duration' },
    { key: 'updated', labelKey: 'jobList.columns.updated' },
  ];
  // Clicking the active column reverses it; a newly chosen column starts
  // ascending for Name and Status (failed first) and descending (newest / longest) otherwise.
  function setSort(key) {
    sort = sort.key === key
      ? { key, dir: sort.dir === 'asc' ? 'desc' : 'asc' }
      : { key, dir: key === 'name' || key === 'status' ? 'asc' : 'desc' };
    saveSort(sort);
  }
  function lastRunDuration(job, lang) {
    const ms = runDurationMs(job.lastRun);
    return ms == null ? '' : fmtDuration(ms, lang);
  }

  $: runningJobs = jobs
    .filter((j) => activeRunsByJob[j.name]?.length)
    .sort((a, b) => {
      const ar = activeRunsByJob[a.name].some((r) => r.status === 'Running') ? 0 : 1;
      const br = activeRunsByJob[b.name].some((r) => r.status === 'Running') ? 0 : 1;
      return ar - br || a.name.localeCompare(b.name);
    });

  function toggleFolder(path) {
    if (expanded.has(path)) expanded.delete(path); else expanded.add(path);
    expanded = expanded;
    saveExpanded(expanded);
  }

  async function load() {
    loading = true; error = '';
    try { jobs = await apiFetch('/api/v1/jobs'); }
    catch (e) { error = e.message; }
    finally { loading = false; }
  }

  // Re-fetch the job list in place (no loading flag, no state reset) so
  // lastRun stays consistent with the live badges.
  async function reloadJobs() {
    try { jobs = await apiFetch('/api/v1/jobs'); } catch (_) { /* keep stale data */ }
  }

  let activeIds = null;
  async function refreshActive() {
    try {
      const runs = await apiFetch('/api/v1/runs/active');
      const ids = runs.map((r) => r.id).sort().join(',');
      const changed = activeIds !== null && ids !== activeIds;
      activeIds = ids;
      if (changed) await reloadJobs();
      const byJob = {};
      for (const r of runs) {
        if (!byJob[r.jobName]) byJob[r.jobName] = [];
        byJob[r.jobName].push(r);
      }
      activeRunsByJob = byJob;
    } catch (_) { /* Ignore polling failures */ }
  }

  async function toggleExpand(jobName) {
    if (expandedJob === jobName) {
      expandedJob = null;
      expandedRuns = [];
      return;
    }
    expandedJob = jobName;
    expandedLoading = true;
    expandedRuns = [];
    try {
      const runs = await apiFetch('/api/v1/runs?jobName=' + encodeURIComponent(jobName));
      expandedRuns = runs.slice(0, 5);
    } catch (_) {
      expandedRuns = [];
    } finally {
      expandedLoading = false;
    }
  }

  let pollInterval;
  onMount(async () => {
    await load();
    await refreshActive();
    pollInterval = setInterval(refreshActive, 5000);
  });
  onDestroy(() => clearInterval(pollInterval));
</script>

<div class="container">
  <AuthSetup />
  <h1>{$t('jobList.title')}</h1>
  {#if loading}<div class="loading">{$t('common.loading')}</div>
  {:else if error}<div class="error">{error}</div>
  {:else if !jobs.length}<div class="empty">{$t('jobList.empty')}</div>
  {:else}
  <input
    type="text"
    class="filter-input"
    placeholder={$t('jobList.filterPlaceholder')}
    bind:value={filterQuery}
  />
  {#if runningJobs.length}
    <div class="meta" style="margin:0.75rem 0 0.25rem;font-size:0.8rem">{$t('jobList.running')}</div>
    <table>
      <tbody>
        {#each runningJobs as j (j.name)}
          {@const _runs = activeRunsByJob[j.name]}
          {@const _running = _runs.filter((r) => r.status === 'Running').length}
          {@const _queued = _runs.filter((r) => r.status === 'Queued').length}
          <tr>
            <td style="padding-left:0.75rem">
              <a href="#/jobs/{encodeURIComponent(j.name)}">{j.name}</a>
              {#if _running}
                <span class="badge badge-running" style="margin-left:0.5rem">● {statusLabel('Running', $locale)}{_running > 1 ? ` (${_running})` : ''}</span>
              {/if}
              {#if _queued}
                <span class="badge badge-queued" style="margin-left:0.5rem" title={$t('jobList.waitingForAgent')}>◷ {statusLabel('Queued', $locale)}{_queued > 1 ? ` (${_queued})` : ''}</span>
              {/if}
            </td>
            <td class="meta">{fmtTime(j.updatedAt, $locale)}</td>
            <td><a href="#/jobs/{encodeURIComponent(j.name)}" class="btn">{$t('jobList.runs')}</a></td>
          </tr>
        {/each}
      </tbody>
    </table>
    <div class="meta" style="margin:0.75rem 0 0.25rem;font-size:0.8rem">{$t('jobList.allJobs')}</div>
  {/if}
  {#if !rows.length}
    <div class="empty">{$t('jobList.noMatch', { query: filterQuery })}</div>
  {:else}
  <table>
    <thead>
      <tr>
        {#each COLUMNS as c (c.key)}
          <th aria-sort={sort.key === c.key ? (sort.dir === 'asc' ? 'ascending' : 'descending') : undefined}>
            <button type="button" class="sort-btn" on:click={() => setSort(c.key)}>
              {$t(c.labelKey)}{#if sort.key === c.key}<span aria-hidden="true"> {sort.dir === 'asc' ? '▲' : '▼'}</span>{/if}
            </button>
          </th>
        {/each}
        <th></th>
      </tr>
    </thead>
    <tbody>
      {#each rows as row (row.kind === 'folder' ? 'D:' + row.path : 'J:' + row.job.name)}
        {#if row.kind === 'folder'}
          <tr style="cursor:pointer" on:click={() => toggleFolder(row.path)}>
            <td colspan="6" style="padding-left:{0.75 + row.depth * 1.4}rem">
              <span class="meta">{collapsed.has(row.path) && !filterQuery ? '▸' : '▾'}</span>
              📁 {row.name}
            </td>
          </tr>
        {:else}
          <tr style="cursor:pointer" on:click={() => toggleExpand(row.job.name)}>
            <td style="padding-left:{0.75 + (row.depth + 1) * 1.4}rem">
              <a href="#/jobs/{encodeURIComponent(row.job.name)}" on:click|stopPropagation>{row.job.leaf}</a>
              {#if activeRunsByJob[row.job.name]?.length}
                {@const _runs = activeRunsByJob[row.job.name]}
                {@const _running = _runs.filter((r) => r.status === 'Running').length}
                {@const _queued = _runs.filter((r) => r.status === 'Queued').length}
                {#if _running}
                  <span class="badge badge-running" style="margin-left:0.5rem">
                    ● {statusLabel('Running', $locale)}{_running > 1 ? ` (${_running})` : ''}
                  </span>
                {/if}
                {#if _queued}
                  <span
                    class="badge badge-queued"
                    style="margin-left:0.5rem"
                    title={$t('jobList.waitingForAgent')}
                  >
                    ◷ {statusLabel('Queued', $locale)}{_queued > 1 ? ` (${_queued})` : ''}
                  </span>
                {/if}
              {/if}
              {#if row.job.description}
                <div class="meta" style="font-size:0.8rem;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;max-width:40rem">{row.job.description}</div>
              {/if}
            </td>
            <td class="meta">
              {#if row.job.lastRun}
                <span class={statusBadge(row.job.lastRun.status)}>{statusLabel(row.job.lastRun.status, $locale)}</span>
              {/if}
            </td>
            <td class="meta">
              {#if row.job.lastRun}{fmtRelative(row.job.lastRun.createdAt, $locale)}{/if}
            </td>
            <td class="meta">{lastRunDuration(row.job, $locale)}</td>
            <td class="meta">{fmtTime(row.job.updatedAt, $locale)}</td>
            <td>
              <button
                type="button"
                class="btn"
                aria-label={$t('jobList.recentRuns')}
                aria-expanded={expandedJob === row.job.name ? 'true' : 'false'}
                on:click|stopPropagation={() => toggleExpand(row.job.name)}
              >{$t('jobList.recentRuns')} {expandedJob === row.job.name ? '▴' : '▾'}</button>
              <a href="#/jobs/{encodeURIComponent(row.job.name)}" class="btn" on:click|stopPropagation>{$t('jobList.runs')}</a>
            </td>
          </tr>
          {#if expandedJob === row.job.name}
            <tr>
              <td colspan="6" style="padding:0">
                <div style="background:var(--bg-elev);border-top:1px solid var(--border);padding:0.5rem 1rem">
                  {#if expandedLoading}
                    <div class="meta" style="padding:0.25rem 0">{$t('common.loading')}</div>
                  {:else if !expandedRuns.length}
                    <div class="meta" style="padding:0.25rem 0">{$t('jobList.noRuns')}</div>
                  {:else}
                    {#each expandedRuns as r (r.id)}
                      <div
                        style="display:flex;align-items:center;gap:0.75rem;padding:0.3rem 0;cursor:pointer"
                        on:click|stopPropagation={() => { window.location.hash = '/runs/' + r.id; }}
                      >
                        <span class={statusBadge(r.status)}>{statusLabel(r.status, $locale)}</span>
                        <span class="meta" style="font-family:monospace;font-size:0.8rem">{r.id.slice(0,8)}</span>
                        <span class="meta">{fmtRelative(r.createdAt, $locale)}</span>
                      </div>
                    {/each}
                    <div style="margin-top:0.25rem">
                      <a href="#/jobs/{encodeURIComponent(row.job.name)}" class="meta" style="font-size:0.8rem" on:click|stopPropagation>{$t('jobList.viewAll')}</a>
                    </div>
                  {/if}
                </div>
              </td>
            </tr>
          {/if}
        {/if}
      {/each}
    </tbody>
  </table>
  {/if}
  {/if}
</div>

<style>
  .sort-btn {
    background: none;
    border: none;
    padding: 0;
    font: inherit;
    color: inherit;
    cursor: pointer;
  }
  .sort-btn:hover { text-decoration: underline; }
</style>
