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
  import Status from '$lib/components/status.svelte';
  import PageHeader from '$lib/components/page-header.svelte';
  import EmptyState from '$lib/components/empty-state.svelte';
  import ArrowUpDownIcon from '@lucide/svelte/icons/arrow-up-down';
  import { api } from '$lib/api.js';
  import { bytes, bitrateShort, dateTime, since } from '$lib/format.js';

  let { snapshot, act } = $props();

  let filter = $state('');
  let sortKey = $state('today');
  let selected = $state(null);
  let draft = $state('');
  let confirmBlock = $state(false);

  const clients = $derived(snapshot.clients ?? []);

  const total = (c) => (c.today_rx ?? 0) + (c.today_tx ?? 0);
  const busiest = $derived(Math.max(1, ...clients.map(total)));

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
                  </div>
                </Table.Cell>
                <Table.Cell data-label="Address" class="font-mono text-xs leading-tight">
                  <span class="tnum block">{client.ip || '—'}</span>
                  <span class="text-muted-foreground block text-[10px]">{client.mac}</span>
                </Table.Cell>
                <Table.Cell data-label="Down" class="tnum text-right whitespace-nowrap">
                  {bitrateShort(client.rx_bps)}
                </Table.Cell>
                <Table.Cell data-label="Up" class="tnum text-right whitespace-nowrap">
                  {bitrateShort(client.tx_bps)}
                </Table.Cell>
                <Table.Cell data-label="Today">
                  <!-- One series, one colour. A ramp keyed to size would
                       double-encode the bar length as hue. -->
                  <Progress value={(total(client) / busiest) * 100} class="mb-1" />
                  <span class="tnum text-xs">{bytes(total(client))}</span>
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
  <Sheet.Content side="right" class="w-full sm:max-w-md">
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
