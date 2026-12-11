<script>
  import { onMount } from 'svelte';
  import AuthSetup from '../components/AuthSetup.svelte';
  import { apiFetch, grants, currentUser } from '../lib/api.js';
  import { allows } from '../lib/authz.js';
  import { fmtTime } from '../lib/utils.js';
  import { locale, t, translate } from '../lib/i18n.js';

  let accounts = [], loading = true, error = '', actionError = '';

  async function load() {
    loading = true; error = '';
    try { accounts = (await apiFetch('/api/v1/accounts')) || []; }
    catch (e) { error = e.message; }
    finally { loading = false; }
  }

  // Service accounts are enabled and disabled in the controller config, so only
  // human accounts get the buttons.
  async function disable(a) {
    actionError = '';
    try {
      await apiFetch(`/api/v1/accounts/${encodeURIComponent(a.id)}/disable`, { method: 'POST' });
      await load();
    } catch (e) { actionError = e.message; }
  }

  async function enable(a) {
    actionError = '';
    try {
      await apiFetch(`/api/v1/accounts/${encodeURIComponent(a.id)}/enable`, { method: 'POST' });
      await load();
    } catch (e) { actionError = e.message; }
  }

  // Deleting removes the account with its PATs and sessions. It is not a ban: the
  // person can sign in again and gets a new, enabled account.
  async function remove(a) {
    if (!confirm(translate('accounts.confirmDelete', { name: a.name }))) return;
    actionError = '';
    try {
      await apiFetch(`/api/v1/accounts/${encodeURIComponent(a.id)}`, { method: 'DELETE' });
      await load();
    } catch (e) { actionError = e.message; }
  }

  // Permissive while grants load, like the other controls; the server decides.
  $: canManage = allows($grants, 'account.manage');

  onMount(load);
</script>

<div class="container">
  <AuthSetup />
  <h1>{$t('accounts.title')}</h1>
  {#if actionError}<div class="error" style="margin-bottom:0.5rem">{actionError}</div>{/if}
  {#if loading}<div class="loading">{$t('common.loading')}</div>
  {:else if error}<div class="error">{error}</div>
  {:else if !accounts.length}<div class="empty">{$t('accounts.empty')}</div>
  {:else}
  <table>
    <thead>
      <tr>
        <th>{$t('common.name')}</th>
        <th>{$t('accounts.kind')}</th>
        <th>{$t('common.status')}</th>
        <th>{$t('accounts.tokens')}</th>
        <th>{$t('common.lastSeen')}</th>
        <th></th>
      </tr>
    </thead>
    <tbody>
      {#each accounts as a (a.id)}
        <tr>
          <td>{a.name}</td>
          <td class="meta">{a.kind}</td>
          <td class="meta">{a.disabled ? $t('accounts.disabled') : $t('accounts.active')}</td>
          <td class="meta">{a.patCount ?? 0}</td>
          <td class="meta">{a.lastSeenAt ? fmtTime(a.lastSeenAt, $locale) : '—'}</td>
          <td>
            {#if a.kind === 'human'}
              {#if a.disabled}
                <button class="btn" on:click={() => enable(a)}>{$t('accounts.enable')}</button>
              {:else}
                <button class="btn btn-danger" on:click={() => disable(a)}>{$t('accounts.disable')}</button>
              {/if}
              {#if canManage && a.id !== $currentUser?.accountId}
                <button class="btn btn-danger" aria-label={$t('accounts.deleteLabel', { name: a.name })} on:click={() => remove(a)}>{$t('common.delete')}</button>
              {/if}
            {/if}
          </td>
        </tr>
      {/each}
    </tbody>
  </table>
  {/if}
</div>
