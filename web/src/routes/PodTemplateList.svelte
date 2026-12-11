<script>
  import { onMount } from 'svelte';
  import AuthSetup from '../components/AuthSetup.svelte';
  import { apiFetch } from '../lib/api.js';
  import { fmtRelative } from '../lib/utils.js';
  import { locale, t } from '../lib/i18n.js';

  let templates = [], loading = true, error = '';

  async function load() {
    loading = true; error = '';
    try {
      templates = (await apiFetch('/api/v1/pod-templates')) || [];
    } catch (e) {
      error = e.message;
      templates = [];
    }
    loading = false;
  }

  // Container names, with the "job" container first when present.
  function containerNames(tpl) {
    const names = (tpl.spec?.template?.containers || []).map((c) => c.name).filter(Boolean);
    return [...names.filter((n) => n === 'job'), ...names.filter((n) => n !== 'job')];
  }

  onMount(load);
</script>

<div class="container">
  <AuthSetup />
  <h1>{$t('podTemplates.title')}</h1>
  {#if loading}<div class="loading">{$t('common.loading')}</div>
  {:else if error}<div class="error">{error}</div>
  {:else if !templates.length}<div class="empty">{$t('podTemplates.empty')}</div>
  {:else}
  <table class="cards">
    <thead>
      <tr><th>{$t('common.name')}</th><th>{$t('podTemplates.class')}</th><th>{$t('podTemplates.containers')}</th><th>{$t('podTemplates.serviceAccount')}</th><th>{$t('common.updated')}</th></tr>
    </thead>
    <tbody>
      {#each templates as tpl (tpl.name)}
        <tr>
          <td data-label={$t('common.name')} style="font-family:monospace;font-size:0.85rem"><span>{tpl.name}</span></td>
          <td data-label={$t('podTemplates.class')}>
            <span>
              {#if tpl.class === 'kubernetes-only'}
                {$t('podTemplates.kubernetesOnly')}{#if tpl.reason}<br /><span class="meta">{tpl.reason}</span>{/if}
              {:else}{$t('podTemplates.portable')}{/if}
            </span>
          </td>
          <td data-label={$t('podTemplates.containers')}><span>{containerNames(tpl).join(', ') || '—'}</span></td>
          <td data-label={$t('podTemplates.serviceAccount')}><span>{tpl.spec?.template?.serviceAccountName || '—'}</span></td>
          <td data-label={$t('common.updated')} class="meta"><span>{tpl.updatedAt ? fmtRelative(tpl.updatedAt, $locale) : '—'}</span></td>
        </tr>
      {/each}
    </tbody>
  </table>
  {/if}
</div>
