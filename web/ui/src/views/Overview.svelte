<script>
  import * as Card from '$lib/components/ui/card/index.js';
  import * as Table from '$lib/components/ui/table/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import StatTile from '$lib/components/stat-tile.svelte';
  import ThroughputChart from '$lib/components/throughput-chart.svelte';
  import Status from '$lib/components/status.svelte';
  import PageHeader from '$lib/components/page-header.svelte';
  import EmptyState from '$lib/components/empty-state.svelte';
  import TriangleAlertIcon from '@lucide/svelte/icons/triangle-alert';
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

  const online = $derived(clients.filter((c) => c.online).length);
  const signal = $derived(signalQuality(uplink.signal_dbm));

  // The distinction the operator actually needs: what they asked for versus
  // what the router is doing. They differ exactly when something failed open.
  const failedOpen = $derived(
    health.requested_mode === 'xray' && health.effective_mode === 'native',
  );

  const diskPercent = $derived(percent(system.disk_used, system.disk_total));
  const memPercent = $derived(percent(system.memory_used, system.memory_total));
</script>

<PageHeader title="Overview">
  {#snippet actions()}
    <Button
      variant="outline"
      size="sm"
      onclick={() => act(() => api.runHealth(), 'Health check queued')}
    >
      Run health check
    </Button>
  {/snippet}
</PageHeader>

{#if failedOpen}
  <div
    class="border-warning/40 bg-warning/10 mb-6 flex items-start gap-3 rounded-lg border p-4"
    role="status"
  >
    <TriangleAlertIcon class="text-warning mt-0.5 size-4 flex-none" />
    <div class="min-w-0 flex-1 text-sm">
      <strong class="font-medium">Traffic is bypassing the tunnel.</strong>
      The tunnel is unhealthy, so clients were failed open to direct routing and
      still have connectivity.
      {#if health.last_error}
        <span class="text-muted-foreground mt-1 block text-xs">{health.last_error}</span>
      {/if}
    </div>
    <Button variant="outline" size="sm" onclick={() => onNavigate('control')}>Control</Button>
  </div>
{/if}

<div class="mb-6 grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
  <StatTile
    label="Download"
    value={down.value}
    unit={down.unit}
    trend={rxTrend}
    trendColor="var(--chart-1)"
  />
  <StatTile
    label="Upload"
    value={up.value}
    unit={up.unit}
    trend={txTrend}
    trendColor="var(--chart-2)"
  />
  <StatTile
    label="Campus session"
    value={health.captive_online ? 'Online' : 'Offline'}
    status={health.captive_online ? 'good' : 'critical'}
    detail={`checked ${since(health.captive_checked ? Date.parse(health.captive_checked) / 1000 : 0)}`}
  />
  <StatTile
    label="Egress"
    value={health.effective_mode === 'tunnelled' ? 'Tunnelled' : 'Direct'}
    status={health.effective_mode === 'tunnelled' ? 'good' : failedOpen ? 'warning' : ''}
    detail={health.tunnel_egress ? `via ${health.tunnel_egress}` : 'no tunnel egress'}
  />
  <StatTile
    label="Uplink signal"
    value={uplink.signal_dbm ? String(uplink.signal_dbm) : '—'}
    unit={uplink.signal_dbm ? 'dBm' : ''}
    status={signal.status === 'muted' ? '' : signal.status}
    detail={uplink.ssid ? `${uplink.ssid} · ch ${uplink.channel ?? '?'}` : 'not associated'}
  />
  <StatTile label="Clients" value={String(online)} detail={`${clients.length} seen in 24h`} />
  <StatTile
    label="Temperature"
    value={temperature(system.temperature_mc)}
    status={system.temperature_mc > 80000
      ? 'critical'
      : system.temperature_mc > 70000
        ? 'warning'
        : ''}
    detail={`load ${(system.load?.[0] ?? 0).toFixed(2)}`}
  />
  <StatTile
    label="Uptime"
    value={duration(system.uptime)}
    detail={`disk ${diskPercent.toFixed(0)}% · mem ${memPercent.toFixed(0)}%`}
  />
</div>

<div class="grid items-start gap-4 xl:grid-cols-5">
  <Card.Root class="xl:col-span-3">
    <Card.Header>
      <Card.Title>WAN throughput</Card.Title>
      <Card.Description>Last fifteen minutes, one second per sample</Card.Description>
    </Card.Header>
    <Card.Content>
      <ThroughputChart points={history} />
    </Card.Content>
  </Card.Root>

  <div class="grid gap-4 xl:col-span-2">
    <Card.Root>
      <Card.Header>
        <Card.Title>Top clients</Card.Title>
        <Card.Description>Live rate, busiest first</Card.Description>
        <Card.Action>
          <Button variant="ghost" size="sm" onclick={() => onNavigate('clients')}>All</Button>
        </Card.Action>
      </Card.Header>
      <Card.Content class="px-0">
        {#if clients.length === 0}
          <EmptyState>No devices have appeared yet.</EmptyState>
        {:else}
          <Table.Root>
            <Table.Header>
              <Table.Row>
                <Table.Head>Device</Table.Head>
                <Table.Head class="text-right">Down</Table.Head>
                <Table.Head class="text-right">Up</Table.Head>
                <Table.Head class="text-right">Today</Table.Head>
              </Table.Row>
            </Table.Header>
            <Table.Body>
              {#each clients.slice(0, 6) as client (client.mac)}
                <Table.Row>
                  <Table.Cell class="max-w-0">
                    <div class="flex items-center gap-2">
                      <Status status={client.online ? 'good' : 'muted'} />
                      <span class="truncate" title={client.mac}>
                        {client.label || client.hostname || client.mac}
                      </span>
                    </div>
                  </Table.Cell>
                  <Table.Cell class="tnum text-right">{bitrateShort(client.rx_bps)}</Table.Cell>
                  <Table.Cell class="tnum text-right">{bitrateShort(client.tx_bps)}</Table.Cell>
                  <Table.Cell class="tnum text-right">
                    {bytes((client.today_rx ?? 0) + (client.today_tx ?? 0))}
                  </Table.Cell>
                </Table.Row>
              {/each}
            </Table.Body>
          </Table.Root>
        {/if}
      </Card.Content>
    </Card.Root>

    <Card.Root>
      <Card.Header>
        <Card.Title>Recent events</Card.Title>
        <Card.Action>
          <Button variant="ghost" size="sm" onclick={() => onNavigate('events')}>All</Button>
        </Card.Action>
      </Card.Header>
      <Card.Content class="px-0">
        {#if events.length === 0}
          <EmptyState>Nothing logged yet.</EmptyState>
        {:else}
          <ul class="divide-y">
            {#each events.slice(0, 8) as event (event.id)}
              <li class="flex items-center gap-3 px-6 py-2 text-sm">
                <Status
                  status={event.level === 'error'
                    ? 'critical'
                    : event.level === 'warning'
                      ? 'warning'
                      : 'muted'}
                />
                <span class="min-w-0 flex-1 truncate" title={event.message}>{event.message}</span>
                <time
                  class="text-muted-foreground tnum flex-none text-xs"
                  datetime={new Date(event.created_at * 1000).toISOString()}
                >
                  {dateTime(event.created_at)}
                </time>
              </li>
            {/each}
          </ul>
        {/if}
      </Card.Content>
    </Card.Root>
  </div>
</div>
