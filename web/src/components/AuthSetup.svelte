<script>
  import { t } from '../lib/i18n.js';
  import { token, serverURL, browserSSOEnabled, allowTokenEntry, currentUser, saveAuth } from '../lib/api.js';

  let localToken = $token;
  let localServer = $serverURL;
  let saveError = '';
  let saving = false;

  async function save() {
    saveError = '';
    saving = true;
    token.set(localToken);
    serverURL.set(localServer);
    saveAuth(localToken, localServer);
    try {
      const headers = localToken ? { Authorization: 'Bearer ' + localToken } : {};
      const resp = await fetch(localServer + '/api/v1/auth/me', { headers, credentials: 'include' });
      if (resp.ok) {
        window.location.reload();
        return;
      }
      saveError = $t('auth.invalidToken');
    } catch {
      saveError = $t('auth.unreachable');
    } finally {
      saving = false;
    }
  }
  function ssoLogin() {
    window.location.href = $serverURL + '/api/v1/auth/oidc-login';
  }
</script>

{#if !$currentUser}
<div class="card" style="margin-bottom:1rem">
  <h2>{$t('auth.connection')}</h2>
  {#if $browserSSOEnabled}
    <div style="margin-top:0.5rem;margin-bottom:0.75rem">
      <button class="btn" on:click={ssoLogin} style="background:var(--success-soft-bg);border-color:var(--success);color:var(--success)">
        {$t('auth.ssoLogin')}
      </button>
    </div>
    {#if $allowTokenEntry}
    <div style="font-size:0.75rem;color:var(--text-muted);margin-bottom:0.5rem">{$t('auth.orEnterToken')}</div>
    {/if}
  {/if}
  {#if !$browserSSOEnabled || $allowTokenEntry}
  <div class="token-form">
    <input class="token-input" bind:value={localServer} placeholder={$t('auth.serverURL')} style="flex:2"/>
    <input class="token-input" bind:value={localToken} type="password" placeholder={$t('auth.tokenPlaceholder')}/>
    <button class="btn" on:click={save} disabled={saving}>{saving ? $t('auth.checking') : $t('auth.save')}</button>
  </div>
  {#if saveError}
    <div class="error" style="margin-top:0.5rem;font-size:0.85rem">{saveError}</div>
  {/if}
  {/if}
</div>
{/if}
