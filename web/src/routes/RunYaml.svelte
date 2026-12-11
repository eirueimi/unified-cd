<script>
    import { onMount } from "svelte";
    import AuthSetup from "../components/AuthSetup.svelte";
    import { apiFetchText } from "../lib/api.js";
    import { t } from "../lib/i18n.js";

    export let params;
    $: runID = params.id;

    let yamlText = "",
        loading = true,
        error = "";

    async function load() {
        loading = true;
        error = "";
        yamlText = "";
        try {
            yamlText = await apiFetchText(
                "/api/v1/runs/" + encodeURIComponent(runID) + "/yaml",
            );
        } catch (e) {
            error = e.message;
        } finally {
            loading = false;
        }
    }
    onMount(load);
    $: runID, load();
</script>

<div class="container">
    <AuthSetup />
    <div style="display:flex;align-items:center;gap:1rem;margin-bottom:1rem">
        <a href="#/runs/{runID}">{$t('runYaml.back')}</a>
        <h1>{$t('runYaml.title')}</h1>
    </div>
    <div style="border-bottom:1px solid var(--border);margin-bottom:1.5rem">
        <a href="#/runs/{runID}" class="tab-link">{$t('runYaml.logs')}</a>
        <a href="#/runs/{runID}/yaml" class="tab-link tab-active">{$t('common.yaml')}</a>
    </div>
    {#if loading}<div class="loading">{$t('common.loading')}</div>
    {:else if error}<div class="error">{error}</div>
    {:else}
        <pre
            class="log-box"
            style="height:auto;min-height:60vh">{yamlText}</pre>
    {/if}
</div>
