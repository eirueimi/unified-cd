<script>
  import { onMount } from 'svelte';
  import AuthSetup from '../components/AuthSetup.svelte';
  import { apiFetch } from '../lib/api.js';
  import { fmtRelative } from '../lib/utils.js';
  import { locale } from '../lib/i18n.js';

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
  function containerNames(t) {
    const names = (t.spec?.template?.containers || []).map((c) => c.name).filter(Boolean);
    return [...names.filter((n) => n === 'job'), ...names.filter((n) => n !== 'job')];
  }

  onMount(load);
</script>

<div class="container">
  <AuthSetup />
  <h1>Pod templates</h1>
  {#if loading}<div class="loading">Loading...</div>
  {:else if error}<div class="error">{error}</div>
  {:else if !templates.length}<div class="empty">No pod templates. Apply one with unified-cli apply -f podtemplate.yaml.</div>
  {:else}
  <table class="cards">
    <thead>
      <tr><th>Name</th><th>Class</th><th>Containers</th><th>Service account</th><th>Updated</th></tr>
    </thead>
    <tbody>
      {#each templates as t (t.name)}
        <tr>
          <td data-label="Name" style="font-family:monospace;font-size:0.85rem"><span>{t.name}</span></td>
          <td data-label="Class">
            <span>
              {#if t.class === 'kubernetes-only'}
                Kubernetes-only{#if t.reason}<br /><span class="meta">{t.reason}</span>{/if}
              {:else}Portable{/if}
            </span>
          </td>
          <td data-label="Containers"><span>{containerNames(t).join(', ') || '—'}</span></td>
          <td data-label="Service account"><span>{t.spec?.template?.serviceAccountName || '—'}</span></td>
          <td data-label="Updated" class="meta"><span>{t.updatedAt ? fmtRelative(t.updatedAt, $locale) : '—'}</span></td>
        </tr>
      {/each}
    </tbody>
  </table>
  {/if}
</div>
