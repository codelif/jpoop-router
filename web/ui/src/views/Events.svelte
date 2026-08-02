<script>
  import Card from '../components/Card.svelte';
  import Status from '../components/Status.svelte';
  import Button from '../components/Button.svelte';
  import { api } from '../lib/api.js';
  import { dateTime } from '../lib/format.js';

  let { snapshot, act } = $props();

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

  function statusFor(eventLevel) {
    if (eventLevel === 'error') return 'critical';
    if (eventLevel === 'warning') return 'warning';
    return 'muted';
  }
</script>

<header class="page-head">
  <div>
    <h1>Events</h1>
    <p class="sub">Health transitions and administrative actions, newest first.</p>
  </div>
  <Button size="small" onclick={load} busy={loading}>
    {#snippet children()}Refresh{/snippet}
  </Button>
</header>

<!-- Filters sit in one row above the table, not inside it. -->
<div class="filters">
  <label>
    <span>Level</span>
    <select bind:value={level}>
      <option value="all">All</option>
      <option value="info">Info</option>
      <option value="warning">Warning</option>
      <option value="error">Error</option>
    </select>
  </label>
  <label>
    <span>Component</span>
    <select bind:value={component}>
      <option value="all">All</option>
      {#each components as name}
        <option value={name}>{name}</option>
      {/each}
    </select>
  </label>
  <span class="count tnum">{filtered.length} shown</span>
</div>

<Card dense>
  {#snippet children()}
    {#if loading}
      <p class="empty">Loading…</p>
    {:else if filtered.length === 0}
      <p class="empty">No events match these filters.</p>
    {:else}
      <ul>
        {#each filtered as event (event.id)}
          <li>
            <Status status={statusFor(event.level)} label="" title={event.level} />
            <time class="tnum" datetime={new Date(event.created_at * 1000).toISOString()}>
              {dateTime(event.created_at)}
            </time>
            <span class="component">{event.component}</span>
            <span class="message">
              {event.message}
              {#if event.username}<span class="who">{event.username}</span>{/if}
              {#if event.actor}<span class="who">by {event.actor}</span>{/if}
            </span>
          </li>
        {/each}
      </ul>
    {/if}
  {/snippet}
</Card>

<style>
  .page-head {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 14px;
    margin-bottom: 12px;
  }

  h1 {
    font-size: 17px;
    font-weight: 600;
  }

  .sub {
    color: var(--ink-3);
    font-size: 12px;
    margin-top: 2px;
  }

  .filters {
    display: flex;
    align-items: center;
    gap: 12px;
    margin-bottom: 10px;
    flex-wrap: wrap;
  }

  .filters label {
    display: flex;
    align-items: center;
    gap: 6px;
  }

  .filters span {
    color: var(--ink-3);
    font-size: 11px;
  }

  select {
    background: var(--surface-2);
    border: 1px solid var(--line-strong);
    border-radius: var(--radius-sm);
    padding: 4px 7px;
    font-size: 12px;
  }

  .count {
    color: var(--ink-3);
    font-size: 11px;
    margin-left: auto;
  }

  ul {
    list-style: none;
    margin: 0;
    padding: 0;
  }

  li {
    display: grid;
    grid-template-columns: 14px 108px 84px minmax(0, 1fr);
    align-items: baseline;
    gap: 10px;
    padding: 7px 14px;
    border-bottom: 1px solid var(--line);
    font-size: 12px;
  }

  li:last-child {
    border-bottom: 0;
  }

  li:hover {
    background: var(--surface-2);
  }

  time {
    color: var(--ink-3);
    font-size: 11px;
    white-space: nowrap;
  }

  .component {
    color: var(--ink-3);
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .message {
    min-width: 0;
    overflow-wrap: anywhere;
  }

  .who {
    color: var(--ink-3);
    margin-left: 7px;
    font-size: 11px;
  }

  .empty {
    color: var(--ink-3);
    font-size: 12px;
    padding: 20px 14px;
  }

  @media (max-width: 700px) {
    li {
      grid-template-columns: 14px minmax(0, 1fr);
      row-gap: 2px;
    }

    time,
    .component {
      grid-column: 2;
    }

    .message {
      grid-column: 2;
    }
  }
</style>
