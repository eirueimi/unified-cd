<script>
  import { onMount } from 'svelte';
  import AuthSetup from '../components/AuthSetup.svelte';
  import { apiFetch } from '../lib/api.js';
  import { fmtTime } from '../lib/utils.js';
  import { locale, t } from '../lib/i18n.js';

  let webhooks = [], loading = true, error = '';

  async function load() {
    loading = true; error = '';
    try { webhooks = await apiFetch('/api/v1/webhooks'); }
    catch (e) { error = e.message; }
    finally { loading = false; }
  }

  function copyEndpoint(name) {
    navigator.clipboard.writeText('/webhook/' + name).catch(() => {});
  }

  onMount(load);
</script>

<div class="container">
  <AuthSetup />
  <h1>{$t('webhooks.title')}</h1>
  {#if loading}<div class="loading">{$t('common.loading')}</div>
  {:else if error}<div class="error">{error}</div>
  {:else if !webhooks.length}<div class="empty">{$t('webhooks.empty')}</div>
  {:else}
  <table>
    <thead>
      <tr><th>{$t('common.name')}</th><th>{$t('webhooks.triggerJob')}</th><th>{$t('webhooks.auth')}</th><th>{$t('webhooks.endpoint')}</th><th>{$t('common.updated')}</th></tr>
    </thead>
    <tbody>
      {#each webhooks as w (w.name)}
        <tr>
          <td>{w.name}</td>
          <td><a href="#/jobs/{encodeURIComponent(w.jobName)}">{w.jobName}</a></td>
          <td><span class="badge badge-running">{w.authType || $t('webhooks.authNone')}</span></td>
          <td>
            <code class="meta" style="font-size:0.8rem">/webhook/{w.name}</code>
            <button class="btn" style="padding:0.15rem 0.4rem;font-size:0.75rem;margin-left:0.25rem" on:click={() => copyEndpoint(w.name)}>{$t('webhooks.copy')}</button>
          </td>
          <td class="meta">{fmtTime(w.updatedAt, $locale)}</td>
        </tr>
      {/each}
    </tbody>
  </table>
  {/if}
</div>
