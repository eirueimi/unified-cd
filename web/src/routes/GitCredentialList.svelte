<script>
  import { onMount } from 'svelte';
  import AuthSetup from '../components/AuthSetup.svelte';
  import { apiFetch } from '../lib/api.js';
  import { fmtTime } from '../lib/utils.js';
  import { locale, t } from '../lib/i18n.js';

  let creds = [], loading = true, error = '';

  async function load() {
    loading = true; error = '';
    try { creds = await apiFetch('/api/v1/gitcredentials'); }
    catch (e) { error = e.message; }
    finally { loading = false; }
  }
  onMount(load);
</script>

<div class="container">
  <AuthSetup />
  <h1>{$t('gitCredentials.title')}</h1>
  {#if loading}<div class="loading">{$t('common.loading')}</div>
  {:else if error}<div class="error">{error}</div>
  {:else if !creds.length}<div class="empty">{$t('gitCredentials.empty')}</div>
  {:else}
  <table>
    <thead>
      <tr><th>{$t('common.name')}</th><th>{$t('gitCredentials.host')}</th><th>{$t('gitCredentials.type')}</th><th>{$t('gitCredentials.secretRef')}</th><th>{$t('gitCredentials.controllerUse')}</th><th>{$t('gitCredentials.jobAccess')}</th><th>{$t('common.created')}</th></tr>
    </thead>
    <tbody>
      {#each creds as c (c.id)}
        <tr>
          <td>{c.name}</td>
          <td>{c.host}</td>
          <td>
            <span class="badge badge-success">{c.credType}</span>
            {#if c.credType === 'githubApp' && c.githubApp}
              <div class="meta">{$t('gitCredentials.appId', { id: c.githubApp.appId })}</div>
            {/if}
          </td>
          <td class="meta">{c.secretRef}</td>
          <td class="meta">{c.controllerUse ? $t('gitCredentials.yes') : $t('gitCredentials.no')}</td>
          <td class="meta">
            {#if c.jobAccess}
              <div>{$t('gitCredentials.folders', { list: (c.jobAccess.folders || []).join(', ') })}</div>
              <div>{$t('gitCredentials.repositories', { list: (c.jobAccess.repositories || []).join(', ') })}</div>
            {:else}
              {$t('gitCredentials.accessNone')}
            {/if}
          </td>
          <td class="meta">{fmtTime(c.createdAt, $locale)}</td>
        </tr>
      {/each}
    </tbody>
  </table>
  {/if}
</div>
