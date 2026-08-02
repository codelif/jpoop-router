<script>
  import Card from '../components/Card.svelte';
  import Button from '../components/Button.svelte';
  import { api } from '../lib/api.js';
  import { bytes } from '../lib/format.js';

  let { snapshot, act } = $props();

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

<header class="page-head">
  <div>
    <h1>Usage</h1>
    <p class="sub">
      Counted on the uplink interface, so the totals include tunnel overhead and
      the router's own probes as well as client traffic.
    </p>
  </div>
  <Button size="small" onclick={() => (location.href = '/api/usage.csv')}>
    {#snippet children()}Export CSV{/snippet}
  </Button>
</header>

<Card dense>
  {#snippet children()}
    {#if loading}
      <p class="empty">Loading…</p>
    {:else if days.length === 0}
      <p class="empty">No usage has been recorded yet.</p>
    {:else}
      <div class="scroll">
        <table>
          <thead>
            <tr>
              <th scope="col">Day</th>
              <th scope="col">Credential</th>
              <th scope="col" class="num">Download</th>
              <th scope="col" class="num">Upload</th>
              <th scope="col">Total</th>
            </tr>
          </thead>
          <tbody>
            {#each days as day (day.day)}
              {#each day.entries as entry, index (entry.day + entry.username)}
                <tr class:day-start={index === 0}>
                  <td class="day tnum">{index === 0 ? day.day : ''}</td>
                  <td>{entry.username}</td>
                  <td class="num tnum">{bytes(entry.rx_bytes)}</td>
                  <td class="num tnum">{bytes(entry.tx_bytes)}</td>
                  <td class="total">
                    <!-- One measure, one colour: a magnitude ramp here would
                         re-encode the bar length as hue. -->
                    <span class="bar" aria-hidden="true">
                      <span
                        style:width={`${((entry.rx_bytes + entry.tx_bytes) / peakDay) * 100}%`}
                      ></span>
                    </span>
                    <span class="tnum">{bytes(entry.rx_bytes + entry.tx_bytes)}</span>
                  </td>
                </tr>
              {/each}
            {/each}
          </tbody>
        </table>
      </div>
    {/if}
  {/snippet}
</Card>

<style>
  .page-head {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 14px;
    margin-bottom: 14px;
  }

  h1 {
    font-size: 17px;
    font-weight: 600;
  }

  .sub {
    color: var(--ink-3);
    font-size: 12px;
    margin-top: 2px;
    max-width: 66ch;
    line-height: 1.5;
  }

  .scroll {
    overflow-x: auto;
  }

  table {
    width: 100%;
    border-collapse: collapse;
    font-size: 12px;
    min-width: 620px;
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
    padding: 6px 14px;
  }

  tr.day-start td {
    border-top: 1px solid var(--line);
  }

  tbody tr:first-child td {
    border-top: 0;
  }

  .day {
    color: var(--ink-3);
    white-space: nowrap;
  }

  .num {
    text-align: right;
    white-space: nowrap;
  }

  .total {
    min-width: 160px;
  }

  .bar {
    display: block;
    height: 3px;
    background: var(--surface-3);
    border-radius: 2px;
    margin-bottom: 4px;
    overflow: hidden;
  }

  .bar span {
    display: block;
    height: 100%;
    background: var(--series-1);
    border-radius: 2px;
    min-width: 2px;
  }

  .empty {
    color: var(--ink-3);
    font-size: 12px;
    padding: 20px 14px;
  }
</style>
