<script>
  /**
   * What the public file browser is costing.
   *
   * The browser at "/" is the only thing on this router that serves traffic to
   * people who are not the operator, and the only one whose bill lands on the
   * uplink's metered quota. This panel is where that shows up.
   *
   * The two columns are not the same number twice. Bytes served to the LAN
   * never crossed the uplink — the router read from a campus file server and
   * wrote to a campus client, both legs inside the same network. Bytes served
   * over the relay were pulled in and pushed back out, and only those are
   * charged against the budget.
   */
  import * as Card from '$lib/components/ui/card/index.js';
  import * as Table from '$lib/components/ui/table/index.js';
  import { Progress } from '$lib/components/ui/progress/index.js';
  import { Skeleton } from '$lib/components/ui/skeleton/index.js';
  import EmptyState from '$lib/components/empty-state.svelte';
  import { api } from '$lib/api.js';
  import { bytes, percent } from '$lib/format.js';

  let { act } = $props();

  let status = $state(null);
  let loading = $state(true);

  async function load() {
    loading = true;
    status = await act(() => api.fileserver());
    loading = false;
  }

  $effect(() => {
    load();
  });

  // One row per day, with the two paths side by side.
  const days = $derived.by(() => {
    const grouped = new Map();
    for (const row of status?.usage ?? []) {
      const day = grouped.get(row.day) ?? { day: row.day, relayed: 0, lan: 0, requests: 0 };
      if (row.relayed) day.relayed += row.bytes;
      else day.lan += row.bytes;
      day.requests += row.requests;
      grouped.set(row.day, day);
    }
    return [...grouped.values()].sort((left, right) => right.day.localeCompare(left.day));
  });

  const budgeted = $derived((status?.daily_budget ?? 0) > 0);
</script>

<Card.Root>
  <Card.Header>
    <Card.Title>File browser</Card.Title>
    <Card.Description>
      The public page at “/”, reading as {status?.account ?? '—'}
    </Card.Description>
  </Card.Header>

  <Card.Content class="grid gap-4">
    {#if loading}
      <Skeleton class="h-16 w-full" />
    {:else if !status?.enabled}
      <EmptyState>The file browser is not enabled on this router.</EmptyState>
    {:else}
      <div class="grid grid-cols-2 gap-4 sm:grid-cols-4">
        <div>
          <p class="silk">over the relay today</p>
          <p class="readout-lg text-exposed mt-1">{bytes(status.relayed_today ?? 0)}</p>
        </div>
        <div>
          <p class="silk">daily budget</p>
          <p class="readout-lg text-ink-dim mt-1">
            {budgeted ? bytes(status.daily_budget) : '—'}
          </p>
        </div>
        <div>
          <p class="silk">signed in</p>
          <p class="readout-lg text-ink-dim mt-1">{status.sessions ?? 0}</p>
        </div>
        <div>
          <p class="silk">downloading now</p>
          <p class="readout-lg text-ink-dim mt-1">{status.transfers ?? 0}</p>
        </div>
      </div>

      {#if budgeted}
        <div class="grid gap-1.5">
          <Progress value={percent(status.relayed_today ?? 0, status.daily_budget)} />
          <p class="silk">
            {#if (status.relayed_today ?? 0) >= status.daily_budget}
              spent, so downloads over the internet are refused until midnight
            {:else}
              {bytes(status.daily_budget - (status.relayed_today ?? 0))} left today
            {/if}
          </p>
        </div>
      {:else}
        <p class="text-ink-faint text-xs">
          No daily budget is set. Every byte this page serves over the relay
          leaves on the metered uplink; set
          <span class="readout">fileserver.limits.daily_budget</span> to cap it.
        </p>
      {/if}

      {#if days.length === 0}
        <EmptyState>Nothing has been served yet.</EmptyState>
      {:else}
        <Table.Root>
          <Table.Header>
            <Table.Row>
              <Table.Head>Day</Table.Head>
              <Table.Head class="text-right">Relayed</Table.Head>
              <Table.Head class="text-right">On the LAN</Table.Head>
              <Table.Head class="text-right">Requests</Table.Head>
            </Table.Row>
          </Table.Header>
          <Table.Body>
            {#each days.slice(0, 14) as day (day.day)}
              <Table.Row>
                <Table.Cell class="readout">{day.day}</Table.Cell>
                <Table.Cell class="readout text-exposed text-right">
                  {day.relayed ? bytes(day.relayed) : '—'}
                </Table.Cell>
                <Table.Cell class="readout text-ink-dim text-right">
                  {day.lan ? bytes(day.lan) : '—'}
                </Table.Cell>
                <Table.Cell class="readout text-ink-dim text-right">{day.requests}</Table.Cell>
              </Table.Row>
            {/each}
          </Table.Body>
        </Table.Root>
      {/if}
    {/if}
  </Card.Content>
</Card.Root>
