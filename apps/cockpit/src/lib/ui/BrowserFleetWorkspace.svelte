<script lang="ts">
  import { onMount } from "svelte";
  import "$lib/ui/screen.css";
  import { engineClient, engineRequest, engineUrl, type BrowserHealth, type BrowserSession } from "$lib/engine-client";

  interface CurrentCapacity { active_pages?: number; available_idle_pages?: number; capacity_available?: boolean; max_pages?: number; queue_depth?: number; remaining_page_slots?: number; status?: string; }
  interface QueueStats { depth?: number; max?: number; max_wait_ms?: number; rejected?: number; served?: number; p50?: number; p95?: number; p99?: number; }
  interface LeaseWatchdog { oldest_operation_lease_ms?: number; session_pages?: number; task_max_age_ms?: number; watchdog_reclaims?: number; }
  interface ProviderStatus { id?: string; name?: string; configured?: boolean; status?: string; degraded_reason?: string; [key: string]: unknown; }

  let browserHealth: BrowserHealth | null = null;
  let sessions: BrowserSession[] = [];
  let providers: ProviderStatus[] = [];
  let loading = true;
  let error = "";

  async function load() {
    loading = true;
    error = "";
    try {
      const [health, sessionList, providerRes] = await Promise.all([
        engineClient.browserHealth(),
        engineClient.sessions(),
        engineRequest<{ providers?: ProviderStatus[] }>("/api/search/providers").catch(() => null),
      ]);
      browserHealth = health;
      sessions = sessionList;
      providers = providerRes?.providers || [];
    } catch (cause) {
      error = cause instanceof Error ? cause.message : "The engine could not be reached.";
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    void load();
    const timer = window.setInterval(() => void load(), 5000);
    return () => window.clearInterval(timer);
  });

  $: capacity = (browserHealth?.current_capacity ?? {}) as CurrentCapacity;
  $: queue = (browserHealth?.queue ?? {}) as QueueStats;
  $: watchdog = (browserHealth?.lease_watchdog ?? {}) as LeaseWatchdog;
  $: sessionCount = (browserHealth?.session_count as number | undefined) ?? sessions.length;
  $: configuredProviders = providers.filter((provider) => provider.configured).length;
</script>

<svelte:head><title>Browser Fleet · UIAI Engine Cockpit</title></svelte:head>
<div class="screen">
  <div class="screen-header">
    <div>
      <p class="screen-kicker">Fleet</p>
      <h1>Browser Fleet</h1>
      <p class="screen-lede">Live pool capacity, queue health, lease watchdog, and search-provider state from {engineUrl()}.</p>
    </div>
    <div class="screen-actions">
      <span class:success={browserHealth?.status === "healthy"} class="badge">{browserHealth ? browserHealth.status : "Checking engine"}</span>
      <button class="screen-button primary" type="button" onclick={load} disabled={loading}>↻ Refresh</button>
    </div>
  </div>

  {#if error}<div class="error-banner" role="alert"><strong>Engine request unavailable.</strong><span>{error}</span><button class="data-row-action" type="button" onclick={load}>Retry</button></div>{/if}

  <div class="screen-grid" style="margin-bottom: 26px">
    <article class="screen-card screen-stat"><strong>{browserHealth?.active_pages ?? "—"}</strong><span>active pages</span></article>
    <article class="screen-card screen-stat"><strong>{capacity.remaining_page_slots ?? "—"}</strong><span>page slots remaining</span></article>
    <article class="screen-card screen-stat"><strong>{sessionCount}</strong><span>live sessions</span></article>
    <article class="screen-card screen-stat"><strong>{queue.depth ?? 0}</strong><span>queue depth</span></article>
  </div>

  <div class="fleet-grid">
    <section class="screen-card pad">
      <div class="screen-toolbar section-pad"><div><p class="screen-kicker">Capacity</p><h2>Pool state</h2></div><span class:success={capacity.capacity_available} class="badge">{capacity.status ?? "unknown"}</span></div>
      <dl class="metric-list">
        <div><dt>Active pages</dt><dd>{capacity.active_pages ?? browserHealth?.active_pages ?? "—"}</dd></div>
        <div><dt>Max pages</dt><dd>{capacity.max_pages ?? browserHealth?.max_pages ?? "—"}</dd></div>
        <div><dt>Available idle pages</dt><dd>{capacity.available_idle_pages ?? "—"}</dd></div>
        <div><dt>Browser state</dt><dd>{browserHealth?.browser_state ?? "—"}</dd></div>
        <div><dt>Pressure</dt><dd>{(browserHealth?.pressure as string | undefined) ?? "—"}</dd></div>
      </dl>
    </section>

    <section class="screen-card pad">
      <div class="screen-toolbar section-pad"><div><p class="screen-kicker">Queue</p><h2>Request queue health</h2></div></div>
      <dl class="metric-list">
        <div><dt>Depth / max</dt><dd>{queue.depth ?? 0} / {queue.max ?? "—"}</dd></div>
        <div><dt>Served</dt><dd>{queue.served ?? 0}</dd></div>
        <div><dt>Rejected</dt><dd>{queue.rejected ?? 0}</dd></div>
        <div><dt>Max wait</dt><dd>{queue.max_wait_ms ?? 0} ms</dd></div>
        <div><dt>p95 wait</dt><dd>{queue.p95 ?? 0} ms</dd></div>
      </dl>
    </section>

    <section class="screen-card pad">
      <div class="screen-toolbar section-pad"><div><p class="screen-kicker">#352</p><h2>Lease watchdog</h2></div><span class:success={watchdog.watchdog_reclaims === 0} class="badge">{watchdog.watchdog_reclaims ?? 0} reclaims</span></div>
      <dl class="metric-list">
        <div><dt>Session pages held</dt><dd>{watchdog.session_pages ?? 0}</dd></div>
        <div><dt>Oldest operation lease</dt><dd>{watchdog.oldest_operation_lease_ms ?? 0} ms</dd></div>
        <div><dt>Task max age</dt><dd>{watchdog.task_max_age_ms ?? "—"} ms</dd></div>
        <div><dt>Watchdog reclaims</dt><dd>{watchdog.watchdog_reclaims ?? 0}</dd></div>
      </dl>
    </section>

    <section class="screen-card pad">
      <div class="screen-toolbar section-pad"><div><p class="screen-kicker">Search</p><h2>Providers</h2></div><span class="badge">{configuredProviders} / {providers.length} configured</span></div>
      {#if providers.length === 0}<p class="empty-inline">No search-provider status returned by the engine.</p>{:else}<ul class="provider-list">{#each providers as provider}<li><span class:success={provider.configured} class="dot">●</span><strong>{provider.name || provider.id}</strong><span class="provider-state">{provider.configured ? (provider.status || "configured") : (provider.degraded_reason || "not configured")}</span></li>{/each}</ul>{/if}
    </section>
  </div>

  <section class="screen-card" style="margin-top: 18px">
    <div class="screen-toolbar section-pad"><div><p class="screen-kicker">Sessions</p><h2>Live browser sessions</h2></div><span class="badge success">● {sessions.length} returned by engine</span></div>
    {#if loading && sessions.length === 0}<div class="empty-screen"><div class="empty-mark loading-mark">◌</div><h2>Reading the engine</h2><p>Loading fleet state from {engineUrl()}.</p></div>
    {:else if sessions.length === 0}<div class="empty-screen"><div class="empty-mark">◉</div><h2>No live sessions</h2><p>The engine is connected but the browser pool is idle.</p></div>
    {:else}<div class="data-list">{#each sessions as session}<div class="data-row"><span class="activity-icon" data-tone="green">◉</span><div class="data-row-main"><strong>{session.title || session.url}</strong><span>{session.id} · {session.url}</span></div></div>{/each}</div>{/if}
  </section>
</div>

<style>
  .fleet-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(280px, 1fr)); gap: 18px; }
  .pad { padding: 0 0 16px; }
  .section-pad { padding: 17px 16px 13px; margin: 0; }
  .metric-list { margin: 0; padding: 0 16px; }
  .metric-list > div { display: flex; align-items: baseline; justify-content: space-between; gap: 12px; padding: 9px 0; border-top: 1px solid var(--color-border); }
  .metric-list dt { color: var(--color-text-muted); font-size: 12px; }
  .metric-list dd { margin: 0; font-size: 13px; font-weight: 600; font-variant-numeric: tabular-nums; }
  .provider-list { list-style: none; margin: 0; padding: 0 16px; }
  .provider-list li { display: flex; align-items: center; gap: 8px; padding: 9px 0; border-top: 1px solid var(--color-border); font-size: 12px; }
  .provider-list .dot { color: var(--color-text-muted); } .provider-list .dot.success { color: var(--color-success, #2e9e5b); }
  .provider-state { margin-left: auto; color: var(--color-text-muted); font-size: 11px; }
  .empty-inline { padding: 18px 16px; color: var(--color-text-muted); font-size: 12px; text-align: center; }
  .loading-mark { animation: loading-breathe 1.2s ease-in-out infinite; }
  @keyframes loading-breathe { 50% { opacity: .35; transform: rotate(90deg); } }
  @media (prefers-reduced-motion: reduce) { .loading-mark { animation: none; } }
</style>