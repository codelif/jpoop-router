<script>
  import * as Card from '$lib/components/ui/card/index.js';
  import * as Table from '$lib/components/ui/table/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import { Badge } from '$lib/components/ui/badge/index.js';
  import Status from '$lib/components/status.svelte';
  import Sparkline from '$lib/components/sparkline.svelte';
  import PageHeader from '$lib/components/page-header.svelte';
  import EmptyState from '$lib/components/empty-state.svelte';
  import DescriptionList from '$lib/components/description-list.svelte';
  import LinkQuality from '$lib/components/link-quality.svelte';
  import RefreshCwIcon from '@lucide/svelte/icons/refresh-cw';
  import { api } from '$lib/api.js';
  import { bitrate, bytes, duration, signalQuality } from '$lib/format.js';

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

  // Only networks with a configured profile can be joined: the profile is what
  // holds the credentials, and the daemon refuses a name it does not know.
  const profiles = $derived(snapshot.router?.uplink_profiles ?? []);
  const profileFor = (ssid) => profiles.find((p) => p.ssid === ssid);

  let connecting = $state(null);

  async function connect(profile) {
    connecting = profile.name;
    await act(() => api.selectUplink(profile.name), `Switching to ${profile.name}`);
    connecting = null;
  }
</script>

<PageHeader title="Uplink" description={snapshot.router?.uplink_interface ?? 'wlan0'} />

<div class="grid gap-4 lg:grid-cols-2">
  <Card.Root>
    <Card.Header>
      <Card.Title>Association</Card.Title>
    </Card.Header>
    <Card.Content>
      {#if !uplink.connected}
        <Status status="critical" label="Not associated" />
      {:else}
        <DescriptionList
          rows={[
            ['Network', uplink.ssid || '—'],
            ['Access point', uplink.bssid || '—', 'mono'],
            [
              'Channel',
              `${uplink.channel || '—'}${uplink.band ? ` · ${uplink.band}` : ''}`,
              'tnum',
            ],
            ['Frequency', uplink.frequency_mhz ? `${uplink.frequency_mhz} MHz` : '—', 'tnum'],
            [
              'Negotiated rate',
              `↓ ${uplink.rx_bitrate_bps ? bitrate(uplink.rx_bitrate_bps) : '—'} · ↑ ${
                uplink.tx_bitrate_bps ? bitrate(uplink.tx_bitrate_bps) : '—'
              }`,
              'tnum',
            ],
            ['Address', uplink.address || '—', 'mono'],
            ['Associated for', uplink.connected_for ? duration(uplink.connected_for) : '—', 'tnum'],
          ]}
        >
          {#snippet extra()}
            <div class="flex items-center justify-between gap-4 py-2">
              <dt class="text-muted-foreground text-sm">Signal</dt>
              <dd class="flex items-center gap-2 text-sm">
                <span class="tnum">{uplink.signal_dbm ?? '—'} dBm</span>
                <Status status={signal.status} label={signal.label} />
              </dd>
            </div>
          {/snippet}
        </DescriptionList>

        {#if signalTrend.length > 2}
          <div class="mt-4">
            <span class="text-muted-foreground text-xs">Signal, last fifteen minutes</span>
            <div class="mt-1 h-9">
              <Sparkline
                points={signalTrend}
                color="var(--chart-1)"
                height={34}
                label="Uplink signal strength trend"
              />
            </div>
          </div>
        {/if}
      {/if}
    </Card.Content>
  </Card.Root>

  <Card.Root>
    <Card.Header>
      <Card.Title>Interface counters</Card.Title>
      <Card.Description>Since the interface last came up</Card.Description>
    </Card.Header>
    <Card.Content>
      <DescriptionList
        rows={[
          ['Received', bytes(link.rx_bytes ?? 0), 'tnum'],
          ['Transmitted', bytes(link.tx_bytes ?? 0), 'tnum'],
          ['Receive errors', (link.rx_errors ?? 0).toLocaleString(), 'tnum'],
          ['Transmit errors', (link.tx_errors ?? 0).toLocaleString(), 'tnum'],
          [
            'Dropped',
            ((link.rx_dropped ?? 0) + (link.tx_dropped ?? 0)).toLocaleString(),
            'tnum',
          ],
          ['Retries', (uplink.transmit_retries ?? 0).toLocaleString(), 'tnum'],
          ['Beacon loss', (uplink.beacon_loss ?? 0).toLocaleString(), 'tnum'],
          ['MTU', String(link.mtu ?? '—'), 'tnum'],
        ]}
      />
    </Card.Content>
  </Card.Root>

  <LinkQuality />

  <Card.Root class="lg:col-span-2">
    <Card.Header>
      <Card.Title>Visible networks</Card.Title>
      <Card.Description>From the kernel's scan cache</Card.Description>
      <Card.Action>
        <Button variant="outline" size="sm" disabled={scanning} onclick={runScan}>
          <RefreshCwIcon class="size-3.5" />
          {scanning ? 'Scanning…' : 'Refresh'}
        </Button>
      </Card.Action>
    </Card.Header>
    <Card.Content class="px-0">
      {#if !scan}
        <EmptyState>
          Refresh to list nearby access points. This reads the cache the kernel already keeps, so
          it does not take the radio off-channel.
        </EmptyState>
      {:else if scan.length === 0}
        <EmptyState>No networks are currently visible.</EmptyState>
      {:else}
        <div class="overflow-x-auto stack-table">
          <Table.Root>
            <Table.Header>
              <Table.Row>
                <Table.Head>Network</Table.Head>
                <Table.Head>BSSID</Table.Head>
                <Table.Head class="text-right">Channel</Table.Head>
                <Table.Head class="text-right">Signal</Table.Head>
                <Table.Head>Security</Table.Head>
                <Table.Head class="w-24"><span class="sr-only">Actions</span></Table.Head>
              </Table.Row>
            </Table.Header>
            <Table.Body>
              {#each [...scan].sort((a, b) => b.signal_dbm - a.signal_dbm) as ap (ap.bssid + ap.ssid)}
                <Table.Row class={ap.associated ? 'bg-muted/50' : ''}>
                  <Table.Cell>
                    {ap.ssid || '(hidden)'}
                    {#if ap.associated}<Badge variant="secondary" class="ml-2">connected</Badge>{/if}
                  </Table.Cell>
                  <Table.Cell data-label="BSSID" class="font-mono text-xs">{ap.bssid}</Table.Cell>
                  <Table.Cell data-label="Channel" class="tnum text-right whitespace-nowrap">
                    {ap.channel || '—'}<span class="text-muted-foreground">
                      {ap.band ? ` ${ap.band}` : ''}</span
                    >
                  </Table.Cell>
                  <Table.Cell data-label="Signal" class="tnum text-right whitespace-nowrap">
                    {ap.signal_dbm} dBm
                  </Table.Cell>
                  <Table.Cell data-label="Security" class="text-muted-foreground">
                    <!-- RSN detection covers WPA2/WPA3 only. WEP and open
                         networks are indistinguishable here, so the column
                         says what was actually measured. -->
                    {ap.rsn ? 'WPA2/3' : 'none or WEP'}
                  </Table.Cell>
                  <Table.Cell class="text-right">
                    {@const profile = profileFor(ap.ssid)}
                    {#if profile && !ap.associated}
                      <Button
                        variant="outline"
                        size="sm"
                        disabled={connecting !== null}
                        onclick={() => connect(profile)}
                      >
                        {connecting === profile.name ? 'Joining…' : 'Connect'}
                      </Button>
                    {/if}
                  </Table.Cell>
                </Table.Row>
              {/each}
            </Table.Body>
          </Table.Root>
        </div>
      {/if}
    </Card.Content>
  </Card.Root>
</div>
