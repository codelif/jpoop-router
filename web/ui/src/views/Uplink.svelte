<script>
  import Card from '../components/Card.svelte';
  import Status from '../components/Status.svelte';
  import Button from '../components/Button.svelte';
  import Sparkline from '../components/Sparkline.svelte';
  import { api } from '../lib/api.js';
  import { bitrate, bytes, duration, signalQuality } from '../lib/format.js';

  let { snapshot, act } = $props();

  let scan = $state(null);
  let scanning = $state(false);

  const uplink = $derived(snapshot.uplink ?? {});
  const link = $derived(snapshot.links?.[snapshot.router?.uplink_interface] ?? {});
  const signal = $derived(signalQuality(uplink.signal_dbm));

  // Signal history from the live series: the shape matters more than any
  // single reading, because a link that swings is a link that will drop.
  const signalTrend = $derived(
    (snapshot.history ?? [])
      .map((p) => p.signal_dbm)
      .filter((v) => v)
      // Sparkline scales from zero, so plot headroom above the noise floor
      // rather than the raw negative dBm.
      .map((v) => Math.max(0, 100 + v)),
  );

  async function runScan() {
    scanning = true;
    scan = await act(() => api.scan());
    scanning = false;
  }
</script>

<header class="page-head">
  <h1>Uplink</h1>
  <p class="sub">{snapshot.router?.uplink_interface ?? 'wlan0'}</p>
</header>

<div class="grid">
  <Card title="Association">
    {#snippet children()}
      {#if !uplink.connected}
        <div class="disconnected">
          <Status status="critical" label="Not associated" />
        </div>
      {:else}
        <dl>
          <div><dt>Network</dt><dd>{uplink.ssid || '—'}</dd></div>
          <div><dt>Access point</dt><dd class="mono">{uplink.bssid || '—'}</dd></div>
          <div>
            <dt>Channel</dt>
            <dd class="tnum">
              {uplink.channel || '—'}
              <span class="unit">{uplink.band ? `· ${uplink.band}` : ''}</span>
            </dd>
          </div>
          <div>
            <dt>Frequency</dt>
            <dd class="tnum">{uplink.frequency_mhz ? `${uplink.frequency_mhz} MHz` : '—'}</dd>
          </div>
          <div>
            <dt>Signal</dt>
            <dd>
              <span class="tnum">{uplink.signal_dbm ?? '—'} dBm</span>
              <Status status={signal.status} label={signal.label} />
            </dd>
          </div>
          <div>
            <dt>Negotiated rate</dt>
            <dd class="tnum">
              ↓ {uplink.rx_bitrate_bps ? bitrate(uplink.rx_bitrate_bps) : '—'} ·
              ↑ {uplink.tx_bitrate_bps ? bitrate(uplink.tx_bitrate_bps) : '—'}
            </dd>
          </div>
          <div><dt>Address</dt><dd class="mono">{uplink.address || '—'}</dd></div>
          <div>
            <dt>Associated for</dt>
            <dd class="tnum">{uplink.connected_for ? duration(uplink.connected_for) : '—'}</dd>
          </div>
        </dl>

        {#if signalTrend.length > 2}
          <div class="trend">
            <span class="trend-label">Signal, last fifteen minutes</span>
            <Sparkline
              points={signalTrend}
              color="var(--series-1)"
              height={34}
              label="Uplink signal strength trend"
            />
          </div>
        {/if}
      {/if}
    {/snippet}
  </Card>

  <Card title="Interface counters" hint="Since the interface last came up">
    {#snippet children()}
      <dl>
        <div><dt>Received</dt><dd class="tnum">{bytes(link.rx_bytes ?? 0)}</dd></div>
        <div><dt>Transmitted</dt><dd class="tnum">{bytes(link.tx_bytes ?? 0)}</dd></div>
        <div><dt>Receive errors</dt><dd class="tnum">{(link.rx_errors ?? 0).toLocaleString()}</dd></div>
        <div><dt>Transmit errors</dt><dd class="tnum">{(link.tx_errors ?? 0).toLocaleString()}</dd></div>
        <div><dt>Dropped</dt><dd class="tnum">{((link.rx_dropped ?? 0) + (link.tx_dropped ?? 0)).toLocaleString()}</dd></div>
        <div>
          <dt>Retries</dt>
          <dd class="tnum">{(uplink.transmit_retries ?? 0).toLocaleString()}</dd>
        </div>
        <div>
          <dt>Beacon loss</dt>
          <dd class="tnum">{(uplink.beacon_loss ?? 0).toLocaleString()}</dd>
        </div>
        <div><dt>MTU</dt><dd class="tnum">{link.mtu ?? '—'}</dd></div>
      </dl>
    {/snippet}
  </Card>

  <Card title="Visible networks" hint="From the kernel's scan cache" dense>
    {#snippet actions()}
      <Button size="small" busy={scanning} onclick={runScan}>
        {#snippet children()}{scanning ? 'Scanning…' : 'Refresh'}{/snippet}
      </Button>
    {/snippet}
    {#snippet children()}
      {#if !scan}
        <p class="empty">
          Refresh to list nearby access points. This reads the cache the kernel
          already keeps, so it does not take the radio off-channel.
        </p>
      {:else if scan.length === 0}
        <p class="empty">No networks are currently visible.</p>
      {:else}
        <div class="scroll">
          <table>
            <thead>
              <tr>
                <th scope="col">Network</th>
                <th scope="col">BSSID</th>
                <th scope="col" class="num">Channel</th>
                <th scope="col" class="num">Signal</th>
                <th scope="col">Security</th>
              </tr>
            </thead>
            <tbody>
              {#each [...scan].sort((a, b) => b.signal_dbm - a.signal_dbm) as ap (ap.bssid + ap.ssid)}
                <tr class:current={ap.associated}>
                  <td>
                    {ap.ssid || '(hidden)'}
                    {#if ap.associated}<span class="tag">connected</span>{/if}
                  </td>
                  <td class="mono">{ap.bssid}</td>
                  <td class="num tnum">{ap.channel || '—'}<span class="band">{ap.band ? ` ${ap.band}` : ''}</span></td>
                  <td class="num tnum">{ap.signal_dbm} dBm</td>
                  <td class="muted">
                    <!-- RSN detection covers WPA2/WPA3 only. WEP and open
                         networks are indistinguishable here, so the column
                         says what was actually measured. -->
                    {ap.rsn ? 'WPA2/3' : 'none or WEP'}
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    {/snippet}
  </Card>
</div>

<style>
  .page-head {
    margin-bottom: 14px;
  }

  h1 {
    font-size: 17px;
    font-weight: 600;
  }

  .sub {
    color: var(--ink-3);
    font-size: 12px;
    font-family: var(--mono);
    margin-top: 2px;
  }

  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(320px, 1fr));
    gap: 12px;
    align-items: start;
  }

  .grid > :global(:last-child) {
    grid-column: 1 / -1;
  }

  dl {
    display: grid;
    gap: 0;
    margin: 0;
  }

  dl > div {
    display: flex;
    justify-content: space-between;
    align-items: baseline;
    gap: 14px;
    padding: 6px 0;
    border-bottom: 1px solid var(--line);
  }

  dl > div:last-child {
    border-bottom: 0;
  }

  dt {
    color: var(--ink-3);
    font-size: 11.5px;
  }

  dd {
    margin: 0;
    font-size: 12.5px;
    text-align: right;
    display: flex;
    align-items: baseline;
    gap: 8px;
    justify-content: flex-end;
  }

  .unit,
  .band {
    color: var(--ink-3);
    font-size: 11px;
  }

  .mono {
    font-family: var(--mono);
    font-size: 11.5px;
  }

  .trend {
    margin-top: 12px;
    padding-top: 10px;
    border-top: 1px solid var(--line);
  }

  .trend-label {
    display: block;
    color: var(--ink-3);
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    margin-bottom: 6px;
  }

  .disconnected {
    padding: 8px 0;
  }

  .scroll {
    overflow-x: auto;
  }

  table {
    width: 100%;
    border-collapse: collapse;
    font-size: 12px;
    min-width: 560px;
  }

  th {
    text-align: left;
    color: var(--ink-3);
    font-size: 10px;
    font-weight: 500;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    padding: 8px 14px;
    border-bottom: 1px solid var(--line);
  }

  td {
    padding: 7px 14px;
    border-bottom: 1px solid var(--line);
  }

  tbody tr:last-child td {
    border-bottom: 0;
  }

  tr.current {
    background: color-mix(in oklab, var(--accent) 8%, transparent);
  }

  .tag {
    margin-left: 6px;
    font-size: 9.5px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--accent);
    border: 1px solid color-mix(in oklab, var(--accent) 45%, transparent);
    border-radius: 3px;
    padding: 1px 4px;
  }

  .num {
    text-align: right;
    white-space: nowrap;
  }

  .muted {
    color: var(--ink-3);
  }

  .empty {
    color: var(--ink-3);
    font-size: 12px;
    padding: 18px 14px;
    max-width: 54ch;
    line-height: 1.5;
  }
</style>
