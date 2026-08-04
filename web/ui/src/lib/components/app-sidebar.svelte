<script>
  import * as Sidebar from '$lib/components/ui/sidebar/index.js';
  import Status from '$lib/components/status.svelte';
  import ActivityIcon from '@lucide/svelte/icons/activity';
  import UsersIcon from '@lucide/svelte/icons/users';
  import WifiIcon from '@lucide/svelte/icons/wifi';
  import KeyRoundIcon from '@lucide/svelte/icons/key-round';
  import ChartColumnIcon from '@lucide/svelte/icons/chart-column';
  import ScrollTextIcon from '@lucide/svelte/icons/scroll-text';
  import SlidersHorizontalIcon from '@lucide/svelte/icons/sliders-horizontal';
  import ShieldIcon from '@lucide/svelte/icons/shield';
  import WrenchIcon from '@lucide/svelte/icons/wrench';
  import RouterIcon from '@lucide/svelte/icons/router';

  let { view, onNavigate, router = {}, connection = 'live' } = $props();

  const items = [
    { id: 'overview', label: 'Overview', icon: ActivityIcon },
    { id: 'clients', label: 'Clients', icon: UsersIcon },
    { id: 'uplink', label: 'Uplink', icon: WifiIcon },
    { id: 'credentials', label: 'Credentials', icon: KeyRoundIcon },
    { id: 'usage', label: 'Usage', icon: ChartColumnIcon },
    { id: 'events', label: 'Events', icon: ScrollTextIcon },
    { id: 'control', label: 'Control', icon: SlidersHorizontalIcon },
    { id: 'maintenance', label: 'Maintenance', icon: WrenchIcon },
    { id: 'account', label: 'Account', icon: ShieldIcon },
  ];
</script>

<Sidebar.Root collapsible="icon">
  <Sidebar.Header>
    <Sidebar.Menu>
      <Sidebar.MenuItem>
        <Sidebar.MenuButton size="lg">
          {#snippet child({ props })}
            <div {...props}>
              <div
                class="bg-sidebar-primary text-sidebar-primary-foreground flex aspect-square size-8 items-center justify-center rounded-lg"
              >
                <RouterIcon class="size-4" />
              </div>
              <div class="grid flex-1 text-left leading-tight">
                <span class="truncate font-medium">{router.hostname || 'router'}</span>
                <span class="text-muted-foreground truncate text-xs">
                  {router.site || 'jpoop-router'}
                </span>
              </div>
            </div>
          {/snippet}
        </Sidebar.MenuButton>
      </Sidebar.MenuItem>
    </Sidebar.Menu>
  </Sidebar.Header>

  <Sidebar.Content>
    <Sidebar.Group>
      <Sidebar.GroupContent>
        <Sidebar.Menu>
          {#each items as item (item.id)}
            <Sidebar.MenuItem>
              <Sidebar.MenuButton isActive={view === item.id} tooltipContent={item.label}>
                {#snippet child({ props })}
                  <button
                    {...props}
                    type="button"
                    aria-current={view === item.id ? 'page' : undefined}
                    onclick={() => onNavigate(item.id)}
                  >
                    <item.icon />
                    <span>{item.label}</span>
                  </button>
                {/snippet}
              </Sidebar.MenuButton>
            </Sidebar.MenuItem>
          {/each}
        </Sidebar.Menu>
      </Sidebar.GroupContent>
    </Sidebar.Group>
  </Sidebar.Content>

  <Sidebar.Footer>
    <div class="group-data-[collapsible=icon]:hidden">
      <Status
        status={connection === 'live' ? 'good' : 'warning'}
        label={connection === 'live' ? 'Live' : 'Reconnecting'}
        title={connection === 'live'
          ? 'Receiving updates from the router'
          : 'The update stream dropped; values may be stale'}
        class="text-xs"
      />
      <p class="text-muted-foreground mt-1 truncate font-mono text-[10px]">
        {router.version || ''}
      </p>
    </div>
  </Sidebar.Footer>
  <Sidebar.Rail />
</Sidebar.Root>
