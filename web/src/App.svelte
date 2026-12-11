<script>
  import Router, { router } from "svelte-spa-router";
  import { onMount } from "svelte";
  import { initAuth, serverURL, browserSSOEnabled, currentUser, grants, token, saveAuth, authReady, savePostLoginHash, restorePostLoginHash } from "./lib/api.js";
  import { allows } from "./lib/authz.js";
  import { themePref, toggleTheme, initTheme } from "./lib/theme.js";
  import { t, locale, setLocale, initLocale, SUPPORTED } from "./lib/i18n.js";
  import JobList from "./routes/JobList.svelte";
  import JobDetail from "./routes/JobDetail.svelte";
  import JobRun from "./routes/JobRun.svelte";
  import JobYaml from "./routes/JobYaml.svelte";
  import RunDetail from "./routes/RunDetail.svelte";
  import RunYaml from "./routes/RunYaml.svelte";
  import AgentMonitor from "./routes/AgentMonitor.svelte";
  import AgentDetail from "./routes/AgentDetail.svelte";
  import TokenList from "./routes/TokenList.svelte";
  import AccountList from "./routes/AccountList.svelte";
  import ScheduleList from "./routes/ScheduleList.svelte";
  import WebhookList from "./routes/WebhookList.svelte";
  import GitCredentialList from "./routes/GitCredentialList.svelte";
  import AppSourceList from "./routes/AppSourceList.svelte";
  import SecretList from "./routes/SecretList.svelte";
  import AgentVolumeList from "./routes/AgentVolumeList.svelte";
  import PodTemplateList from "./routes/PodTemplateList.svelte";

  // Resolve the language before the first render so there is no flash of English.
  initLocale();

  const routes = {
    "/": JobList,
    "/jobs/:name": JobDetail,
    "/jobs/:name/run": JobRun,
    "/jobs/:name/yaml": JobYaml,
    "/runs/:id": RunDetail,
    "/runs/:id/yaml": RunYaml,
    "/agents": AgentMonitor,
    "/agents/:id": AgentDetail,
    "/volumes": AgentVolumeList,
    "/pod-templates": PodTemplateList,
    "/tokens": TokenList,
    "/accounts": AccountList,
    "/resources/schedules": ScheduleList,
    "/resources/webhooks": WebhookList,
    "/resources/gitcredentials": GitCredentialList,
    "/resources/appsources": AppSourceList,
    "/resources/secrets": SecretList,
  };

  onMount(() => {
    initAuth().then(() => {
      // Restore a hash route saved before an SSO redirect (deep-link across
      // the full-page navigation to the IdP and back). Only ever restores an
      // in-app "#/..." route — see restorePostLoginHash.
      restorePostLoginHash();
    });
    initTheme();
  });

  // Navigation is hidden for resources the caller can see nowhere; while the
  // grants are unknown allows() is permissive. The server still decides.
  $: showSchedules = allows($grants, 'job.read');
  $: showWebhooks = allows($grants, 'webhook.read');
  $: showGitCredentials = allows($grants, 'gitcredential.read');
  $: showAppSources = allows($grants, 'appsource.read');
  $: showSecrets = allows($grants, 'secret.list');

  function ssoLogin() {
    savePostLoginHash();
    window.location.href = $serverURL + '/api/v1/auth/oidc-login';
  }

  const LANG_NAMES = { en: 'English', ja: '日本語' };

  async function logout() {
    await fetch($serverURL + '/api/v1/auth/logout', { method: 'POST', credentials: 'include' });
    currentUser.set(null);
    token.set('');
    saveAuth('', $serverURL);
  }
</script>

<nav>
  <span class="brand">⚡ {$t('app.brand')}</span>
  <a href="#/">{$t('app.navJobs')}</a>
  {#if allows($grants, 'agent.read')}<a href="#/agents">{$t('app.navAgents')}</a>{/if}
  {#if allows($grants, 'agentvolume.read')}<a href="#/volumes">{$t('app.navVolumes')}</a>{/if}
  {#if allows($grants, 'podtemplate.read')}<a href="#/pod-templates">{$t('app.navPodTemplates')}</a>{/if}
  {#if showSchedules || showWebhooks || showGitCredentials || showAppSources || showSecrets}
  <div class="dropdown">
    <span class="dropdown-trigger" class:nav-active={router.location.startsWith('/resources/')} tabindex="0" role="button" aria-haspopup="true">{$t('app.navResources')} ▾</span>
    <div class="dropdown-menu">
      {#if showSchedules}<a href="#/resources/schedules">{$t('app.navSchedules')}</a>{/if}
      {#if showWebhooks}<a href="#/resources/webhooks">{$t('app.navWebhooks')}</a>{/if}
      {#if showGitCredentials}<a href="#/resources/gitcredentials">{$t('app.navGitCredentials')}</a>{/if}
      {#if showAppSources}<a href="#/resources/appsources">{$t('app.navAppSources')}</a>{/if}
      {#if showSecrets}<a href="#/resources/secrets">{$t('app.navSecrets')}</a>{/if}
    </div>
  </div>
  {/if}
  {#if allows($grants, 'token.create') || allows($grants, 'token.manage') || allows($grants, 'serviceaccount.token')}<a href="#/tokens">{$t('app.navTokens')}</a>{/if}
  {#if allows($grants, 'account.manage')}<a href="#/accounts">{$t('app.navAccounts')}</a>{/if}
  <span class="spacer"></span>
  <button
    class="btn theme-toggle"
    on:click={toggleTheme}
    title={$themePref === 'light' ? $t('app.themeLight') : $t('app.themeDark')}
    aria-label={$t('app.toggleTheme')}
  >{$themePref === 'light' ? '☀️' : '🌙'}</button>
  <select
    class="lang-select"
    aria-label={$t('app.language')}
    value={$locale}
    on:change={(e) => setLocale(e.currentTarget.value)}
  >
    {#each SUPPORTED as lang}<option value={lang}>{LANG_NAMES[lang]}</option>{/each}
  </select>
  {#if $currentUser}
    <span class="meta" style="font-size:0.75rem">{$currentUser.email}</span>
    <button class="btn btn-danger" on:click={logout} style="font-size:0.75rem;padding:0.2rem 0.6rem">{$t('app.logOut')}</button>
  {:else if $browserSSOEnabled}
    <button class="btn" on:click={ssoLogin} style="font-size:0.75rem;padding:0.2rem 0.6rem;background:var(--success-soft-bg);border-color:var(--success);color:var(--success)">🔒 {$t('app.logInSSO')}</button>
  {/if}
  <span class="meta" style="font-size:0.75rem">{$serverURL}</span>
</nav>
{#if $authReady}
  <Router {routes} />
{:else}
  <div class="container"><div class="loading">{$t('common.loading')}</div></div>
{/if}
