<script>
  import * as Card from '$lib/components/ui/card/index.js';
  import * as AlertDialog from '$lib/components/ui/alert-dialog/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import Status from '$lib/components/status.svelte';
  import PageHeader from '$lib/components/page-header.svelte';
  import EmptyState from '$lib/components/empty-state.svelte';
  import DescriptionList from '$lib/components/description-list.svelte';
  import { cn } from '$lib/utils.js';
  import { api } from '$lib/api.js';
  import { bytes, duration, percent, temperature } from '$lib/format.js';

  let { snapshot, act } = $props();

  let confirmNative = $state(false);

  const health = $derived(snapshot.health ?? {});
  const system = $derived(snapshot.system ?? {});
  const services = $derived(snapshot.services ?? {});
  const requested = $derived(health.requested_mode ?? 'xray');

  const MODES = [
    {
      id: 'xray',
      name: 'Tunnelled',
      description:
        'Client traffic and DNS go through the tunnel. If it stops carrying traffic, clients automatically fall back to direct routing rather than losing connectivity.',
    },
    {
      id: 'native',
      name: 'Direct',
      description:
        'Stop the tunnel and remove interception. DHCP, DNS, NAT and captive login keep working; traffic is visible to the upstream network.',
    },
  ];

  async function setMode(mode) {
    await act(() => api.setEgressMode(mode), `Egress mode set to ${mode}`);
    confirmNative = false;
  }
</script>

<PageHeader title="Control" />

<div class="grid gap-4 lg:grid-cols-2">
  <Card.Root class="lg:col-span-2">
    <Card.Header>
      <Card.Title>Egress mode</Card.Title>
      <Card.Description>Applies to every downstream device</Card.Description>
    </Card.Header>
    <Card.Content class="space-y-4">
      <div class="grid gap-3 sm:grid-cols-2">
        {#each MODES as mode (mode.id)}
          <button
            type="button"
            class={cn(
              'rounded-lg border p-4 text-left transition-colors',
              'hover:bg-accent focus-visible:ring-ring focus-visible:ring-2 focus-visible:outline-none',
              requested === mode.id && 'border-primary bg-accent',
            )}
            aria-pressed={requested === mode.id}
            onclick={() =>
              mode.id === 'native'
                ? requested !== 'native' && (confirmNative = true)
                : setMode(mode.id)}
          >
            <span class="block font-medium">{mode.name}</span>
            <span class="text-muted-foreground mt-1 block text-sm">{mode.description}</span>
          </button>
        {/each}
      </div>

      <div class="flex flex-wrap items-center gap-3 border-t pt-4 text-sm">
        <Status
          status={health.effective_mode === 'tunnelled' ? 'good' : 'warning'}
          label={`Currently ${health.effective_mode === 'tunnelled' ? 'tunnelled' : 'direct'}`}
        />
        {#if health.tunnel_egress}
          <span class="text-muted-foreground">egress {health.tunnel_egress}</span>
        {/if}
        {#if health.tunnel_latency_us}
          <span class="text-muted-foreground tnum">
            {(health.tunnel_latency_us / 1000).toFixed(0)} ms
          </span>
        {/if}
      </div>
    </Card.Content>
  </Card.Root>

  <Card.Root>
    <Card.Header>
      <Card.Title>Maintenance</Card.Title>
    </Card.Header>
    <Card.Content class="space-y-3">
      <div class="flex flex-wrap gap-2">
        <Button
          variant="outline"
          size="sm"
          onclick={() => act(() => api.runHealth(), 'Health check queued')}
        >
          Run health check
        </Button>
        <Button
          variant="outline"
          size="sm"
          onclick={() => act(() => api.captiveLogin(), 'Captive login queued')}
        >
          Re-authenticate portal
        </Button>
        <Button
          variant="outline"
          size="sm"
          disabled={requested === 'native'}
          title={requested === 'native' ? 'The tunnel is stopped in direct mode' : ''}
          onclick={() => act(() => api.restartTunnel(), 'Tunnel restarted')}
        >
          Restart tunnel
        </Button>
      </div>
      <p class="text-muted-foreground text-sm">
        Restarting the tunnel removes interception first, so clients keep working throughout.
      </p>
    </Card.Content>
  </Card.Root>

  <Card.Root>
    <Card.Header>
      <Card.Title>Services</Card.Title>
    </Card.Header>
    <Card.Content>
      {#if Object.keys(services).length === 0}
        <EmptyState>Service state is unavailable.</EmptyState>
      {:else}
        <dl class="divide-y">
          {#each Object.entries(services) as [name, unit] (name)}
            <div class="flex items-center justify-between gap-4 py-2">
              <dt class="text-sm">{name.replace(/\.service$/, '')}</dt>
              <dd>
                <Status
                  status={unit.failed ? 'critical' : unit.active ? 'good' : 'warning'}
                  label={unit.failed ? 'failed' : unit.active ? 'active' : unit.state || 'stopped'}
                  class="text-sm"
                />
              </dd>
            </div>
          {/each}
        </dl>
      {/if}
    </Card.Content>
  </Card.Root>

  <Card.Root class="lg:col-span-2">
    <Card.Header>
      <Card.Title>System</Card.Title>
    </Card.Header>
    <Card.Content>
      <DescriptionList
        rows={[
          ['Model', system.model || '—'],
          ['Kernel', system.kernel_version || '—', 'mono'],
          ['Uptime', duration(system.uptime), 'tnum'],
          ['Temperature', temperature(system.temperature_mc), 'tnum'],
          ['Load', (system.load ?? []).map((n) => n.toFixed(2)).join('  '), 'tnum'],
          [
            'Memory',
            `${bytes(system.memory_used)} / ${bytes(system.memory_total)} (${percent(
              system.memory_used,
              system.memory_total,
            ).toFixed(0)}%)`,
            'tnum',
          ],
          [
            'Disk',
            `${bytes(system.disk_used)} / ${bytes(system.disk_total)} (${percent(
              system.disk_used,
              system.disk_total,
            ).toFixed(0)}%)`,
            'tnum',
          ],
          ['Version', snapshot.router?.version || '—', 'mono'],
        ]}
      />
    </Card.Content>
  </Card.Root>
</div>

<AlertDialog.Root bind:open={confirmNative}>
  <AlertDialog.Content>
    <AlertDialog.Header>
      <AlertDialog.Title>Switch to direct routing?</AlertDialog.Title>
      <AlertDialog.Description>
        Client traffic will be visible to the upstream network. DHCP, DNS, NAT and captive login
        keep working.
      </AlertDialog.Description>
    </AlertDialog.Header>
    <AlertDialog.Footer>
      <AlertDialog.Cancel>Cancel</AlertDialog.Cancel>
      <!-- Outlined rather than filled: this is one press from making every
           client's traffic visible upstream, and a filled button invites the
           reflexive press. It carries the exposure hue because that is the
           state it produces — the button previews what the panel becomes. -->
      <AlertDialog.Action
        variant="outline"
        class="border-exposed/50 text-exposed hover:bg-exposed/10 hover:text-exposed"
        onclick={() => setMode('native')}
      >
        Switch to direct
      </AlertDialog.Action>
    </AlertDialog.Footer>
  </AlertDialog.Content>
</AlertDialog.Root>
