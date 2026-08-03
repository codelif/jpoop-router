<script>
  import { ModeWatcher } from 'mode-watcher';
  import { toast } from 'svelte-sonner';

  import { api, subscribe, setCsrf, ApiError } from '$lib/api.js';
  import * as Sheet from '$lib/components/ui/sheet/index.js';
  import { Toaster } from '$lib/components/ui/sonner/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import Rail from '$lib/components/rail.svelte';
  import ThemeToggle from '$lib/components/theme-toggle.svelte';
  import CommandPalette from '$lib/components/command-palette.svelte';
  import Status from '$lib/components/status.svelte';
  import MenuIcon from '@lucide/svelte/icons/menu';

  import Login from './views/Login.svelte';
  import Overview from './views/Overview.svelte';
  import Clients from './views/Clients.svelte';
  import Uplink from './views/Uplink.svelte';
  import Credentials from './views/Credentials.svelte';
  import Usage from './views/Usage.svelte';
  import Events from './views/Events.svelte';
  import Control from './views/Control.svelte';
  import Maintenance from './views/Maintenance.svelte';
  import Account from './views/Account.svelte';

  // Ordered the way an operator reads the router: what it is doing, who is on
  // it, what it connects through, then the things you only open on purpose.
  const SECTIONS = [
    { id: 'overview', label: 'Overview' },
    { id: 'clients', label: 'Clients' },
    { id: 'uplink', label: 'Uplink' },
    { id: 'credentials', label: 'Credentials' },
    { id: 'usage', label: 'Usage' },
    { id: 'events', label: 'Events' },
    { id: 'control', label: 'Control' },
    { id: 'maintenance', label: 'Maintenance' },
    { id: 'account', label: 'Account' },
  ];
  const TITLES = Object.fromEntries(SECTIONS.map((s) => [s.id, s.label]));

  let authenticated = $state(false);
  let ready = $state(false);
  let snapshot = $state(null);
  let connection = $state('connecting');
  let view = $state(readHash());
  let navOpen = $state(false);
  let unsubscribe = null;

  function readHash() {
    const hash = location.hash.replace('#', '');
    return SECTIONS.some((s) => s.id === hash) ? hash : 'overview';
  }

  // pushState with a popstate listener: the previous version replaced state and
  // listened for nothing, so browser back and forward did nothing at all.
  function navigate(next) {
    navOpen = false;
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

<!-- Dark is the instrument's resting state, so it is the default and daylight
     is the override. disableTransitions stays off: suppressing them means
     injecting a <style> element, which `style-src 'self'` blocks. -->
<ModeWatcher
  defaultMode="dark"
  disableTransitions={false}
  lightClassNames={['light']}
  darkClassNames={[]}
/>
<Toaster closeButton position="bottom-right" />

{#if !ready}
  <div class="grid min-h-svh place-items-center" role="status">
    <span class="silk">connecting</span>
  </div>
{:else if !authenticated}
  <Login onSignedIn={onSignedIn} />
{:else}
  <CommandPalette
    onNavigate={navigate}
    {act}
    onSignOut={signOut}
    sections={SECTIONS}
    requestedMode={snapshot?.health?.requested_mode ?? 'xray'}
  />

  <div class="flex min-h-svh">
    <Rail
      {view}
      onNavigate={navigate}
      router={snapshot?.router ?? {}}
      {connection}
      sections={SECTIONS}
    />

    <div class="flex min-w-0 flex-1 flex-col">
      <header
        class="bg-background/90 sticky top-0 z-10 flex h-14 flex-none items-center gap-3 border-b px-4 backdrop-blur sm:px-6"
      >
        <Button
          variant="ghost"
          size="icon"
          class="-ml-1 md:hidden"
          aria-label="Sections"
          onclick={() => (navOpen = true)}
        >
          <MenuIcon class="size-4" />
        </Button>

        <h1 class="silk text-ink">{TITLES[view]}</h1>

        <div class="ml-auto flex items-center gap-3">
          <span class="md:hidden">
            <Status status={connection === 'live' ? 'good' : 'warning'} />
          </span>
          <kbd
            class="readout text-ink-faint border-etch hidden h-5 items-center rounded-[2px] border px-1.5 text-[10px] select-none sm:flex"
          >
            ⌘K
          </kbd>
          <ThemeToggle />
        </div>
      </header>

      <main class="min-w-0 flex-1 px-4 py-5 pb-16 sm:px-6">
        {#if !snapshot}
          <p class="silk">waiting for the router</p>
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
      </main>
    </div>
  </div>

  <Sheet.Root bind:open={navOpen}>
    <Sheet.Content side="left" class="w-[240px]! max-w-[calc(100vw-2rem)]! p-0">
      <Sheet.Header class="sr-only">
        <Sheet.Title>Sections</Sheet.Title>
      </Sheet.Header>
      <Rail
        {view}
        onNavigate={navigate}
        router={snapshot?.router ?? {}}
        {connection}
        sections={SECTIONS}
        class="flex h-full min-h-0 w-full border-r-0"
      />
    </Sheet.Content>
  </Sheet.Root>
{/if}
