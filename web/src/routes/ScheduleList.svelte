<script>
  import { onMount } from 'svelte';
  import AuthSetup from '../components/AuthSetup.svelte';
  import { apiFetch } from '../lib/api.js';
  import { fmtRelative, fmtTime } from '../lib/utils.js';
  import { locale, t } from '../lib/i18n.js';

  let schedules = [], loading = true, error = '';

  async function load() {
    loading = true; error = '';
    try { schedules = await apiFetch('/api/v1/schedules'); }
    catch (e) { error = e.message; }
    finally { loading = false; }
  }
  onMount(load);
</script>

<div class="container">
  <AuthSetup />
  <h1>{$t('schedules.title')}</h1>
  {#if loading}<div class="loading">{$t('common.loading')}</div>
  {:else if error}<div class="error">{error}</div>
  {:else if !schedules.length}<div class="empty">{$t('schedules.empty')}</div>
  {:else}
  <table>
    <thead>
      <tr><th>{$t('common.name')}</th><th>{$t('schedules.cron')}</th><th>{$t('common.job')}</th><th>{$t('schedules.lastFired')}</th><th>{$t('common.updated')}</th></tr>
    </thead>
    <tbody>
      {#each schedules as s (s.name)}
        <tr>
          <td>{s.name}</td>
          <td><code>{s.cron}</code></td>
          <td><a href="#/jobs/{encodeURIComponent(s.jobName)}">{s.jobName}</a></td>
          <td class="meta">{s.lastFiredAt ? fmtRelative(s.lastFiredAt, $locale) : '—'}</td>
          <td class="meta">{fmtTime(s.updatedAt, $locale)}</td>
        </tr>
      {/each}
    </tbody>
  </table>
  {/if}
</div>
