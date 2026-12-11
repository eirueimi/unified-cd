<script>
  import { onMount } from 'svelte';
  import AuthSetup from '../components/AuthSetup.svelte';
  import { apiFetch } from '../lib/api.js';
  import { fmtTime } from '../lib/utils.js';
  import { locale, t } from '../lib/i18n.js';

  let secrets = [], loading = true, error = '';

  const scopeBadge = {
    global: 'badge badge-queued',
    job:    'badge badge-running',
    agent:  'badge badge-success',
  };

  async function load() {
    loading = true; error = '';
    try { secrets = await apiFetch('/api/v1/secrets'); }
    catch (e) { error = e.message; }
    finally { loading = false; }
  }
  onMount(load);
</script>

<div class="container">
  <AuthSetup />
  <h1>{$t('secrets.title')}</h1>
  {#if loading}<div class="loading">{$t('common.loading')}</div>
  {:else if error}<div class="error">{error}</div>
  {:else if !secrets.length}<div class="empty">{$t('secrets.empty')}</div>
  {:else}
  <table>
    <thead>
      <tr><th>{$t('common.name')}</th><th>{$t('secrets.scope')}</th><th>{$t('secrets.scopeRef')}</th><th>{$t('common.created')}</th></tr>
    </thead>
    <tbody>
      {#each secrets as s (s.id)}
        <tr>
          <td>{s.name}</td>
          <td><span class={scopeBadge[s.scope] || 'badge badge-pending'}>{s.scope}</span></td>
          <td class="meta">{s.scopeRef || '—'}</td>
          <td class="meta">{fmtTime(s.createdAt, $locale)}</td>
        </tr>
      {/each}
    </tbody>
  </table>
  {/if}
</div>
