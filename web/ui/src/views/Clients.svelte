<script>
  import Card from '../components/Card.svelte';
  import Status from '../components/Status.svelte';
  import Button from '../components/Button.svelte';
  import { api } from '../lib/api.js';
  import { bytes, bitrateShort, dateTime, since } from '../lib/format.js';

  let { snapshot, act } = $props();

  let editing = $state(null);
  let draft = $state('');

  const clients = $derived(snapshot.clients ?? []);
  const busiest = $derived(
    Math.max(1, ...clients.map((c) => (c.today_rx ?? 0) + (c.today_tx ?? 0))),
  );

  function startEdit(client) {
    editing = client.mac;
    draft = client.label || '';
  }

  async function saveLabel(mac) {
    await act(() => api.labelClient(mac, draft), 'Label saved');
    editing = null;
  }
</script>

<header class="page-head">
  <h1>Clients</h1>
  <p class="sub">{clients.filter((c) => c.online).length} online · {clients.length} seen in 24 hours</p>
</header>

<Card dense>
  {#snippet children()}
    {#if clients.length === 0}
      <p class="empty">No devices have appeared yet.</p>
    {:else}
      <div class="scroll">
        <table>
          <thead>
            <tr>
              <th scope="col">Device</th>
              <th scope="col">Address</th>
              <th scope="col" class="num">Down</th>
              <th scope="col" class="num">Up</th>
              <th scope="col">Today</th>
              <th scope="col">Last seen</th>
              <th scope="col"><span class="sr">Actions</span></th>
            </tr>
          </thead>
          <tbody>
            {#each clients as client (client.mac)}
              <tr>
                <td>
                  {#if editing === client.mac}
                    <form
                      class="edit"
                      onsubmit={(e) => {
                        e.preventDefault();
                        saveLabel(client.mac);
                      }}
                    >
                      <!-- svelte-ignore a11y_autofocus -->
                      <input
                        bind:value={draft}
                        maxlength="64"
                        autofocus
                        aria-label="Device label"
                        placeholder={client.hostname || client.mac}
                      />
                      <Button size="small" type="submit" variant="primary">
                        {#snippet children()}Save{/snippet}
                      </Button>
                      <Button size="small" variant="ghost" onclick={() => (editing = null)}>
                        {#snippet children()}Cancel{/snippet}
                      </Button>
                    </form>
                  {:else}
                    <div class="name">
                      <Status
                        status={client.online ? 'good' : 'muted'}
                        label={client.online ? 'online' : 'offline'}
                      />
                      <span class="label">{client.label || client.hostname || 'unknown'}</span>
                    </div>
                  {/if}
                </td>
                <td class="mono">
                  <span class="ip tnum">{client.ip || '—'}</span>
                  <span class="mac">{client.mac}</span>
                </td>
                <td class="num tnum">{bitrateShort(client.rx_bps)}</td>
                <td class="num tnum">{bitrateShort(client.tx_bps)}</td>
                <td class="usage">
                  <!-- One series, one colour. A ramp keyed to size would
                       double-encode the bar length as hue. -->
                  <span class="bar" aria-hidden="true">
                    <span
                      style:width={`${(((client.today_rx ?? 0) + (client.today_tx ?? 0)) / busiest) * 100}%`}
                    ></span>
                  </span>
                  <span class="tnum">{bytes((client.today_rx ?? 0) + (client.today_tx ?? 0))}</span>
                </td>
                <td class="muted">{client.online ? 'now' : since(client.last_seen_at)}</td>
                <td class="actions">
                  {#if editing !== client.mac}
                    <Button size="small" variant="ghost" onclick={() => startEdit(client)}>
                      {#snippet children()}Rename{/snippet}
                    </Button>
                  {/if}
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    {/if}
  {/snippet}
</Card>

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
    margin-top: 2px;
  }

  .scroll {
    overflow-x: auto;
  }

  table {
    width: 100%;
    border-collapse: collapse;
    font-size: 12px;
    min-width: 720px;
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
    white-space: nowrap;
  }

  td {
    padding: 8px 14px;
    border-bottom: 1px solid var(--line);
    vertical-align: middle;
  }

  tbody tr:last-child td {
    border-bottom: 0;
  }

  tbody tr:hover {
    background: var(--surface-2);
  }

  .num {
    text-align: right;
    white-space: nowrap;
  }

  .name {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .label {
    font-weight: 500;
  }

  .mono {
    font-family: var(--mono);
    font-size: 11px;
    line-height: 1.35;
  }

  .ip {
    display: block;
  }

  .mac {
    display: block;
    color: var(--ink-3);
    font-size: 10px;
  }

  .usage {
    min-width: 150px;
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

  .muted {
    color: var(--ink-3);
    white-space: nowrap;
  }

  .actions {
    text-align: right;
  }

  .edit {
    display: flex;
    gap: 5px;
    align-items: center;
  }

  .edit input {
    background: var(--surface-2);
    border: 1px solid var(--line-strong);
    border-radius: var(--radius-sm);
    padding: 4px 7px;
    font-size: 12px;
    width: 150px;
  }

  .empty {
    color: var(--ink-3);
    padding: 20px 14px;
  }

  .sr {
    position: absolute;
    width: 1px;
    height: 1px;
    overflow: hidden;
    clip-path: inset(50%);
  }
</style>
