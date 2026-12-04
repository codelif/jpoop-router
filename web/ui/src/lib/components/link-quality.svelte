<script>
  import * as Card from '$lib/components/ui/card/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import EmptyState from '$lib/components/empty-state.svelte';
  import LinkQualityChart from '$lib/components/link-quality-chart.svelte';
  import { api } from '$lib/api.js';

  const windows = [
    { hours: 1, label: '1h' },
    { hours: 6, label: '6h' },
    { hours: 24, label: '24h' },
    { hours: 168, label: '7d' },
  ];

  let hours = $state(24);
  let report = $state(null);
  let failed = $state('');

  async function load() {
    try {
      report = await api.diag(hours);
      failed = '';
    } catch (error) {
      failed = error?.message ?? 'Could not load link quality';
    }
  }

  $effect(() => {
    hours;
    load();
    const timer = setInterval(load, 60_000);
    return () => clearInterval(timer);
  });

  const summary = $derived(report?.summary ?? {});
  const until = $derived(report ? Math.floor(report.now / 1000) : 0);
  const since = $derived(until - (report?.hours ?? hours) * 3600);
  const bucket = $derived(Math.max(1, Math.ceil(((report?.hours ?? hours) * 60) / 720)) * 60);

  const lossPct = $derived(
    summary.gateway_sent ? (100 * summary.gateway_lost) / summary.gateway_sent : null,
  );
  const outageTotal = $derived(
    Object.values(summary.outage_count ?? {}).reduce((a, b) => a + b, 0),
  );
  const outageMs = $derived(Object.values(summary.outage_ms ?? {}).reduce((a, b) => a + b, 0));

  const recentOutages = $derived([...(report?.outages ?? [])].reverse().slice(0, 8));
  const recentEvents = $derived([...(report?.events ?? [])].reverse().slice(0, 8));

  function ms(value) {
    if (!value) return '—';
    if (value < 1000) return `${Math.round(value)} ms`;
    const seconds = value / 1000;
    if (seconds < 60) return `${seconds.toFixed(seconds < 10 ? 1 : 0)} s`;
    const minutes = Math.floor(seconds / 60);
    if (minutes < 60) return `${minutes}m ${Math.round(seconds % 60)}s`;
    return `${Math.floor(minutes / 60)}h ${minutes % 60}m`;
  }

  const when = new Intl.DateTimeFormat(undefined, {
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  });
  const at = (unixMs) => when.format(new Date(unixMs));
</script>

<Card.Root class="lg:col-span-2">
  <Card.Header>
    <Card.Title>Link quality</Card.Title>
    <Card.Description>
      Gateway pinged every second, radio sampled every second, rolled up per minute
    </Card.Description>
    <Card.Action>
      <div class="flex gap-1" role="group" aria-label="Window">
        {#each windows as option (option.hours)}
          <Button
            size="sm"
            variant={hours === option.hours ? 'secondary' : 'ghost'}
            aria-pressed={hours === option.hours}
            onclick={() => (hours = option.hours)}
          >
            {option.label}
          </Button>
        {/each}
      </div>
    </Card.Action>
  </Card.Header>
  <Card.Content class="grid gap-6">
    {#if failed && !report}
      <EmptyState>{failed}</EmptyState>
    {:else if !report}
      <EmptyState>Loading…</EmptyState>
    {:else}
      <dl class="grid grid-cols-2 gap-x-6 gap-y-3 sm:grid-cols-4">
        <div>
          <dt class="text-muted-foreground text-xs">Gateway loss</dt>
          <dd class="tnum text-lg font-semibold">
            {lossPct === null ? '—' : `${lossPct.toFixed(lossPct < 1 ? 2 : 1)}%`}
          </dd>
          <dd class="text-muted-foreground tnum text-xs">
            {(summary.gateway_lost ?? 0).toLocaleString()} of {(summary.gateway_sent ?? 0).toLocaleString()}
          </dd>
        </div>
        <div>
          <dt class="text-muted-foreground text-xs">Gateway round trip</dt>
          <dd class="tnum text-lg font-semibold">{ms(summary.gateway_rtt_avg_us / 1000)}</dd>
          <dd class="text-muted-foreground tnum text-xs">
            worst {ms(summary.gateway_rtt_max_us / 1000)}
          </dd>
        </div>
        <div>
          <dt class="text-muted-foreground text-xs">Signal</dt>
          <dd class="tnum text-lg font-semibold">
            {summary.signal_avg ? `${summary.signal_avg} dBm` : '—'}
          </dd>
          <dd class="text-muted-foreground tnum text-xs">
            worst minute {summary.signal_min ? `${summary.signal_min} dBm` : '—'}
          </dd>
        </div>
        <div>
          <dt class="text-muted-foreground text-xs">Outages</dt>
          <dd class="tnum text-lg font-semibold">{outageTotal}</dd>
          <dd class="text-muted-foreground tnum text-xs">
            {outageTotal ? `${ms(outageMs)} in total` : 'none in this window'}
          </dd>
        </div>
      </dl>

      <LinkQualityChart
        minutes={report.minutes ?? []}
        outages={report.outages ?? []}
        {since}
        {until}
        {bucket}
      />

      <div class="grid gap-6 lg:grid-cols-2">
        <section>
          <h3 class="mb-2 text-sm font-medium">Outages</h3>
          {#if recentOutages.length === 0}
            <p class="text-muted-foreground text-sm">None in this window.</p>
          {:else}
            <ul class="grid gap-1.5 text-sm">
              {#each recentOutages as outage (outage.id)}
                <li class="flex flex-wrap items-baseline gap-x-2">
                  <span class="text-muted-foreground tnum text-xs">{at(outage.started_at)}</span>
                  <span class="font-medium">{outage.kind}</span>
                  <span class="tnum">
                    {outage.ended_at ? ms(outage.ended_at - outage.started_at) : 'ongoing'}
                  </span>
                  {#if outage.cause}
                    <span class="text-muted-foreground truncate">{outage.cause}</span>
                  {/if}
                </li>
              {/each}
            </ul>
          {/if}
        </section>
        <section>
          <h3 class="mb-2 text-sm font-medium">Link events</h3>
          {#if recentEvents.length === 0}
            <p class="text-muted-foreground text-sm">None in this window.</p>
          {:else}
            <ul class="grid gap-1.5 text-sm">
              {#each recentEvents as event, i (event.at + event.kind + i)}
                <li class="flex flex-wrap items-baseline gap-x-2">
                  <span class="text-muted-foreground tnum text-xs">{at(event.at)}</span>
                  <span class="font-medium">{event.kind}</span>
                  {#if event.detail}
                    <span class="text-muted-foreground truncate font-mono text-xs">{event.detail}</span>
                  {/if}
                </li>
              {/each}
            </ul>
          {/if}
        </section>
      </div>
    {/if}
  </Card.Content>
</Card.Root>
