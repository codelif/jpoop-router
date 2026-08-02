<script>
  import Card from '../components/Card.svelte';
  import Status from '../components/Status.svelte';
  import Button from '../components/Button.svelte';
  import { api } from '../lib/api.js';
  import { bytes, dateTime, duration, percent, temperature } from '../lib/format.js';

  let { snapshot, act, onSignOut } = $props();

  let current = $state('');
  let next = $state('');
  let confirm = $state('');
  let changing = $state(false);
  let confirmNative = $state(false);

  const health = $derived(snapshot.health ?? {});
  const system = $derived(snapshot.system ?? {});
  const services = $derived(snapshot.services ?? {});
  const requested = $derived(health.requested_mode ?? 'xray');

  async function setMode(mode) {
    await act(() => api.setEgressMode(mode), `Egress mode set to ${mode}`);
    confirmNative = false;
  }

  async function changePassword(event) {
    event.preventDefault();
    changing = true;
    const result = await act(
      () => api.changePassword(current, next, confirm),
      'Password changed — signing out',
    );
    changing = false;
    if (result) {
      current = next = confirm = '';
      // Every session was revoked, including this one.
      setTimeout(() => location.reload(), 900);
    }
  }
</script>

<header class="page-head">
  <h1>Control</h1>
</header>

<div class="grid">
  <Card title="Egress mode" hint="Applies to every downstream device">
    {#snippet children()}
      <div class="modes">
        <button
          type="button"
          class="mode"
          class:selected={requested === 'xray'}
          aria-pressed={requested === 'xray'}
          onclick={() => setMode('xray')}
        >
          <span class="mode-name">Tunnelled</span>
          <span class="mode-desc">
            Client traffic and DNS go through the tunnel. If it stops carrying
            traffic, clients automatically fall back to direct routing rather
            than losing connectivity.
          </span>
        </button>

        <button
          type="button"
          class="mode"
          class:selected={requested === 'native'}
          aria-pressed={requested === 'native'}
          onclick={() => (requested === 'native' ? null : (confirmNative = true))}
        >
          <span class="mode-name">Direct</span>
          <span class="mode-desc">
            Stop the tunnel and remove interception. DHCP, DNS, NAT and captive
            login keep working; traffic is visible to the upstream network.
          </span>
        </button>
      </div>

      {#if confirmNative}
        <div class="confirm">
          <span>
            Switch to direct routing? Client traffic will be visible to the
            upstream network.
          </span>
          <Button size="small" variant="danger" onclick={() => setMode('native')}>
            {#snippet children()}Switch{/snippet}
          </Button>
          <Button size="small" variant="ghost" onclick={() => (confirmNative = false)}>
            {#snippet children()}Cancel{/snippet}
          </Button>
        </div>
      {/if}

      <div class="effective">
        <Status
          status={health.effective_mode === 'tunnelled' ? 'good' : 'warning'}
          label={`Currently ${health.effective_mode === 'tunnelled' ? 'tunnelled' : 'direct'}`}
        />
        {#if health.tunnel_egress}
          <span class="via">egress {health.tunnel_egress}</span>
        {/if}
        {#if health.tunnel_latency_us}
          <span class="via tnum">{(health.tunnel_latency_us / 1000).toFixed(0)} ms</span>
        {/if}
      </div>
    {/snippet}
  </Card>

  <Card title="Maintenance">
    {#snippet children()}
      <div class="buttons">
        <Button onclick={() => act(() => api.runHealth(), 'Health check queued')}>
          {#snippet children()}Run health check{/snippet}
        </Button>
        <Button onclick={() => act(() => api.captiveLogin(), 'Captive login queued')}>
          {#snippet children()}Re-authenticate portal{/snippet}
        </Button>
        <Button
          disabled={requested === 'native'}
          title={requested === 'native' ? 'The tunnel is stopped in direct mode' : ''}
          onclick={() => act(() => api.restartTunnel(), 'Tunnel restarted')}
        >
          {#snippet children()}Restart tunnel{/snippet}
        </Button>
      </div>
      <p class="note">
        Restarting the tunnel removes interception first, so clients keep working
        throughout.
      </p>
    {/snippet}
  </Card>

  <Card title="Services">
    {#snippet children()}
      <dl>
        {#each Object.entries(services) as [name, unit] (name)}
          <div>
            <dt>{name.replace(/\.service$/, '')}</dt>
            <dd>
              <Status
                status={unit.failed ? 'critical' : unit.active ? 'good' : 'warning'}
                label={unit.failed ? 'failed' : unit.active ? 'active' : unit.state || 'stopped'}
              />
            </dd>
          </div>
        {:else}
          <p class="empty">Service state is unavailable.</p>
        {/each}
      </dl>
    {/snippet}
  </Card>

  <Card title="System">
    {#snippet children()}
      <dl>
        <div><dt>Model</dt><dd>{system.model || '—'}</dd></div>
        <div><dt>Kernel</dt><dd class="mono">{system.kernel_version || '—'}</dd></div>
        <div><dt>Uptime</dt><dd class="tnum">{duration(system.uptime)}</dd></div>
        <div><dt>Temperature</dt><dd class="tnum">{temperature(system.temperature_mc)}</dd></div>
        <div>
          <dt>Load</dt>
          <dd class="tnum">{(system.load ?? []).map((n) => n.toFixed(2)).join('  ')}</dd>
        </div>
        <div>
          <dt>Memory</dt>
          <dd class="tnum">
            {bytes(system.memory_used)} / {bytes(system.memory_total)}
            <span class="pct">({percent(system.memory_used, system.memory_total).toFixed(0)}%)</span>
          </dd>
        </div>
        <div>
          <dt>Disk</dt>
          <dd class="tnum">
            {bytes(system.disk_used)} / {bytes(system.disk_total)}
            <span class="pct">({percent(system.disk_used, system.disk_total).toFixed(0)}%)</span>
          </dd>
        </div>
        <div><dt>Version</dt><dd class="mono">{snapshot.router?.version || '—'}</dd></div>
      </dl>
    {/snippet}
  </Card>

  <Card title="Administrator password">
    {#snippet children()}
      <form class="password" onsubmit={changePassword}>
        <label>
          <span>Current password</span>
          <input type="password" bind:value={current} required autocomplete="current-password" />
        </label>
        <label>
          <span>New password</span>
          <input
            type="password"
            bind:value={next}
            required
            minlength="12"
            autocomplete="new-password"
          />
        </label>
        <label>
          <span>Confirm new password</span>
          <input
            type="password"
            bind:value={confirm}
            required
            minlength="12"
            autocomplete="new-password"
          />
        </label>
        <Button type="submit" variant="primary" busy={changing}>
          {#snippet children()}Change password{/snippet}
        </Button>
      </form>
      <p class="note">
        At least 12 characters; nothing else is required, because composition
        rules block good passphrases more often than they block bad passwords.
        Changing it signs out every session, including this one.
      </p>
    {/snippet}
  </Card>

  <Card title="Session">
    {#snippet children()}
      <div class="buttons">
        <Button onclick={onSignOut}>
          {#snippet children()}Sign out{/snippet}
        </Button>
        <Button
          variant="danger"
          onclick={async () => {
            await act(() => api.revokeAllSessions(), 'All sessions signed out');
            setTimeout(() => location.reload(), 700);
          }}
        >
          {#snippet children()}Sign out everywhere{/snippet}
        </Button>
      </div>
      <p class="note">
        {#if snapshot.router?.remote_mode && snapshot.router.remote_mode !== 'none'}
          This console is reachable from outside the network
          {#if snapshot.router.remote_host}at <code>{snapshot.router.remote_host}</code>{/if}.
          Signing out everywhere invalidates any session an attacker may hold.
        {:else}
          This console is reachable on the local network only.
        {/if}
      </p>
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

  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(320px, 1fr));
    gap: 12px;
    align-items: start;
  }

  .modes {
    display: grid;
    gap: 8px;
  }

  .mode {
    display: grid;
    gap: 3px;
    text-align: left;
    padding: 10px 12px;
    background: var(--surface-2);
    border: 1px solid var(--line-strong);
    border-radius: var(--radius-sm);
    cursor: pointer;
  }

  .mode:hover {
    background: var(--surface-3);
  }

  .mode.selected {
    border-color: var(--accent);
    background: color-mix(in oklab, var(--accent) 9%, var(--surface-2));
  }

  .mode-name {
    font-size: 12.5px;
    font-weight: 600;
  }

  .mode-desc {
    color: var(--ink-3);
    font-size: 11.5px;
    line-height: 1.45;
  }

  .confirm {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    margin-top: 10px;
    padding: 9px 11px;
    border-radius: var(--radius-sm);
    border: 1px solid color-mix(in oklab, var(--critical) 40%, var(--line));
    background: color-mix(in oklab, var(--critical) 7%, transparent);
    font-size: 11.5px;
  }

  .confirm span {
    flex: 1;
    min-width: 200px;
  }

  .effective {
    display: flex;
    align-items: center;
    gap: 10px;
    margin-top: 11px;
    padding-top: 10px;
    border-top: 1px solid var(--line);
    flex-wrap: wrap;
  }

  .via {
    color: var(--ink-3);
    font-size: 11px;
    font-family: var(--mono);
  }

  .buttons {
    display: flex;
    gap: 7px;
    flex-wrap: wrap;
  }

  .note {
    color: var(--ink-3);
    font-size: 11.5px;
    margin-top: 10px;
    line-height: 1.5;
    max-width: 60ch;
  }

  .note code {
    font-family: var(--mono);
    font-size: 11px;
  }

  dl {
    margin: 0;
    display: grid;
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
  }

  .pct {
    color: var(--ink-3);
    font-size: 11px;
  }

  .mono {
    font-family: var(--mono);
    font-size: 11.5px;
  }

  .password {
    display: grid;
    gap: 10px;
    max-width: 300px;
  }

  .password label {
    display: grid;
    gap: 4px;
  }

  .password span {
    color: var(--ink-2);
    font-size: 11px;
  }

  input {
    background: var(--surface-2);
    border: 1px solid var(--line-strong);
    border-radius: var(--radius-sm);
    padding: 6px 9px;
    font-size: 12.5px;
    width: 100%;
  }

  .empty {
    color: var(--ink-3);
    font-size: 12px;
  }
</style>
