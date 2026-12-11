<script>
  import { onMount } from 'svelte';
  import AuthSetup from '../components/AuthSetup.svelte';
  import { apiFetch, grants } from '../lib/api.js';
  import { allows } from '../lib/authz.js';
  import { fmtRelative } from '../lib/utils.js';
  import { locale, t } from '../lib/i18n.js';
  import { fmtBytes, aggregateVolume } from '../lib/volumes.js';

  let decls = [], agents = [], loading = true, error = '', agentsError = '';
  let expanded = {};

  // Per-agent columns need agent.read; without it the page is declarations only.
  $: canAgents = allows($grants, 'agent.read');
  $: summaries = Object.fromEntries(decls.map((d) => [d.name, aggregateVolume(d.name, agents)]));

  async function load() {
    loading = true; error = ''; agentsError = '';
    try {
      decls = (await apiFetch('/api/v1/agent-volumes')) || [];
    } catch (e) {
      error = e.message;
      decls = [];
      loading = false;
      return;
    }
    agents = [];
    if (canAgents) {
      try {
        agents = (await apiFetch('/api/v1/agents')) || [];
      } catch (e) { agentsError = e.message; }
    }
    loading = false;
  }

  function toggle(name) {
    if (!canAgents || agentsError) return;
    expanded = { ...expanded, [name]: !expanded[name] };
  }

  onMount(load);
</script>

<div class="container">
  <AuthSetup />
  <h1>{$t('volumes.title')}</h1>
  {#if loading}<div class="loading">{$t('common.loading')}</div>
  {:else if error}<div class="error">{error}</div>
  {:else if !decls.length}<div class="empty">{$t('volumes.empty')}</div>
  {:else}
  {#if agentsError}<div class="error" style="margin-bottom:0.75rem">{$t('volumes.agentsError', { error: agentsError })}</div>{/if}
  <table class="cards">
    <thead>
      <tr>
        <th>{$t('common.volume')}</th><th>{$t('common.mode')}</th><th>{$t('common.size')}</th><th>{$t('volumes.selector')}</th><th>{$t('volumes.reclaim')}</th>
        {#if canAgents}<th>{$t('common.agents')}</th><th>{$t('volumes.totalUsed')}</th><th>{$t('volumes.largest')}</th>{/if}
      </tr>
    </thead>
    <tbody>
      {#each decls as d (d.name)}
        {@const s = summaries[d.name]}
        <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_noninteractive_element_interactions -->
        <tr class:clickable={canAgents} on:click={() => toggle(d.name)}>
          <td data-label={$t('common.volume')} style="font-family:monospace;font-size:0.85rem">
            <span>{#if canAgents && !agentsError}<button type="button" class="vol-toggle" aria-expanded={!!expanded[d.name]} aria-label={$t('volumes.toggleAgents', { name: d.name })}>{expanded[d.name] ? '▾' : '▸'}</button> {/if}<span>{d.name}</span></span>
          </td>
          <td data-label={$t('common.mode')}><span>{d.spec?.mode ?? '—'}</span></td>
          <td data-label={$t('common.size')}><span>{d.spec?.size ?? '—'}</span></td>
          <td data-label={$t('volumes.selector')}><span>{(d.spec?.agentSelector || []).join(', ') || '—'}</span></td>
          <td data-label={$t('volumes.reclaim')}><span>{d.spec?.reclaimPolicy || 'Retain'}</span></td>
          {#if canAgents && agentsError}
            <td data-label={$t('common.agents')}><span>—</span></td>
            <td data-label={$t('volumes.totalUsed')}><span>—</span></td>
            <td data-label={$t('volumes.largest')}><span>—</span></td>
          {:else if canAgents}
            <td data-label={$t('common.agents')}><span>{s.ready} / {s.asked}</span></td>
            <td data-label={$t('volumes.totalUsed')}>
              <span>{fmtBytes(s.totalUsed)}{#if s.totalUsed != null && s.measured < s.asked} <span class="meta">{$t('volumes.measuredOf', { measured: s.measured, asked: s.asked })}</span>{/if}</span>
            </td>
            <td data-label={$t('volumes.largest')}>
              <span>
                {#if s.largest}
                  <a href={`#/agents/${s.largest.agentId}`} on:click|stopPropagation>{s.largest.agentId}</a> {fmtBytes(s.largest.usedBytes)}
                {:else}—{/if}
              </span>
            </td>
          {/if}
        </tr>
        {#if canAgents && !agentsError && expanded[d.name]}
          <tr class="vol-detail">
            <td colspan="8">
              <div style="width:100%">
                {#if !s.perAgent.length}
                  <div class="empty">{$t('volumes.noneAsked')}</div>
                {:else}
                  <table class="cards">
                    <thead><tr><th>{$t('common.agent')}</th><th>{$t('common.state')}</th><th>{$t('common.used')}</th><th>{$t('common.diskFree')}</th><th>{$t('common.measured')}</th></tr></thead>
                    <tbody>
                      {#each s.perAgent as a (a.agentId)}
                        <tr class:vol-offline={!a.online}>
                          <td data-label={$t('common.agent')} style="font-family:monospace;font-size:0.85rem">
                            <span><a href={`#/agents/${a.agentId}`}>{a.agentId}</a>{#if !a.online} <span class="badge badge-failed">{$t('common.offline')}</span>{/if}</span>
                          </td>
                          <td data-label={$t('common.state')}>
                            <span>
                              {#if a.ready}<span class="badge badge-success">{$t('common.ready')}</span>
                              {:else}<span class="badge badge-failed">{$t('common.notReady')}</span>{#if a.reason} <span class="meta">{a.reason}</span>{/if}{/if}
                            </span>
                          </td>
                          <td data-label={$t('common.used')}><span>{fmtBytes(a.usedBytes)}</span></td>
                          <td data-label={$t('common.diskFree')} class:vol-blocked={a.claimBlocked}><span>{a.freeBytes != null && a.totalBytes != null ? fmtBytes(a.freeBytes) + ' / ' + fmtBytes(a.totalBytes) : '—'}</span></td>
                          <td data-label={$t('common.measured')} class="meta"><span>{a.measuredAt ? fmtRelative(a.measuredAt, $locale) : '—'}</span></td>
                        </tr>
                      {/each}
                    </tbody>
                  </table>
                {/if}
              </div>
            </td>
          </tr>
        {/if}
      {/each}
    </tbody>
  </table>
  {/if}
</div>

<style>
  tr.clickable { cursor: pointer; }
  tr.vol-offline { opacity: 0.55; }
  /* Phone card layout only: on desktop the detail cell must stay a colspan table cell. */
  @media (max-width: 640px) {
    tr.vol-detail td { display: block; font-weight: normal; color: inherit; text-align: left; border-bottom: none; }
    tr.vol-detail td::before { display: none; }
  }
  .vol-toggle { background: none; border: none; padding: 0; color: var(--text-muted); cursor: pointer; font: inherit; }
</style>
