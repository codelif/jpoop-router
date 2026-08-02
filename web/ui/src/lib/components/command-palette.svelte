<script>
  import * as Command from '$lib/components/ui/command/index.js';
  import { toggleMode } from 'mode-watcher';
  import { api } from '$lib/api.js';

  let { onNavigate, act, onSignOut, requestedMode = 'xray' } = $props();

  let open = $state(false);

  function run(fn) {
    open = false;
    fn();
  }

  const views = [
    ['overview', 'Overview'],
    ['clients', 'Clients'],
    ['uplink', 'Uplink'],
    ['credentials', 'Credentials'],
    ['usage', 'Usage'],
    ['events', 'Events'],
    ['control', 'Control'],
    ['maintenance', 'Maintenance'],
    ['account', 'Account'],
  ];

  function onkeydown(event) {
    if (event.key === 'k' && (event.metaKey || event.ctrlKey)) {
      event.preventDefault();
      open = !open;
    }
  }
</script>

<svelte:window {onkeydown} />

<Command.Dialog bind:open title="Command palette" description="Jump to a view or run an action">
  <Command.Input placeholder="Go to a view, or run something…" />
  <Command.List>
    <Command.Empty>Nothing matches.</Command.Empty>

    <Command.Group heading="Go to">
      {#each views as [id, label] (id)}
        <Command.Item onSelect={() => run(() => onNavigate(id))}>{label}</Command.Item>
      {/each}
    </Command.Group>

    <Command.Separator />

    <Command.Group heading="Run">
      <Command.Item onSelect={() => run(() => act(() => api.runHealth(), 'Health check queued'))}>
        Run health check
      </Command.Item>
      <Command.Item
        onSelect={() => run(() => act(() => api.captiveLogin(), 'Captive login queued'))}
      >
        Re-authenticate the portal
      </Command.Item>
      {#if requestedMode !== 'native'}
        <Command.Item
          onSelect={() => run(() => act(() => api.restartTunnel(), 'Tunnel restarted'))}
        >
          Restart the tunnel
        </Command.Item>
      {/if}
    </Command.Group>

    <Command.Separator />

    <Command.Group heading="Console">
      <Command.Item onSelect={() => run(toggleMode)}>Switch theme</Command.Item>
      <Command.Item onSelect={() => run(onSignOut)}>Sign out</Command.Item>
    </Command.Group>
  </Command.List>
</Command.Dialog>
