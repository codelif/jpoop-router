<script>
  import * as Command from '$lib/components/ui/command/index.js';
  import { toggleMode } from 'mode-watcher';
  import { api } from '$lib/api.js';

  // `open` is bindable so the header can offer a visible trigger. ⌘K is the
  // only way in on a desktop and no way in at all on a phone, which made every
  // action in here unreachable from the device the operator actually has on
  // them when something breaks.
  let {
    onNavigate,
    act,
    onSignOut,
    sections = [],
    requestedMode = 'xray',
    open = $bindable(false),
  } = $props();

  function run(fn) {
    open = false;
    fn();
  }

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
      {#each sections as section (section.id)}
        <Command.Item onSelect={() => run(() => onNavigate(section.id))}>
          {section.label}
        </Command.Item>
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
