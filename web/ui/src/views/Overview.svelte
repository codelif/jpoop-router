<script>
  import { Button } from '$lib/components/ui/button/index.js';
  import SignalChain from '$lib/components/signal-chain.svelte';
  import Panel from '$lib/components/panel.svelte';
  import Gauge from '$lib/components/gauge.svelte';
  import ThroughputChart from '$lib/components/throughput-chart.svelte';
  import Status from '$lib/components/status.svelte';
  import { api } from '$lib/api.js';
  import {
    bytes,
    bitrateParts,
    duration,
    since,
    temperature,
    dateTime,
    signalQuality,
    percent,
    bitrateShort,
  } from '$lib/format.js';

  let { snapshot, act, onNavigate } = $props();

  const health = $derived(snapshot.health ?? {});
  const uplink = $derived(snapshot.uplink ?? {});
  const system = $derived(snapshot.system ?? {});
  const history = $derived(snapshot.history ?? []);
  const clients = $derived(snapshot.clients ?? []);
  const events = $derived(snapshot.events ?? []);

  const rxTrend = $derived(history.slice(-40).map((p) => p.rx_bps ?? 0));
  const txTrend = $derived(history.slice(-40).map((p) => p.tx_bps ?? 0));

  const down = $derived(bitrateParts(health.rx_bps ?? 0));
  const up = $derived(bitrateParts(health.tx_bps ?? 0));
  const signal = $derived(signalQuality(uplink.signal_dbm));

  const diskPercent = $derived(percent(system.disk_used, system.disk_total));
  const memPercent = $derived(percent(system.memory_used, system.memory_total));

  const busiest = $derived(
    [...clients]
      .sort((a, b) => (b.rx_bps ?? 0) + (b.tx_bps ?? 0) - ((a.rx_bps ?? 0) + (a.tx_bps ?? 0)))
      .slice(0, 5),
  );
</script>

<div class="flex flex-col gap-4">
  <SignalChain {snapshot} />

  <!--
    A bank of meters sharing one faceplate: hairlines between them, no separate
    box each, so the row reads as one instrument.

    The rules are a 1 px grid gap over the etched background rather than
    `divide-x`. Tailwind's divide utilities put a border on every child but the
    first *in DOM order*, which has no idea where the grid wraps — at two
    columns that left a stray vertical rule down the outside of the third tile.
    A gap cannot be wrong about a wrap, because it is the wrap.
  -->
  <div class="panel bg-etch-soft grid grid-cols-2 gap-px overflow-hidden lg:grid-cols-4">
    <Gauge
      label="Download"
      value={down.value}
      unit={down.unit}
      trend={rxTrend}
      trendColor="var(--trace-rx)"
    />
    <Gauge
      label="Upload"
      value={up.value}
      unit={up.unit}
      trend={txTrend}
      trendColor="var(--trace-tx)"
    />
    <Gauge
      label="Campus session"
      value={health.captive_online ? 'online' : 'offline'}
      status={health.captive_online ? 'good' : 'critical'}
      note={`checked ${since(health.captive_checked ? Date.parse(health.captive_checked) / 1000 : 0)}`}
    />
    <Gauge
      label="Uplink"
      value={uplink.signal_dbm ? String(uplink.signal_dbm) : '—'}
      unit={uplink.signal_dbm ? 'dBm' : ''}
      status={signal.status === 'muted' ? '' : signal.status}
      note={uplink.signal_dbm ? signal.label : 'not associated'}
    />
  </div>

  <Panel label="WAN throughput" note="15 min · one sample per second" bleed>
    <div class="px-4 py-3.5">
      <ThroughputChart points={history} />
    </div>
  </Panel>

  <div class="grid gap-4 xl:grid-cols-2">
    <Panel label="Busiest clients" bleed>
      {#snippet actions()}
        <Button variant="ghost" size="sm" onclick={() => onNavigate('clients')}>All</Button>
      {/snippet}
      {#if busiest.length === 0}
        <p class="silk px-4 py-6">no devices yet</p>
      {:else}
        <ul class="divide-y">
          {#each busiest as client (client.mac)}
            <li class="flex items-center gap-3 px-4 py-2">
              <Status status={client.online ? 'good' : 'muted'} />
              <span class="min-w-0 flex-1 truncate text-[12.5px]" title={client.mac}>
                {client.label || client.hostname || client.mac}
              </span>
              <span class="readout text-ink-dim flex-none text-[11.5px]">
                {bitrateShort(client.rx_bps)}
              </span>
              <span class="readout text-ink-faint w-16 flex-none text-right text-[11.5px]">
                {bytes((client.today_rx ?? 0) + (client.today_tx ?? 0))}
              </span>
            </li>
          {/each}
        </ul>
      {/if}
    </Panel>

    <Panel label="Recent events" bleed>
      {#snippet actions()}
        <Button variant="ghost" size="sm" onclick={() => onNavigate('events')}>All</Button>
      {/snippet}
      {#if events.length === 0}
        <p class="silk px-4 py-6">nothing logged yet</p>
      {:else}
        <ul class="divide-y">
          {#each events.slice(0, 6) as event (event.id)}
            <li class="flex items-center gap-3 px-4 py-2">
              <Status
                status={event.level === 'error'
                  ? 'critical'
                  : event.level === 'warning'
                    ? 'warning'
                    : 'muted'}
              />
              <span class="min-w-0 flex-1 truncate text-[12.5px]" title={event.message}>
                {event.message}
              </span>
              <time
                class="readout text-ink-faint flex-none text-[10.5px]"
                datetime={new Date(event.created_at * 1000).toISOString()}
              >
                {dateTime(event.created_at)}
              </time>
            </li>
          {/each}
        </ul>
      {/if}
    </Panel>
  </div>

  <!-- The router's own condition, kept last: it is the least urgent thing on
       the page and reads as a footer plate rather than a headline. -->
  <div class="panel flex flex-wrap items-center gap-x-8 gap-y-2 px-4 py-3">
    <span class="silk">Router</span>
    <span class="readout text-ink-dim text-[11.5px]">
      up <span class="text-ink">{duration(system.uptime)}</span>
    </span>
    <span class="readout text-ink-dim text-[11.5px]">
      temp <span class="text-ink">{temperature(system.temperature_mc)}</span>
    </span>
    <span class="readout text-ink-dim text-[11.5px]">
      load <span class="text-ink">{(system.load?.[0] ?? 0).toFixed(2)}</span>
    </span>
    <span class="readout text-ink-dim text-[11.5px]">
      disk <span class="text-ink">{diskPercent.toFixed(0)}%</span>
    </span>
    <span class="readout text-ink-dim text-[11.5px]">
      mem <span class="text-ink">{memPercent.toFixed(0)}%</span>
    </span>
    <Button
      variant="ghost"
      size="sm"
      class="ml-auto"
      onclick={() => act(() => api.runHealth(), 'Health check queued')}
    >
      Run health check
    </Button>
  </div>
</div>
