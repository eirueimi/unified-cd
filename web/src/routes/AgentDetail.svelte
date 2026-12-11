<script>
  import AuthSetup from '../components/AuthSetup.svelte';
  import { apiFetch, grants } from '../lib/api.js';
  import { allows } from '../lib/authz.js';
  import { statusBadge, statusLabel, fmtRelative } from '../lib/utils.js';
  import { locale, t } from '../lib/i18n.js';
  import { fmtBytes, isOnline, isK8sAgent, volumeRows } from '../lib/volumes.js';

  export let params;
  $: agentId = params.id;

  let agent = null, runs = [], loading = true, error = '';
  let declsByName = {};

  $: canReadDecls = allows($grants, 'agentvolume.read');
  $: rows = volumeRows(agent, declsByName);

  async function loadDecls() {
    declsByName = {};
    if (!canReadDecls) return;
    try {
      const list = await apiFetch('/api/v1/agent-volumes') || [];
      declsByName = Object.fromEntries(list.map((d) => [d.name, d]));
    } catch (e) {
      declsByName = {};
    }
  }

  async function load() {
    loading = true; error = '';
    try {
      agent = await apiFetch('/api/v1/agents/' + encodeURIComponent(agentId));
    } catch (e) {
      if (e.message === 'agent not found') {
        agent = null;
      } else {
        error = e.message;
        loading = false;
        return;
      }
    }
    if (agent !== null) {
      try {
        runs = await apiFetch('/api/v1/agents/' + encodeURIComponent(agentId) + '/runs') || [];
      } catch (e) {
        runs = [];
      }
      if ((agent.volumeStatus || []).length > 0) await loadDecls();
    }
    loading = false;
  }

  $: agentId, load();
</script>

<div class="container">
  <AuthSetup />
  <div style="display:flex;align-items:center;gap:1rem;margin-bottom:1rem">
    <a href="#/agents">{$t('agentDetail.back')}</a>
    <h1>{agentId}</h1>
    {#if agent}
      <span class={isOnline(agent.lastSeenAt) ? 'badge badge-success' : 'badge badge-failed'}>
        {isOnline(agent.lastSeenAt) ? $t('common.online') : $t('common.offline')}
      </span>
    {/if}
  </div>

  {#if loading}<div class="loading">{$t('common.loading')}</div>
  {:else if error}<div class="error">{error}</div>
  {:else if !agent}<div class="empty">{$t('agentDetail.removed')}</div>
  {:else}

  <div class="card grid-2" style="margin-bottom:1rem">
    <div><div class="meta">{$t('common.hostname')}</div><div style="font-family:monospace;font-size:0.85rem">{agent.hostname}</div></div>
    <div><div class="meta">{$t('common.os')}</div><div>{agent.os}</div></div>
    <div><div class="meta">{$t('agentDetail.version')}</div><div style="font-family:monospace;font-size:0.85rem">{agent.version || '—'}</div></div>
    <div><div class="meta">{$t('common.lastSeen')}</div><div>{fmtRelative(agent.lastSeenAt, $locale)}</div></div>
  </div>

  {#if (agent.labels || []).length > 0}
  <div class="card" style="margin-bottom:1rem">
    <div class="meta" style="margin-bottom:0.5rem">{$t('common.labels')}</div>
    <div style="display:flex;flex-wrap:wrap;gap:0.4rem">
      {#each agent.labels as label}
        <span style="background:var(--bg-elev);border:1px solid var(--border);padding:0.15rem 0.6rem;border-radius:1rem;font-size:0.8rem;font-family:monospace">{label}</span>
      {/each}
    </div>
  </div>
  {/if}

  {#if rows.length > 0}
  <div class="card" style="margin-bottom:1rem">
    <div class="meta" style="margin-bottom:0.5rem">{$t('common.volumes')}</div>
    <table class="cards">
      <thead><tr><th>{$t('common.volume')}</th><th>{$t('common.mode')}</th><th>{$t('common.state')}</th><th>{$t('common.used')}</th><th>{$t('common.size')}</th><th>{$t('common.diskFree')}</th><th>{$t('common.measured')}</th></tr></thead>
      <tbody>
        {#each rows as r (r.name)}
          <tr>
            <td data-label={$t('common.volume')} style="font-family:monospace;font-size:0.85rem"><span>{r.name}</span></td>
            <td data-label={$t('common.mode')}><span>{r.mode ?? '—'}</span></td>
            <td data-label={$t('common.state')}>
              <span>
                {#if r.ready}<span class="badge badge-success">{$t('common.ready')}</span>
                {:else}<span class="badge badge-failed">{$t('common.notReady')}</span>{#if r.reason} <span class="meta">{r.reason}</span>{/if}{/if}
              </span>
            </td>
            <td data-label={$t('common.used')}><span>{#if isK8sAgent(agent)}{fmtBytes(r.usedBytes)}{#if r.overSize} <span class="vol-blocked" title={$t('agentDetail.overSize')}>⚠</span>{/if}{:else}—{/if}</span></td>
            <td data-label={$t('common.size')}><span>{r.size ?? '—'}</span></td>
            <td data-label={$t('common.diskFree')} class:vol-blocked={r.claimBlocked}><span>{r.freeBytes != null && r.totalBytes != null ? fmtBytes(r.freeBytes) + ' / ' + fmtBytes(r.totalBytes) : '—'}</span></td>
            <td data-label={$t('common.measured')} class="meta"><span>{r.measuredAt ? fmtRelative(r.measuredAt, $locale) : '—'}</span></td>
          </tr>
        {/each}
      </tbody>
    </table>
  </div>
  {/if}

  {#if agent.env && Object.keys(agent.env).length > 0}
  <div class="card" style="margin-bottom:1rem">
    <div class="meta" style="margin-bottom:0.5rem">{$t('agentDetail.environment')}</div>
    <table>
      <thead><tr><th>{$t('agentDetail.key')}</th><th>{$t('agentDetail.value')}</th></tr></thead>
      <tbody>
        {#each Object.entries(agent.env).sort() as [k, v]}
          <tr>
            <td style="font-family:monospace;font-size:0.8rem;white-space:nowrap">{k}</td>
            <td style="font-family:monospace;font-size:0.8rem;word-break:break-all">{v}</td>
          </tr>
        {/each}
      </tbody>
    </table>
  </div>
  {/if}

  <div class="card">
    <div class="meta" style="margin-bottom:0.5rem">{$t('agentDetail.recentRuns')}</div>
    {#if !runs.length}
      <div class="empty">{$t('agentDetail.noRuns')}</div>
    {:else}
      <table>
        <thead><tr><th>{$t('agentDetail.runId')}</th><th>{$t('common.job')}</th><th>{$t('common.status')}</th><th>{$t('common.created')}</th></tr></thead>
        <tbody>
          {#each runs as r (r.id)}
            <tr style="cursor:pointer" on:click={() => window.location.hash = '/runs/' + r.id}>
              <td><a href="#/runs/{r.id}" style="font-family:monospace;font-size:0.8rem">{r.id.slice(0,8)}…</a></td>
              <td>{r.jobName}</td>
              <td><span class={statusBadge(r.status)}>{statusLabel(r.status, $locale)}</span></td>
              <td class="meta">{fmtRelative(r.createdAt, $locale)}</td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
  </div>

  {/if}
</div>
