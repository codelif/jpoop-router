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
  import SiteFooter from '$lib/components/site-footer.svelte';
  import MenuIcon from '@lucide/svelte/icons/menu';
  import SearchIcon from '@lucide/svelte/icons/search';

  import Login from './views/Login.svelte';
  import Overview from './views/Overview.svelte';
  import { loadAdminView } from './admin-views.js';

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

  const initialView = readHash();

  let authenticated = $state(false);
  let ready = $state(false);
  let snapshot = $state(null);
  let connection = $state('connecting');
  let view = $state(initialView);
  let displayedView = $state(initialView === 'overview' ? 'overview' : null);
  let DisplayedComponent = $state(initialView === 'overview' ? Overview : null);
  let navOpen = $state(false);
  let paletteOpen = $state(false);
  let stream = null;
  let loadRequest = 0;

  function readHash() {
    const hash = location.hash.replace('#', '');
    return SECTIONS.some((s) => s.id === hash) ? hash : 'overview';
  }

  async function selectView(next) {
    const request = ++loadRequest;
    view = next;

    if (next === 'overview') {
      displayedView = 'overview';
      DisplayedComponent = Overview;
      return;
    }

    try {
      const component = await loadAdminView(next);
      if (request !== loadRequest) return;
      displayedView = next;
      DisplayedComponent = component;
    } catch (error) {
      if (request !== loadRequest) return;
      toast.error(error?.message ?? `Could not load ${TITLES[next]}`);

      const fallback = displayedView ?? 'overview';
      view = fallback;
      displayedView = fallback;
      if (fallback === 'overview') DisplayedComponent = Overview;
      history.replaceState(null, '', `#${fallback}`);
    }
  }

  // pushState with a popstate listener: the previous version replaced state and
  // listened for nothing, so browser back and forward did nothing at all.
  function navigate(next) {
    navOpen = false;
    if (next === view) return;
    history.pushState(null, '', `#${next}`);
    selectView(next);
  }

  // Start a deep-link import before session restoration or stream setup. The
  // requested route remains the stream target while its component is loading.
  if (initialView !== 'overview') selectView(initialView);

  /**
   * Probes the session, then lets the stream paint the page.
   *
   * The probe used to be a full snapshot, which the stream then sent again a
   * moment later. It only ever needed to answer two questions — is the cookie
   * still good, and what is the CSRF token — and both come back on an empty
   * response.
   */
  async function restore() {
    try {
      await api.session();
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
    stream?.stop();
    stream = subscribe({
      onSnapshot: (next) => (snapshot = next),
      onStatus: (status) => (connection = status),
      onUnauthenticated: () => {
        authenticated = false;
        snapshot = null;
        stream = null;
        setCsrf(null);
      },
      // Read live rather than captured: the stream reopens on a view change
      // and needs the view as it is then, not as it was at subscribe time.
      view: () => view,
    });
  }

  function onSignedIn() {
    authenticated = true;
    startStream();
  }

  async function signOut() {
    try {
      await api.logout();
    } finally {
      stream?.stop();
      stream = null;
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
        stream?.stop();
        stream = null;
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
    return () => stream?.stop();
  });

  // Each view renders a different part of the snapshot, and the stream only
  // carries the parts the current one needs. Retargeting it costs whatever the
  // new view needs and this one has not already got.
  $effect(() => {
    view;
    stream?.refocus();
  });
</script>

<svelte:window onpopstate={() => selectView(readHash())} />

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
  <!-- Skipping the rail is worth a control of its own: it is nine sections
       deep, so reaching the view with a keyboard costs nine tab stops on every
       load. Invisible until focused. -->
  <!-- Focused rather than navigated to. This page routes on the hash, so
       letting the browser follow `#view` would rewrite the route to a section
       that does not exist and bounce the operator to Overview. -->
  <a
    href="#view"
    class="skip-link"
    onclick={(event) => {
      event.preventDefault();
      document.getElementById('view')?.focus();
    }}
  >
    Skip to this view
  </a>

  <CommandPalette
    bind:open={paletteOpen}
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
        <!-- 44 px, the smallest a thumb reliably hits. The icon inside stays
             the size it was; it is the target that grows. -->
        <Button
          variant="ghost"
          size="icon"
          class="-ml-1 size-11 md:hidden"
          aria-label="Sections"
          onclick={() => (navOpen = true)}
        >
          <MenuIcon class="size-4" />
        </Button>

        <h1 class="silk text-ink">{TITLES[view]}</h1>

        <div class="ml-auto flex items-center gap-2 sm:gap-3">
          <span class="md:hidden">
            <Status status={connection === 'live' ? 'good' : 'warning'} />
          </span>
          <!-- The same control at both widths, drawn as the shortcut where the
               shortcut exists and as a button where it cannot be pressed. -->
          <button
            type="button"
            class="readout text-ink-faint border-etch hover:text-ink hidden h-5 items-center
                   rounded-[2px] border px-1.5 text-[10px] transition-colors select-none sm:flex"
            onclick={() => (paletteOpen = true)}
            aria-label="Open the command palette"
          >
            ⌘K
          </button>
          <Button
            variant="ghost"
            size="icon"
            class="size-11 sm:hidden"
            aria-label="Open the command palette"
            onclick={() => (paletteOpen = true)}
          >
            <SearchIcon class="size-4" />
          </Button>
          <ThemeToggle />
        </div>
      </header>

      <main id="view" tabindex="-1" class="min-w-0 flex-1 px-4 py-5 pb-10 sm:px-6">
        {#if !snapshot}
          <p class="silk">waiting for the router</p>
        {:else if !DisplayedComponent}
          <p class="silk">loading this view</p>
        {:else if displayedView === 'overview'}
          <Overview {snapshot} {act} onNavigate={navigate} />
        {:else if displayedView === 'maintenance'}
          <DisplayedComponent {act} />
        {:else if displayedView === 'account'}
          <DisplayedComponent {snapshot} {act} onSignOut={signOut} />
        {:else}
          <DisplayedComponent {snapshot} {act} />
        {/if}
      </main>

      <SiteFooter />
    </div>
  </div>

  <Sheet.Root bind:open={navOpen}>
    <Sheet.Content side="left" class="w-[240px]! max-w-[calc(100vw-2rem)]! p-0">
      <Sheet.Header class="sr-only">
        <Sheet.Title>Sections</Sheet.Title>
      </Sheet.Header>
      <!-- Inside the drawer the drawer owns the height, and sticky would pin
           the rail to a window it is not laid out against. -->
      <Rail
        {view}
        onNavigate={navigate}
        router={snapshot?.router ?? {}}
        {connection}
        sections={SECTIONS}
        class="static flex h-full min-h-0 w-full border-r-0"
      />
    </Sheet.Content>
  </Sheet.Root>
{/if}
