<script>
  import { onMount } from "svelte";
  import AuthSetup from "../components/AuthSetup.svelte";
  import { apiFetch, grants, ApiError, jobPath } from "../lib/api.js";
  import { allows, requiresText } from "../lib/authz.js";
  import { statusBadge, statusLabel, fmtRelative } from "../lib/utils.js";
  import { locale, t } from "../lib/i18n.js";

  export let params;
  $: jobName = decodeURIComponent(params.name);

  let runs = [],
    loading = true,
    error = "";
  let sched = null;
  let job = null;
  // A 404 means the job is missing or hidden from the caller (the same view).
  let notFound = false;
  $: canRun = allows($grants, "run.trigger", jobName);

  $: hasParams = runs.some(
    (r) => r.params && Object.keys(r.params).length > 0,
  );

  function fmtParams(params) {
    if (!params) return "";
    return Object.entries(params)
      .map(([k, v]) => `${k}=${v}`)
      .join("  ");
  }

  async function load() {
    loading = true;
    error = "";
    notFound = false;
    try {
      runs = await apiFetch(
        "/api/v1/runs?jobName=" + encodeURIComponent(jobName),
      );
    } catch (e) {
      if (e instanceof ApiError && e.status === 404) notFound = true;
      else error = e.message;
    } finally {
      loading = false;
    }
  }
  async function loadSched() {
    try {
      sched = await apiFetch(
        "/api/v1/jobs/" + jobPath(jobName) + "/schedulability",
      );
    } catch (_) {
      sched = null;
    }
  }
  async function loadJob() {
    try {
      job = await apiFetch("/api/v1/jobs/" + jobPath(jobName));
    } catch (e) {
      job = null; // description just won't show; runs list is primary
      if (e instanceof ApiError && e.status === 404) notFound = true;
    }
  }
  onMount(() => {
    load();
    loadSched();
    loadJob();
  });
  $: jobName, load();
  $: jobName, loadSched();
  $: jobName, loadJob();
</script>

<div class="container">
  <AuthSetup />
  <div style="display:flex;align-items:center;gap:1rem;margin-bottom:1rem">
    <a href="#/">{$t("jobDetail.back")}</a>
    <h1>{jobName}</h1>
  </div>
  {#if job?.description}
    <p class="meta" style="margin:-0.5rem 0 1rem">{job.description}</p>
  {/if}
  <div style="border-bottom:1px solid var(--border);margin-bottom:1.5rem">
    <a href="#/jobs/{encodeURIComponent(jobName)}" class="tab-link tab-active">{$t("jobDetail.history")}</a>
    {#if canRun}
      <a href="#/jobs/{encodeURIComponent(jobName)}/run" class="tab-link">{$t("jobDetail.run")}</a>
    {:else}
      <span class="tab-link" aria-disabled="true" title={($locale, requiresText("run.trigger", jobName))} style="opacity:0.5;cursor:not-allowed">{$t("jobDetail.run")}</span>
    {/if}
    <a href="#/jobs/{encodeURIComponent(jobName)}/yaml" class="tab-link">{$t("common.yaml")}</a>
  </div>
  {#if sched && !sched.satisfiable}
    <div class="banner-warn" role="alert">
      {$t("jobDetail.unschedulable", { reason: sched.reason })}
    </div>
  {/if}
  {#if sched && sched.ignoredOnHost && sched.ignoredOnHost.length}
    <div class="banner-info" role="note" data-testid="ignored-on-host">
      {$t("jobDetail.ignoredOnHost")}
      <ul style="margin:0.25rem 0 0 1.25rem;padding:0">
        {#each sched.ignoredOnHost as p}<li>{p}</li>{/each}
      </ul>
    </div>
  {/if}
  {#if loading}<div class="loading">{$t("common.loading")}</div>
  {:else if notFound}<div class="error">{$t("jobDetail.notFound")}</div>
  {:else if error}<div class="error">{error}</div>
  {:else if !runs.length}<div class="empty">{$t("jobDetail.noRuns")}</div>
  {:else}
    <table>
      <thead>
        <tr>
          <th>{$t("jobDetail.runId")}</th>
          <th>{$t("common.status")}</th>
          <th>{$t("jobDetail.triggeredBy")}</th>
          <th>{$t("common.created")}</th>
          {#if hasParams}<th>{$t("jobDetail.params")}</th>{/if}
          <th></th>
        </tr>
      </thead>
      <tbody>
        {#each runs as r (r.id)}
          <tr>
            <td><a href="#/runs/{r.id}">{r.displayName || r.id.slice(0, 8) + '…'}</a>{#if r.displayName}<div class="meta" title={r.id}>{r.id.slice(0, 8)}…</div>{/if}</td>
            <td><span class={statusBadge(r.status)}>{statusLabel(r.status, $locale)}</span></td>
            <td class="meta">{r.triggeredBy}</td>
            <td class="meta">{fmtRelative(r.createdAt, $locale)}</td>
            {#if hasParams}
              <td class="params-cell">
                {#if r.params && Object.keys(r.params).length}
                  {#each Object.entries(r.params) as [k, v]}
                    <span class="param-tag"
                      ><span class="param-key">{k}</span><span class="param-sep">=</span><span class="param-val">{v}</span></span
                    >
                  {/each}
                {:else}
                  <span class="meta">—</span>
                {/if}
              </td>
            {/if}
            <td><a href="#/runs/{r.id}" class="btn">{$t("jobDetail.logs")}</a></td>
          </tr>
        {/each}
      </tbody>
    </table>

  {/if}
</div>

<style>
  .params-cell {
    display: flex;
    flex-wrap: wrap;
    gap: 0.3rem;
    align-items: center;
    max-width: 360px;
  }
  .param-tag {
    display: inline-flex;
    align-items: center;
    background: var(--surface2, rgba(128, 128, 128, 0.12));
    border-radius: 4px;
    font-size: 0.75rem;
    font-family: monospace;
    padding: 0.1rem 0.35rem;
    white-space: nowrap;
    max-width: 200px;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .param-key {
    color: var(--text-muted);
  }
  .param-sep {
    color: var(--text-muted);
    margin: 0 0.1rem;
  }
  .param-val {
    color: var(--text);
    font-weight: 500;
  }
</style>
