<script>
  import * as Card from '$lib/components/ui/card/index.js';
  import * as Table from '$lib/components/ui/table/index.js';
  import * as Select from '$lib/components/ui/select/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import { Skeleton } from '$lib/components/ui/skeleton/index.js';
  import Status from '$lib/components/status.svelte';
  import PageHeader from '$lib/components/page-header.svelte';
  import EmptyState from '$lib/components/empty-state.svelte';
  import RefreshCwIcon from '@lucide/svelte/icons/refresh-cw';
  import { api } from '$lib/api.js';
  import { dateTime } from '$lib/format.js';

  let { act } = $props();

  let rows = $state(null);
  let loading = $state(true);
  let level = $state('all');
  let component = $state('all');

  async function load() {
    loading = true;
    rows = (await act(() => api.events(400))) ?? [];
    loading = false;
  }

  $effect(() => {
    load();
  });

  const components = $derived([...new Set((rows ?? []).map((e) => e.component))].sort());

  const filtered = $derived(
    (rows ?? []).filter(
      (event) =>
        (level === 'all' || event.level === level) &&
        (component === 'all' || event.component === component),
    ),
  );

  const LEVELS = { all: 'All levels', info: 'Info', warning: 'Warning', error: 'Error' };

  function statusFor(eventLevel) {
    if (eventLevel === 'error') return 'critical';
    if (eventLevel === 'warning') return 'warning';
    return 'muted';
  }
</script>

<PageHeader title="Events" description="Health transitions and administrative actions, newest first.">
  {#snippet actions()}
    <Button variant="outline" size="sm" onclick={load} disabled={loading}>
      <RefreshCwIcon class="size-3.5" />
      Refresh
    </Button>
  {/snippet}
</PageHeader>

<!-- Filters sit in one row above the table, not inside it. -->
<div class="mb-4 flex flex-wrap items-center gap-2">
  <Select.Root type="single" bind:value={level}>
    <Select.Trigger class="w-40">{LEVELS[level]}</Select.Trigger>
    <Select.Content>
      {#each Object.entries(LEVELS) as [value, label] (value)}
        <Select.Item {value}>{label}</Select.Item>
      {/each}
    </Select.Content>
  </Select.Root>

  <Select.Root type="single" bind:value={component}>
    <Select.Trigger class="w-48">
      {component === 'all' ? 'All components' : component}
    </Select.Trigger>
    <Select.Content>
      <Select.Item value="all">All components</Select.Item>
      {#each components as name (name)}
        <Select.Item value={name}>{name}</Select.Item>
      {/each}
    </Select.Content>
  </Select.Root>

  <span class="text-muted-foreground text-sm" aria-live="polite">
    {filtered.length} shown
  </span>
</div>

<Card.Root>
  <Card.Content class="px-0">
    {#if loading}
      <div class="space-y-3 px-6 py-4">
        {#each Array(8) as _, i (i)}
          <Skeleton class="h-7" />
        {/each}
      </div>
    {:else if filtered.length === 0}
      <EmptyState>
        {(rows ?? []).length === 0 ? 'Nothing logged yet.' : 'No event matches those filters.'}
      </EmptyState>
    {:else}
      <div class="overflow-x-auto">
        <Table.Root>
          <Table.Header>
            <Table.Row>
              <Table.Head class="w-8"><span class="sr-only">Level</span></Table.Head>
              <Table.Head class="w-36">When</Table.Head>
              <Table.Head class="hidden w-32 sm:table-cell">Component</Table.Head>
              <Table.Head>Message</Table.Head>
            </Table.Row>
          </Table.Header>
          <Table.Body>
            {#each filtered as event (event.id)}
              <Table.Row>
                <Table.Cell>
                  <Status status={statusFor(event.level)} title={event.level} />
                </Table.Cell>
                <Table.Cell class="text-muted-foreground tnum whitespace-nowrap">
                  <time datetime={new Date(event.created_at * 1000).toISOString()}>
                    {dateTime(event.created_at)}
                  </time>
                </Table.Cell>
                <Table.Cell class="text-muted-foreground hidden font-mono text-xs sm:table-cell">
                  {event.component}
                </Table.Cell>
                <Table.Cell>
                  {event.message}
                  {#if event.username || event.actor}
                    <span class="text-muted-foreground ml-1 text-xs">
                      ({event.username || event.actor})
                    </span>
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
