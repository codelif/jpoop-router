<script>
  import { ModeWatcher } from 'mode-watcher';
  import { toast } from 'svelte-sonner';

  import { api, subscribe, setCsrf, ApiError } from '$lib/api.js';
  import * as Sidebar from '$lib/components/ui/sidebar/index.js';
  import { Toaster } from '$lib/components/ui/sonner/index.js';
  import { Separator } from '$lib/components/ui/separator/index.js';
  import { Skeleton } from '$lib/components/ui/skeleton/index.js';
  import AppSidebar from '$lib/components/app-sidebar.svelte';
  import ThemeToggle from '$lib/components/theme-toggle.svelte';
  import CommandPalette from '$lib/components/command-palette.svelte';

  import Login from './views/Login.svelte';
  import Overview from './views/Overview.svelte';
  import Clients from './views/Clients.svelte';
  import Uplink from './views/Uplink.svelte';
  import Credentials from './views/Credentials.svelte';
  import Usage from './views/Usage.svelte';
  import Events from './views/Events.svelte';
  import Control from './views/Control.svelte';
  import Account from './views/Account.svelte';
  import Maintenance from './views/Maintenance.svelte';

  const VIEWS = {
    overview: 'Overview',
    clients: 'Clients',
    uplink: 'Uplink',
    credentials: 'Credentials',
    usage: 'Usage',
    events: 'Events',
    control: 'Control',
    maintenance: 'Maintenance',
    account: 'Account',
  };

  let authenticated = $state(false);
  let ready = $state(false);
  let snapshot = $state(null);
  let connection = $state('connecting');
  let view = $state(readHash());
  let unsubscribe = null;

  function readHash() {
    const hash = location.hash.replace('#', '');
    return hash in VIEWS ? hash : 'overview';
  }

  // pushState, not replaceState, and a popstate listener: the previous version
  // did neither, so browser back and forward did nothing at all.
  function navigate(next) {
    if (next === view) return;
    view = next;
    history.pushState(null, '', `#${next}`);
  }

  /**
   * Probes the session by fetching a snapshot. If the cookie is still valid the
   * dashboard paints immediately; otherwise the sign-in screen appears without
   * a flash of empty chrome.
   */
  async function restore() {
    try {
      snapshot = await api.snapshot();
      authenticated = true;
      startStream();
    } catch (error) {
      // A daemon that is down is not the same as being signed out; say so
      // rather than showing a login form that will not help.
      if (error instanceof ApiError && !error.unauthenticated) {
        toast.error(error.message);
      }
      authenticated = false;
    } finally {
      ready = true;
    }
  }

  function startStream() {
    unsubscribe?.();
    unsubscribe = subscribe({
      onSnapshot: (next) => (snapshot = next),
      onStatus: (status) => (connection = status),
    });
  }

  async function onSignedIn() {
    authenticated = true;
    try {
      snapshot = await api.snapshot();
    } catch {
      // The stream will fill this in shortly.
    }
    startStream();
  }

  async function signOut() {
    try {
      await api.logout();
    } finally {
      unsubscribe?.();
      unsubscribe = null;
      authenticated = false;
      snapshot = null;
      setCsrf(null);
    }
  }

  /** Wraps an action so failures surface as a toast rather than silently. */
  async function act(fn, successText) {
    try {
      const result = await fn();
      if (successText) toast.success(successText);
      return result;
    } catch (error) {
      if (error instanceof ApiError && error.unauthenticated) {
        authenticated = false;
        snapshot = null;
        return null;
      }
      toast.error(error.message ?? 'Something went wrong');
      return null;
    }
  }

  $effect(() => {
    restore();
    return () => unsubscribe?.();
  });
</script>

<svelte:window onpopstate={() => (view = readHash())} />

<!-- disableTransitions injects a <style> element to suppress transitions
     across a theme switch, which `style-src 'self'` blocks — so it never
     worked here, and only produced a CSP violation on every toggle. Our own
     sheet animates almost nothing, and prefers-reduced-motion already covers
     what it does. -->
<ModeWatcher disableTransitions={false} />
<Toaster richColors closeButton position="bottom-right" />

{#if !ready}
  <div class="grid min-h-svh place-items-center" role="status">
    <Skeleton class="h-4 w-40" />
  </div>
{:else if !authenticated}
  <Login onSignedIn={onSignedIn} />
{:else}
  <CommandPalette
    onNavigate={navigate}
    {act}
    onSignOut={signOut}
    requestedMode={snapshot?.health?.requested_mode ?? 'xray'}
  />

  <Sidebar.Provider>
    <AppSidebar
      {view}
      onNavigate={navigate}
      router={snapshot?.router ?? {}}
      {connection}
    />

    <!-- min-w-0: as a flex item this is otherwise sized by its widest child, so
         a wide table pushes the whole page instead of scrolling in its own
         container. -->
    <Sidebar.Inset class="min-w-0">
      <header
        class="bg-background/95 supports-[backdrop-filter]:bg-background/60 sticky top-0 z-10 flex h-14 shrink-0 items-center gap-2 border-b px-4 backdrop-blur"
      >
        <Sidebar.Trigger class="-ml-1" />
        <Separator orientation="vertical" class="mr-2 h-4" />
        <span class="text-sm font-medium">{VIEWS[view]}</span>
        <div class="ml-auto flex items-center gap-1">
          <kbd
            class="bg-muted text-muted-foreground pointer-events-none hidden h-5 items-center gap-1 rounded border px-1.5 font-mono text-[10px] font-medium select-none sm:flex"
          >
            ⌘K
          </kbd>
          <ThemeToggle />
        </div>
      </header>

      <!-- A div, not a main: Sidebar.Inset already renders the page's main. -->
      <div class="min-w-0 flex-1 p-4 pb-16 md:p-6">
        {#if !snapshot}
          <div class="space-y-4" role="status" aria-label="Waiting for the router">
            <Skeleton class="h-8 w-48" />
            <div class="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
              {#each Array(8) as _, i (i)}
                <Skeleton class="h-32" />
              {/each}
            </div>
            <Skeleton class="h-64" />
          </div>
        {:else if view === 'overview'}
          <Overview {snapshot} {act} onNavigate={navigate} />
        {:else if view === 'clients'}
          <Clients {snapshot} {act} />
        {:else if view === 'uplink'}
          <Uplink {snapshot} {act} />
        {:else if view === 'credentials'}
          <Credentials {snapshot} {act} />
        {:else if view === 'usage'}
          <Usage {snapshot} {act} />
        {:else if view === 'events'}
          <Events {snapshot} {act} />
        {:else if view === 'control'}
          <Control {snapshot} {act} />
        {:else if view === 'maintenance'}
          <Maintenance {act} />
        {:else if view === 'account'}
          <Account {snapshot} {act} onSignOut={signOut} />
        {/if}
      </div>
    </Sidebar.Inset>
  </Sidebar.Provider>
{/if}
