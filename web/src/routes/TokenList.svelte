<script>
  import { onMount } from 'svelte';
  import AuthSetup from '../components/AuthSetup.svelte';
  import { apiFetch, grants, currentUser } from '../lib/api.js';
  import { allows, requiresText } from '../lib/authz.js';
  import { fmtTime } from '../lib/utils.js';
  import { locale, t, translate } from '../lib/i18n.js';

  let tokens = [], loading = true, error = '', createError = '';
  let newName = '', newExpiry = '', newRole = '', newAccount = '';
  let createdToken = null;
  let chosenPerms = [];

  // The server enforces the ceiling (a role above the caller's own, or a
  // permission the caller does not hold, is a 400); the form only offers what
  // the caller can legitimately pick.
  const ROLES = ['viewer', 'developer', 'admin'];
  $: myRank = ROLES.indexOf($currentUser?.role) + 1;
  $: roleOptions = $currentUser ? ROLES.filter((_, i) => i + 1 <= myRank) : ROLES;
  $: heldPerms = $grants
    ? [...new Set([...($grants.global || []), ...Object.values($grants.folders || {}).flat()])].sort()
    : [];
  // serviceaccount.token alone may issue tokens for service accounts.
  $: canCreate = allows($grants, 'token.create') || allows($grants, 'serviceaccount.token');
  $: canManage = $grants != null && allows($grants, 'token.manage');
  // Minting a token for a service account needs token.manage or
  // serviceaccount.token; the server enforces it.
  $: canPickAccount = $grants != null && (canManage || allows($grants, 'serviceaccount.token'));

  async function load() {
    loading = true; error = '';
    try { tokens = await apiFetch('/api/v1/tokens'); }
    catch (e) { error = e.message; }
    finally { loading = false; }
  }

  async function create() {
    createError = ''; createdToken = null;
    const name = newName.trim();
    if (!name) { createError = translate('tokenList.enterName'); return; }
    try {
      const body = { name };
      if (newExpiry.trim()) body.expiresIn = newExpiry.trim();
      if (canPickAccount && newAccount.trim()) body.account = newAccount.trim();
      if (chosenPerms.length) body.permissions = chosenPerms;
      else if (newRole) body.role = newRole;
      const resp = await apiFetch('/api/v1/tokens', {
        method: 'POST',
        body: JSON.stringify(body),
      });
      createdToken = resp.token;
      newName = ''; newExpiry = ''; newRole = ''; newAccount = ''; chosenPerms = [];
      await load();
    } catch (e) { createError = e.message; }
  }

  async function remove(id) {
    if (!confirm(translate('tokenList.confirmDelete'))) return;
    try {
      await apiFetch(`/api/v1/tokens/${id}`, { method: 'DELETE' });
      await load();
    } catch (e) { error = e.message; }
  }

  function copyToken() {
    navigator.clipboard.writeText(createdToken).catch(() => {});
  }

  onMount(load);
</script>

<div class="container">
  <AuthSetup />
  <h1>{$t('tokenList.title')}</h1>

  {#if createdToken}
  <div class="card" style="margin-bottom:1rem;border-color:var(--success)">
    <h2 style="color:var(--success)">{$t('tokenList.issued')}</h2>
    <p style="font-size:0.8rem;color:var(--text-muted);margin-bottom:0.5rem">
      {$t('tokenList.shownOnce')}
    </p>
    <div style="display:flex;gap:0.5rem;align-items:center">
      <code style="flex:1;background:var(--bg-inset);padding:0.5rem;border-radius:4px;word-break:break-all;font-size:0.85rem">{createdToken}</code>
      <button class="btn" on:click={copyToken}>{$t('common.copy')}</button>
      <button class="btn btn-danger" on:click={() => createdToken = null}>{$t('common.close')}</button>
    </div>
  </div>
  {/if}

  <div class="card" style="margin-bottom:1rem">
    <h2>{$t('tokenList.issueNew')}</h2>
    <div style="display:flex;gap:0.5rem;margin-top:0.75rem;flex-wrap:wrap">
      <input class="token-input" bind:value={newName} placeholder={$t('tokenList.namePlaceholder')} style="flex:2;min-width:150px"/>
      <input class="token-input" bind:value={newExpiry} placeholder={$t('tokenList.expiryPlaceholder')} style="flex:1;min-width:120px"/>
      {#if canPickAccount}
      <input class="token-input" bind:value={newAccount} placeholder={$t('tokenList.accountPlaceholder')} style="flex:2;min-width:150px"/>
      {/if}
      <select class="token-input" bind:value={newRole} style="flex:1;min-width:120px" disabled={chosenPerms.length > 0} title={$t('tokenList.roleTitle')}>
        <option value="">{$t('tokenList.roleDefault')}</option>
        {#each roleOptions as r}<option value={r}>{r}</option>{/each}
      </select>
      <button class="btn" disabled={!canCreate} title={canCreate ? '' : requiresText('token.create', undefined, $locale)} on:click={create}>{$t('tokenList.issue')}</button>
    </div>
    {#if heldPerms.length}
    <fieldset style="margin-top:0.75rem;border:1px solid var(--border);border-radius:4px;padding:0.5rem">
      <legend class="meta" style="font-size:0.8rem">{$t('tokenList.limitPerms')}</legend>
      <div style="display:flex;flex-wrap:wrap;gap:0.25rem 1rem">
        {#each heldPerms as p (p)}
          <label style="font-size:0.8rem;cursor:pointer"><input type="checkbox" value={p} bind:group={chosenPerms} /> {p}</label>
        {/each}
      </div>
    </fieldset>
    {/if}
    {#if createError}<div class="error" style="margin-top:0.5rem">{createError}</div>{/if}
  </div>

  {#if loading}<div class="loading">{$t('common.loading')}</div>
  {:else if error}<div class="error">{error}</div>
  {:else if !tokens.length}<div class="empty">{$t('tokenList.empty')}</div>
  {:else}
  <h2 style="margin-bottom:0.5rem">{canManage ? $t('tokenList.allTokens') : $t('tokenList.yourTokens')}</h2>
  <table>
    <thead>
      <tr>
        <th>{$t('common.name')}</th>
        <th>{$t('tokenList.account')}</th>
        {#if canManage}<th>{$t('tokenList.owner')}</th>{/if}
        <th>{$t('tokenList.role')}</th>
        <th>{$t('common.created')}</th>
        <th>{$t('tokenList.expires')}</th>
        <th></th>
      </tr>
    </thead>
    <tbody>
      {#each tokens as tk (tk.id)}
        <tr>
          <td>{tk.name}</td>
          <td class="meta">{tk.account || '—'}</td>
          {#if canManage}<td class="meta">{tk.owner || '—'}</td>{/if}
          <td class="meta">{tk.role || (tk.permissions ? tk.permissions.join(', ') : '')}</td>
          <td class="meta">{fmtTime(tk.createdAt, $locale)}</td>
          <td class="meta">{tk.expiresAt ? fmtTime(tk.expiresAt, $locale) : $t('tokenList.noExpiry')}</td>
          <td>
            <button class="btn btn-danger" on:click={() => remove(tk.id)}>{$t('common.delete')}</button>
          </td>
        </tr>
      {/each}
    </tbody>
  </table>
  {/if}
</div>
