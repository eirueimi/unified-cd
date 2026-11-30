<script>
  import { onMount } from "svelte";
  import { push } from "svelte-spa-router";
  import AuthSetup from "../components/AuthSetup.svelte";
  import { apiFetch, jobPath, grants } from "../lib/api.js";
  import { allows, requiresText } from "../lib/authz.js";

  export let params;
  $: jobName = decodeURIComponent(params.name);

  // ?from=<runId> prefills the form from an earlier run ("Edit & rerun").
  // Read from location.hash and refresh on hashchange: in this legacy-mode
  // component a `$:` on router.querystring is not re-run when only the
  // querystring changes (e.g. the Run tab link from a prefilled form).
  const readFrom = () =>
    new URLSearchParams(window.location.hash.split("?")[1] || "").get("from") || "";
  let fromID = readFrom();

  let prefillRun = "",
    notice = "",
    inputs = [],
    formParams = {},
    loading = true,
    submitting = false,
    error = "";

  function defaultFor(inp) {
    if (inp.type === "bool")
      return inp.default === true || inp.default === "true" ? "true" : "false";
    return inp.default != null ? String(inp.default) : "";
  }

  // Old run value for inp, or undefined when it should fall back to the default.
  function oldValueFor(inp, old) {
    if (!Object.prototype.hasOwnProperty.call(old, inp.name)) return undefined;
    const v = old[inp.name];
    if (v == null) return undefined;
    if (inp.type === "bool") return v === true || v === "true" ? "true" : "false";
    const str = String(v);
    if (inp.choices?.length && str !== "" && !inp.choices.includes(str))
      return undefined;
    return str;
  }

  async function load() {
    loading = true;
    error = "";
    notice = "";
    prefillRun = "";
    try {
      const job = await apiFetch("/api/v1/jobs/" + jobPath(jobName));
      inputs = job.inputs || [];
      let old = null;
      if (fromID) {
        try {
          const src = await apiFetch("/api/v1/runs/" + encodeURIComponent(fromID));
          if (src.jobName !== jobName) {
            notice =
              "Run " + shortID(fromID) + " belongs to a different job; showing defaults.";
          } else {
            old = src.params || {};
            prefillRun = fromID;
          }
        } catch (e) {
          notice = "Could not load run " + shortID(fromID) + "; showing defaults.";
        }
      }
      const p = {};
      for (const inp of inputs) {
        const v = old ? oldValueFor(inp, old) : undefined;
        p[inp.name] = v !== undefined ? v : defaultFor(inp);
      }
      formParams = p;
    } catch (e) {
      error = e.message;
    } finally {
      loading = false;
    }
  }

  const shortID = (id) => id.slice(0, 8);

  $: mayTrigger = allows($grants, "run.trigger", jobName);
  $: canRun =
    mayTrigger &&
    !submitting &&
    inputs.every(
      (inp) =>
        !inp.required ||
        (formParams[inp.name] !== "" && formParams[inp.name] !== undefined),
    );

  async function triggerRun() {
    submitting = true;
    error = "";
    try {
      const p = {};
      for (const inp of inputs) p[inp.name] = formParams[inp.name] ?? "";
      const run = await apiFetch("/api/v1/runs", {
        method: "POST",
        body: JSON.stringify({ jobName, params: p }),
      });
      push("/runs/" + run.id);
    } catch (e) {
      error = e.message;
    } finally {
      submitting = false;
    }
  }

  onMount(load);
  $: jobName, fromID, load();
</script>

<svelte:window on:hashchange={() => (fromID = readFrom())} />

<div class="container">
  <AuthSetup />
  <div style="display:flex;align-items:center;gap:1rem;margin-bottom:1rem">
    <a href="#/">← Jobs</a>
    <h1>{jobName}</h1>
  </div>
  <div style="border-bottom:1px solid var(--border);margin-bottom:1.5rem">
    <a href="#/jobs/{encodeURIComponent(jobName)}" class="tab-link">History</a>
    <a href="#/jobs/{encodeURIComponent(jobName)}/run" class="tab-link tab-active">▶ Run</a>
    <a href="#/jobs/{encodeURIComponent(jobName)}/yaml" class="tab-link">YAML</a>
  </div>
  {#if loading}<div class="loading">Loading...</div>
  {:else}
    {#if error}<div class="error">{error}</div>{/if}
    {#if notice}<div class="meta" style="margin-bottom:1rem">{notice}</div>{/if}
    {#if prefillRun}<div class="meta" style="margin-bottom:1rem">
        Prefilled from run <a href="#/runs/{prefillRun}">{shortID(prefillRun)}</a>.
        Review the values before running.
      </div>{/if}
    <div style="max-width:480px">
      {#if !inputs.length}<p class="meta" style="margin-bottom:1rem">
          This job has no parameters.
        </p>{/if}
      {#each inputs as inp (inp.name)}
        <div style="margin-bottom:1rem">
          <label
            style="display:block;margin-bottom:0.25rem;font-size:0.85rem;color:var(--text)"
          >
            {inp.name}{#if inp.required}<span
                style="color:var(--danger);margin-left:2px">*</span
              >{/if}
          </label>
          {#if inp.description}<div class="form-hint">
              {inp.description}
            </div>{/if}
          {#if inp.choices?.length}
            <select
              class="token-input"
              style="width:100%"
              bind:value={formParams[inp.name]}
            >
              <option value="">-- select --</option>
              {#each inp.choices as choice}
                <option value={choice}>{choice}</option>
              {/each}
            </select>
          {:else if inp.type === "string"}
            <input
              type="text"
              class="token-input"
              style="width:100%"
              bind:value={formParams[inp.name]}
            />
          {:else if inp.type === "int"}
            <input
              type="number"
              class="token-input"
              style="width:160px"
              bind:value={formParams[inp.name]}
            />
          {:else if inp.type === "bool"}
            <label
              style="display:flex;align-items:center;gap:0.5rem;cursor:pointer;margin-top:0.25rem"
            >
              <input
                type="checkbox"
                checked={formParams[inp.name] === "true"}
                on:change={(e) =>
                  (formParams[inp.name] = e.target.checked ? "true" : "false")}
              />
              <span class="meta"
                >{formParams[inp.name] === "true" ? "true" : "false"}</span
              >
            </label>
          {/if}
        </div>
      {/each}
      <button
        class="btn"
        disabled={!canRun}
        title={mayTrigger ? "" : requiresText("run.trigger", jobName)}
        on:click={triggerRun}
        style="margin-top:0.5rem;padding:0.5rem 1.5rem"
      >
        ▶ {submitting ? "Running..." : "Run"}
      </button>
    </div>
  {/if}
</div>
