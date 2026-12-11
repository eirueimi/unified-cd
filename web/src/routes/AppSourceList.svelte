<script>
  import { onMount } from 'svelte';
  import AuthSetup from '../components/AuthSetup.svelte';
  import { apiFetch, grants } from '../lib/api.js';
  import { allows } from '../lib/authz.js';
  import { fmtRelative } from '../lib/utils.js';
  import { locale, t } from '../lib/i18n.js';

  // The API never returns credentials, but strip any userinfo defensively so a
  // credential-bearing URL (or error text) can never be rendered.
  const safeUrl = (u) => (u || '').replace(/^([a-zA-Z][a-zA-Z0-9+.-]*:\/\/)[^/@\s]*@/, '$1');
  const safeText = (t) => (t || '').replace(/([a-zA-Z][a-zA-Z0-9+.-]*:\/\/)[^/@\s]+@/g, '$1***@');

  let sources = [], loading = true, error = '';
  // Sync outcome kept as data (source name, server text, fallback key) so the
  // message follows a language switch.
  let syncErr = null;
  let syncing = {};
  // Sync is a global-only permission: hidden, not disabled, without it.
  $: canSync = allows($grants, 'appsource.write');

  const POLL_MS = 1500;
  const TIMEOUT_MS = 60000;

  async function load() {
    loading = true; error = ''; syncErr = null;
    try { sources = await apiFetch('/api/v1/appsources'); }
    catch (e) { error = e.message; }
    finally { loading = false; }
  }

  async function sync(name) {
    syncing = { ...syncing, [name]: true };
    error = ''; syncErr = null;
    try {
      await apiFetch(`/api/v1/appsources/${name}/sync`, { method: 'POST' });
      const started = Date.now();
      // Poll until the row leaves the Syncing state, or bail out at the timeout.
      while (Date.now() - started < TIMEOUT_MS) {
        await new Promise((r) => setTimeout(r, POLL_MS));
        sources = await apiFetch('/api/v1/appsources');
        const s = sources.find((x) => x.name === name);
        if (!s || s.syncStatus !== 'Syncing') break;
      }
      const s = sources.find((x) => x.name === name);
      if (s && s.syncStatus === 'Failed') {
        syncErr = { name, text: s.lastError, key: 'appSources.syncFailed' };
      } else if (s && s.syncStatus === 'Syncing') {
        syncErr = { name, text: '', key: 'appSources.syncTimeout' };
      }
    } catch (e) { error = e.message; }
    finally { syncing = { ...syncing, [name]: false }; }
  }

  onMount(load);
</script>

<div class="container">
  <AuthSetup />
  <h1>{$t('appSources.title')}</h1>
  {#if error}<div class="error" style="margin-bottom:0.75rem">{error}</div>
  {:else if syncErr}<div class="error" style="margin-bottom:0.75rem">{syncErr.name}: {syncErr.text || $t(syncErr.key)}</div>{/if}
  {#if loading}<div class="loading">{$t('common.loading')}</div>
  {:else if !sources.length}<div class="empty">{$t('appSources.empty')}</div>
  {:else}
  <table>
    <thead>
      <tr><th>{$t('common.name')}</th><th>{$t('appSources.repo')}</th><th>{$t('appSources.ref')}</th><th>{$t('appSources.path')}</th><th>{$t('common.status')}</th><th>{$t('appSources.lastSynced')}</th><th>{$t('appSources.commit')}</th><th></th></tr>
    </thead>
    <tbody>
      {#each sources as s (s.name)}
        <tr>
          <td>{s.name}</td>
          <td><a href={safeUrl(s.repoURL)} target="_blank" rel="noreferrer">{safeUrl(s.repoURL).replace(/^https?:\/\//, '')}</a></td>
          <td><code>{s.targetRevision}</code></td>
          <td class="meta">{s.path || '/'}</td>
          <td>
            {#if s.syncStatus === 'Failed'}
              <span class="badge badge-failed" title={safeText(s.lastError)}>{$t('status.Failed')}</span>
            {:else if s.syncStatus === 'Syncing' || syncing[s.name]}
              <span class="badge badge-running">{$t('appSources.syncing')}</span>
            {:else if s.syncStatus === 'Synced'}
              <span class="badge badge-success">{$t('appSources.synced')}</span>
            {:else}
              <span class="meta">—</span>
            {/if}
          </td>
          <td class="meta">{s.lastSyncedAt ? fmtRelative(s.lastSyncedAt, $locale) : '—'}</td>
          <td><code class="meta">{s.lastCommit ? s.lastCommit.slice(0, 7) : '—'}</code></td>
          <td>
            {#if canSync}
            <button class="btn" disabled={syncing[s.name]} on:click={() => sync(s.name)}>
              {syncing[s.name] ? '...' : $t('appSources.sync')}
            </button>
            {/if}
          </td>
        </tr>
      {/each}
    </tbody>
  </table>
  {/if}
</div>
