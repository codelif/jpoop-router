<script>
  import StatTile from '../components/StatTile.svelte';
  import ThroughputChart from '../components/ThroughputChart.svelte';
  import Card from '../components/Card.svelte';
  import Status from '../components/Status.svelte';
  import Button from '../components/Button.svelte';
  import { api } from '../lib/api.js';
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
  } from '../lib/format.js';

  let { snapshot, act, onNavigate } = $props();

  const health = $derived(snapshot.health ?? {});
  const uplink = $derived(snapshot.uplink ?? {});
  const system = $derived(snapshot.system ?? {});
  const history = $derived(snapshot.history ?? []);

  const rxTrend = $derived(history.slice(-40).map((p) => p.rx_bps ?? 0));
  const txTrend = $derived(history.slice(-40).map((p) => p.tx_bps ?? 0));

  const down = $derived(bitrateParts(health.rx_bps ?? 0));
  const up = $derived(bitrateParts(health.tx_bps ?? 0));

  const online = $derived(clients().filter((c) => c.online).length);
  function clients() {
    return snapshot.clients ?? [];
  }

  const signal = $derived(signalQuality(uplink.signal_dbm));

  // The distinction the operator actually needs: what they asked for versus
  // what the router is doing. They differ exactly when something failed open.
  const failedOpen = $derived(
    health.requested_mode === 'xray' && health.effective_mode === 'native',
  );

  const diskPercent = $derived(percent(system.disk_used, system.disk_total));
  const memPercent = $derived(percent(system.memory_used, system.memory_total));
</script>

<header class="page-head">
  <h1>Overview</h1>
  <div class="head-actions">
    <Button size="small" onclick={() => act(() => api.runHealth(), 'Health check queued')}>
      {#snippet children()}Run health check{/snippet}
    </Button>
  </div>
</header>

{#if failedOpen}
  <div class="alert" role="status">
    <Status status="warning" label="" />
    <div>
      <strong>Traffic is bypassing the tunnel.</strong>
      The tunnel is unhealthy, so clients were failed open to direct routing and
      still have connectivity.
      {#if health.last_error}<span class="reason">{health.last_error}</span>{/if}
    </div>
    <Button size="small" onclick={() => onNavigate('control')}>
      {#snippet children()}Control{/snippet}
    </Button>
  </div>
{/if}

<div class="tiles">
  <StatTile
    label="Download"
    value={down.value}
    unit={down.unit}
    trend={rxTrend}
    trendColor="var(--series-1)"
  />
  <StatTile
    label="Upload"
    value={up.value}
    unit={up.unit}
    trend={txTrend}
    trendColor="var(--series-2)"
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
  <StatTile
    label="Clients"
    value={String(online)}
    detail={`${clients().length} seen in 24h`}
  />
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

<div class="grid">
  <Card title="WAN throughput" hint="Last fifteen minutes, one second per sample">
    {#snippet children()}
      <ThroughputChart points={history} />
    {/snippet}
  </Card>

  <Card title="Top clients" hint="Live rate, busiest first" dense>
    {#snippet actions()}
      <Button size="small" variant="ghost" onclick={() => onNavigate('clients')}>
        {#snippet children()}All{/snippet}
      </Button>
    {/snippet}
    {#snippet children()}
      {#if clients().length === 0}
        <p class="empty">No devices have appeared yet.</p>
      {:else}
        <table>
          <thead>
            <tr>
              <th scope="col">Device</th>
              <th scope="col" class="num">Down</th>
              <th scope="col" class="num">Up</th>
              <th scope="col" class="num">Today</th>
            </tr>
          </thead>
          <tbody>
            {#each clients().slice(0, 6) as client (client.mac)}
              <tr>
                <td class="name">
                  <Status status={client.online ? 'good' : 'muted'} label="" />
                  <span class="label" title={client.mac}>
                    {client.label || client.hostname || client.mac}
                  </span>
                </td>
                <td class="num tnum">{bitrateShort(client.rx_bps)}</td>
                <td class="num tnum">{bitrateShort(client.tx_bps)}</td>
                <td class="num tnum">{bytes((client.today_rx ?? 0) + (client.today_tx ?? 0))}</td>
              </tr>
            {/each}
          </tbody>
        </table>
      {/if}
    {/snippet}
  </Card>

  <Card title="Recent events" dense>
    {#snippet actions()}
      <Button size="small" variant="ghost" onclick={() => onNavigate('events')}>
        {#snippet children()}All{/snippet}
      </Button>
    {/snippet}
    {#snippet children()}
      {#if (snapshot.events ?? []).length === 0}
        <p class="empty">Nothing logged yet.</p>
      {:else}
        <ul class="events">
          {#each (snapshot.events ?? []).slice(0, 8) as event (event.id)}
            <li>
              <Status
                status={event.level === 'error'
                  ? 'critical'
                  : event.level === 'warning'
                    ? 'warning'
                    : 'muted'}
                label=""
              />
              <span class="msg">{event.message}</span>
              <time class="tnum" datetime={new Date(event.created_at * 1000).toISOString()}>
                {dateTime(event.created_at)}
              </time>
            </li>
          {/each}
        </ul>
      {/if}
    {/snippet}
  </Card>
</div>

<style>
  .page-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    margin-bottom: 14px;
  }

  h1 {
    font-size: 17px;
    font-weight: 600;
    letter-spacing: -0.01em;
  }

  .alert {
    display: flex;
    align-items: center;
    gap: 11px;
    padding: 10px 13px;
    margin-bottom: 14px;
    border-radius: var(--radius);
    border: 1px solid color-mix(in oklab, var(--warning) 40%, var(--line));
    background: color-mix(in oklab, var(--warning) 8%, var(--surface-1));
    font-size: 12px;
  }

  .alert div {
    flex: 1;
    min-width: 0;
  }

  .alert .reason {
    display: block;
    color: var(--ink-3);
    font-size: 11px;
    margin-top: 2px;
  }

  .tiles {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(158px, 1fr));
    gap: 10px;
    margin-bottom: 14px;
  }

  .grid {
    display: grid;
    grid-template-columns: minmax(0, 3fr) minmax(0, 2fr);
    gap: 12px;
    align-items: start;
  }

  .grid > :global(:first-child) {
    grid-row: span 2;
  }

  @media (max-width: 1020px) {
    .grid {
      grid-template-columns: minmax(0, 1fr);
    }

    .grid > :global(:first-child) {
      grid-row: auto;
    }
  }

  table {
    width: 100%;
    border-collapse: collapse;
    font-size: 12px;
  }

  th {
    text-align: left;
    color: var(--ink-3);
    font-size: 10px;
    font-weight: 500;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    padding: 7px 14px;
    border-bottom: 1px solid var(--line);
  }

  td {
    padding: 7px 14px;
    border-bottom: 1px solid var(--line);
  }

  tbody tr:last-child td {
    border-bottom: 0;
  }

  .num {
    text-align: right;
  }

  .name {
    display: flex;
    align-items: center;
    gap: 7px;
    min-width: 0;
  }

  .name .label {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .events {
    list-style: none;
    margin: 0;
    padding: 0;
  }

  .events li {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 7px 14px;
    border-bottom: 1px solid var(--line);
    font-size: 12px;
  }

  .events li:last-child {
    border-bottom: 0;
  }

  .msg {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  time {
    color: var(--ink-3);
    font-size: 10.5px;
    flex: none;
  }

  .empty {
    color: var(--ink-3);
    font-size: 12px;
    padding: 16px 14px;
  }
</style>
