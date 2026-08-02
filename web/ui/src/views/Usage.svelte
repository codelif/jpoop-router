<script>
  import * as Card from '$lib/components/ui/card/index.js';
  import * as Table from '$lib/components/ui/table/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import { Progress } from '$lib/components/ui/progress/index.js';
  import { Skeleton } from '$lib/components/ui/skeleton/index.js';
  import PageHeader from '$lib/components/page-header.svelte';
  import EmptyState from '$lib/components/empty-state.svelte';
  import DownloadIcon from '@lucide/svelte/icons/download';
  import { api } from '$lib/api.js';
  import { bytes } from '$lib/format.js';

  let { act } = $props();

  let rows = $state(null);
  let loading = $state(true);

  async function load() {
    loading = true;
    rows = (await act(() => api.usage(400))) ?? [];
    loading = false;
  }

  $effect(() => {
    load();
  });

  // Group by day so the table reads as a diary rather than a flat list.
  const days = $derived.by(() => {
    if (!rows) return [];
    const grouped = new Map();
    for (const row of rows) {
      if (!grouped.has(row.day)) grouped.set(row.day, []);
      grouped.get(row.day).push(row);
    }
    return [...grouped.entries()].map(([day, entries]) => ({
      day,
      entries,
      total: entries.reduce((sum, e) => sum + e.rx_bytes + e.tx_bytes, 0),
    }));
  });

  const peakDay = $derived(Math.max(1, ...days.map((d) => d.total)));
</script>

<PageHeader
  title="Usage"
  description="Counted on the uplink interface, so the totals include tunnel overhead and the router's own probes as well as client traffic."
>
  {#snippet actions()}
    <Button variant="outline" size="sm" onclick={() => (location.href = '/api/usage.csv')}>
      <DownloadIcon class="size-3.5" />
      Export CSV
    </Button>
  {/snippet}
</PageHeader>

<Card.Root>
  <Card.Content class="px-0">
    {#if loading}
      <div class="space-y-3 px-6 py-4">
        {#each Array(6) as _, i (i)}
          <Skeleton class="h-8" />
        {/each}
      </div>
    {:else if days.length === 0}
      <EmptyState>No usage has been recorded yet.</EmptyState>
    {:else}
      <div class="overflow-x-auto">
        <Table.Root>
          <Table.Header>
            <Table.Row>
              <Table.Head>Day</Table.Head>
              <Table.Head>Credential</Table.Head>
              <Table.Head class="text-right">Download</Table.Head>
              <Table.Head class="text-right">Upload</Table.Head>
              <Table.Head class="w-48">Total</Table.Head>
            </Table.Row>
          </Table.Header>
          <Table.Body>
            {#each days as day (day.day)}
              {#each day.entries as entry, index (entry.day + entry.username)}
                <Table.Row class={index === 0 ? 'border-t-2' : ''}>
                  <Table.Cell class="text-muted-foreground tnum whitespace-nowrap">
                    {index === 0 ? day.day : ''}
                  </Table.Cell>
                  <Table.Cell>{entry.username}</Table.Cell>
                  <Table.Cell class="tnum text-right whitespace-nowrap">
                    {bytes(entry.rx_bytes)}
                  </Table.Cell>
                  <Table.Cell class="tnum text-right whitespace-nowrap">
                    {bytes(entry.tx_bytes)}
                  </Table.Cell>
                  <Table.Cell>
                    <!-- One measure, one colour: a magnitude ramp here would
                         re-encode the bar length as hue. -->
                    <Progress
                      value={((entry.rx_bytes + entry.tx_bytes) / peakDay) * 100}
                      class="mb-1"
                    />
                    <span class="tnum text-xs">{bytes(entry.rx_bytes + entry.tx_bytes)}</span>
                  </Table.Cell>
                </Table.Row>
              {/each}
            {/each}
          </Table.Body>
        </Table.Root>
      </div>
    {/if}
  </Card.Content>
</Card.Root>
