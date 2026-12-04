<script>
  import * as Card from '$lib/components/ui/card/index.js';
  import * as Table from '$lib/components/ui/table/index.js';
  import * as Sheet from '$lib/components/ui/sheet/index.js';
  import * as AlertDialog from '$lib/components/ui/alert-dialog/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import { Input } from '$lib/components/ui/input/index.js';
  import { Label } from '$lib/components/ui/label/index.js';
  import { Progress } from '$lib/components/ui/progress/index.js';
  import { Badge } from '$lib/components/ui/badge/index.js';
  import { Switch } from '$lib/components/ui/switch/index.js';
  import Status from '$lib/components/status.svelte';
  import PageHeader from '$lib/components/page-header.svelte';
  import EmptyState from '$lib/components/empty-state.svelte';
  import AllowanceField from '$lib/components/allowance-field.svelte';
  import RateFields from '$lib/components/rate-fields.svelte';
  import ArrowUpDownIcon from '@lucide/svelte/icons/arrow-up-down';
  import { api } from '$lib/api.js';
  import { bytes, bitrate, bitrateShort, dateTime, since } from '$lib/format.js';
  import { share, unlimited } from '$lib/allowance.js';

  let { snapshot, act } = $props();

  let filter = $state('');
  let sortKey = $state('today');
  let selected = $state(null);
  let draft = $state('');
  let confirmBlock = $state(false);

  const clients = $derived(snapshot.clients ?? []);

  const total = (c) => (c.today_rx ?? 0) + (c.today_tx ?? 0);
  const busiest = $derived(Math.max(1, ...clients.map(total)));
  const defaultAllowance = $derived(snapshot.router?.limits?.client_daily ?? 0);

  // Against its own allowance where it has one, against the busiest device
  // otherwise. The allowance is the more useful denominator by far — it is the
  // number that decides whether the device keeps working — but a router with
  // no caps configured still wants the column to mean something.
  const progress = (c) =>
    unlimited(c.limit_bytes) ? (total(c) / busiest) * 100 : share(total(c), c.limit_bytes);

  const SORTS = {
    today: { label: 'Today', next: 'rate', compare: (a, b) => total(b) - total(a) },
    rate: {
      label: 'Live rate',
      next: 'name',
      compare: (a, b) => (b.rx_bps ?? 0) + (b.tx_bps ?? 0) - ((a.rx_bps ?? 0) + (a.tx_bps ?? 0)),
    },
    name: {
      label: 'Name',
      next: 'seen',
      compare: (a, b) =>
        (a.label || a.hostname || a.mac).localeCompare(b.label || b.hostname || b.mac),
    },
    seen: {
      label: 'Last seen',
      next: 'today',
      compare: (a, b) => (b.last_seen_at ?? 0) - (a.last_seen_at ?? 0),
    },
  };

  const shown = $derived.by(() => {
    const needle = filter.trim().toLowerCase();
    const rows = needle
      ? clients.filter((c) =>
          [c.label, c.hostname, c.ip, c.mac].some((v) => (v ?? '').toLowerCase().includes(needle)),
        )
      : [...clients];

    // Online first whatever the sort: a device that is present is the one an
    // operator is usually looking for.
    return rows.sort(
      (a, b) => Number(b.online) - Number(a.online) || SORTS[sortKey].compare(a, b),
    );
  });

  // Re-read the selected device from the snapshot rather than holding a copy,
  // so the sheet's rates keep updating instead of freezing when it opened.
  const detail = $derived(selected ? (clients.find((c) => c.mac === selected) ?? null) : null);

  function open(client) {
    selected = client.mac;
    draft = client.label || '';
  }

  async function saveLabel() {
    if (!detail) return;
    await act(() => api.labelClient(detail.mac, draft), 'Label saved');
  }

  async function setBlocked(blocked) {
    if (!detail) return;
    await act(
      () => api.blockClient(detail.mac, blocked),
      blocked ? 'Device blocked' : 'Device unblocked',
    );
    confirmBlock = false;
  }
</script>

<PageHeader
  title="Clients"
  description={`${clients.filter((c) => c.online).length} online · ${clients.length} seen in 24 hours`}
>
  {#snippet actions()}
    <Input placeholder="Filter devices…" bind:value={filter} class="w-48" />
    <Button variant="outline" size="sm" onclick={() => (sortKey = SORTS[sortKey].next)}>
      <ArrowUpDownIcon class="size-3.5" />
      {SORTS[sortKey].label}
    </Button>
  {/snippet}
</PageHeader>

<Card.Root>
  <Card.Content class="px-0">
    {#if shown.length === 0}
      <EmptyState>
        {clients.length === 0 ? 'No devices have appeared yet.' : 'No device matches that filter.'}
      </EmptyState>
    {:else}
      <div class="overflow-x-auto stack-table">
        <Table.Root>
          <Table.Header>
            <Table.Row>
              <Table.Head>Device</Table.Head>
              <Table.Head>Address</Table.Head>
              <Table.Head class="text-right">Down</Table.Head>
              <Table.Head class="text-right">Up</Table.Head>
              <Table.Head class="w-40">Today</Table.Head>
              <Table.Head>Last seen</Table.Head>
            </Table.Row>
          </Table.Header>
          <Table.Body>
            {#each shown as client (client.mac)}
              <Table.Row class="cursor-pointer" onclick={() => open(client)}>
                <Table.Cell>
                  <div class="flex items-center gap-2">
                    <Status status={client.online ? 'good' : 'muted'} />
                    <span class="font-medium">{client.label || client.hostname || 'unknown'}</span>
                    {#if client.blocked}<Badge variant="outline">blocked</Badge>{/if}
                    {#if client.over_allowance && !client.blocked}
                      <Badge variant="outline">over allowance</Badge>
                    {/if}
                  </div>
                </Table.Cell>
                <Table.Cell data-label="Address" class="font-mono text-xs leading-tight">
                  <span class="tnum block">{client.ip || '—'}</span>
                  <span class="text-muted-foreground block text-[10px]">{client.mac}</span>
                </Table.Cell>
                <Table.Cell data-label="Down" class="tnum text-right whitespace-nowrap">
                  <span class="block">{bitrateShort(client.rx_bps)}</span>
                  {#if client.rate_down}
                    <span class="text-muted-foreground block text-[10px]">
                      cap {bitrate(client.rate_down)}
                    </span>
                  {/if}
                </Table.Cell>
                <Table.Cell data-label="Up" class="tnum text-right whitespace-nowrap">
                  <span class="block">{bitrateShort(client.tx_bps)}</span>
                  {#if client.rate_up}
                    <span class="text-muted-foreground block text-[10px]">
                      cap {bitrate(client.rate_up)}
                    </span>
                  {/if}
                </Table.Cell>
                <Table.Cell data-label="Today">
                  <!-- One series, one colour. A ramp keyed to size would
                       double-encode the bar length as hue. -->
                  <Progress value={progress(client)} class="mb-1" />
                  <span class="tnum text-xs">
                    {bytes(total(client))}{#if !unlimited(client.limit_bytes)}<span
                        class="text-muted-foreground"> / {bytes(client.limit_bytes)}</span
                      >{/if}
                  </span>
                </Table.Cell>
                <Table.Cell data-label="Last seen" class="text-muted-foreground whitespace-nowrap">
                  {client.online ? 'now' : since(client.last_seen_at)}
                </Table.Cell>
              </Table.Row>
            {/each}
          </Table.Body>
        </Table.Root>
      </div>
    {/if}
  </Card.Content>
</Card.Root>

<Sheet.Root open={detail !== null} onOpenChange={(v) => !v && (selected = null)}>
  <Sheet.Content side="right" class="w-full overflow-y-auto pb-6 sm:max-w-md">
    {#if detail}
      <Sheet.Header>
        <Sheet.Title>{detail.label || detail.hostname || detail.mac}</Sheet.Title>
        <Sheet.Description>
          <Status
            status={detail.online ? 'good' : 'muted'}
            label={detail.online ? 'Online now' : `Last seen ${since(detail.last_seen_at)}`}
          />
        </Sheet.Description>
      </Sheet.Header>

      <div class="space-y-6 px-4">
        <div class="space-y-2">
          <Label for="device-label">Label</Label>
          <div class="flex gap-2">
            <Input
              id="device-label"
              bind:value={draft}
              maxlength={64}
              placeholder={detail.hostname || detail.mac}
            />
            <Button onclick={saveLabel}>Save</Button>
          </div>
          <p class="text-muted-foreground text-xs">
            A name of your own, kept across leases and reboots.
          </p>
        </div>

        <dl class="grid grid-cols-2 gap-x-4 gap-y-3 text-sm">
          <div>
            <dt class="text-muted-foreground text-xs">Address</dt>
            <dd class="tnum font-mono">{detail.ip || '—'}</dd>
          </div>
          <div>
            <dt class="text-muted-foreground text-xs">Hardware</dt>
            <dd class="font-mono text-xs">{detail.mac}</dd>
          </div>
          <div>
            <dt class="text-muted-foreground text-xs">Download now</dt>
            <dd class="tnum">{bitrateShort(detail.rx_bps)}</dd>
          </div>
          <div>
            <dt class="text-muted-foreground text-xs">Upload now</dt>
            <dd class="tnum">{bitrateShort(detail.tx_bps)}</dd>
          </div>
          <div>
            <dt class="text-muted-foreground text-xs">Today down</dt>
            <dd class="tnum">{bytes(detail.today_rx ?? 0)}</dd>
          </div>
          <div>
            <dt class="text-muted-foreground text-xs">Today up</dt>
            <dd class="tnum">{bytes(detail.today_tx ?? 0)}</dd>
          </div>
          <div>
            <dt class="text-muted-foreground text-xs">First seen</dt>
            <dd class="tnum">{dateTime(detail.first_seen_at)}</dd>
          </div>
          <div>
            <dt class="text-muted-foreground text-xs">Last seen</dt>
            <dd class="tnum">{dateTime(detail.last_seen_at)}</dd>
          </div>
        </dl>

        <div class="space-y-3 border-t pt-4">
          <AllowanceField
            id="device-allowance"
            limit={detail.daily_limit ?? null}
            inherited={defaultAllowance}
            label="Daily allowance"
            description="Past this, the device loses everything beyond the router until midnight."
            onSave={(limit) =>
              act(() => api.clientLimits(detail.mac, limit, detail.uncapped), 'Allowance saved')}
          />

          <div class="flex items-start justify-between gap-4">
            <div>
              <p class="text-sm font-medium">Never cap this device</p>
              <p class="text-muted-foreground text-xs">
                For the ones that must keep working whatever the day has cost — the router's own
                administrator, a printer, anything on the far end of a support call.
              </p>
            </div>
            <Switch
              checked={Boolean(detail.uncapped)}
              onCheckedChange={(uncapped) =>
                act(
                  () => api.clientLimits(detail.mac, detail.daily_limit ?? null, uncapped),
                  uncapped ? 'Allowance lifted' : 'Allowance restored',
                )}
              aria-label="Never cap this device"
            />
          </div>

          {#if detail.over_allowance}
            <p class="text-muted-foreground text-sm">
              This device has spent today's allowance and is not being forwarded. It comes back at
              midnight, or as soon as you raise the number above.
            </p>
          {/if}
        </div>

        <div class="space-y-3 border-t pt-4">
          <RateFields
            id="device-rate"
            key={detail.mac}
            down={detail.rate_down ?? null}
            up={detail.rate_up ?? null}
            onSave={(down, up) =>
              act(() => api.clientRates(detail.mac, down, up), 'Speed cap saved')}
          />
        </div>

        <div class="border-t pt-4">
          {#if detail.blocked}
            <p class="text-muted-foreground mb-2 text-sm">
              This device is blocked. It still gets an address and can reach the router, but
              nothing beyond it.
            </p>
            <Button variant="outline" size="sm" onclick={() => setBlocked(false)}>
              Unblock this device
            </Button>
          {:else}
            <p class="text-muted-foreground mb-2 text-sm">
              Blocking denies this device everything past the router. It keeps its lease, so it
              reports a working connection with no internet rather than dropping off the network.
            </p>
            <Button variant="outline" size="sm" onclick={() => (confirmBlock = true)}>
              Block this device
            </Button>
          {/if}
        </div>
      </div>
    {/if}
  </Sheet.Content>
</Sheet.Root>

<AlertDialog.Root bind:open={confirmBlock}>
  <AlertDialog.Content>
    <AlertDialog.Header>
      <AlertDialog.Title>
        Block {detail?.label || detail?.hostname || detail?.mac}?
      </AlertDialog.Title>
      <AlertDialog.Description>
        It loses access to everything beyond the router immediately. DHCP and DNS keep answering,
        so it holds its lease and simply cannot reach anything.
      </AlertDialog.Description>
    </AlertDialog.Header>
    <AlertDialog.Footer>
      <AlertDialog.Cancel>Cancel</AlertDialog.Cancel>
      <AlertDialog.Action
        variant="outline"
        onclick={() => setBlocked(true)}
      >
        Block
      </AlertDialog.Action>
    </AlertDialog.Footer>
  </AlertDialog.Content>
</AlertDialog.Root>
