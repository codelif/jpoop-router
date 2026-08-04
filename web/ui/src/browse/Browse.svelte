<script>
  /**
   * The public file browser.
   *
   * This is the front page of the router's hostname and it answers to anyone.
   * Most people who open it will never know the dashboard at /admin exists,
   * and nothing here can reach it: the browse endpoints hold no console
   * privilege, and this page never asks for any.
   */
  import { ModeWatcher } from 'mode-watcher';
  import { Input } from '$lib/components/ui/input/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import ThemeToggle from '$lib/components/theme-toggle.svelte';

  import HostPicker from './components/host-picker.svelte';
  import Listing from './components/listing.svelte';
  import Notice from './components/notice.svelte';
  import CredentialDialog from './components/credential-dialog.svelte';
  import {
    browse,
    crumbs,
    parentOf,
    childOf,
    readHash,
    writeHash,
    ApiError,
    DENIED,
    AUTH_FAILED,
    NEEDS_CREDENTIALS,
  } from './api.js';

  import HomeIcon from '@lucide/svelte/icons/hard-drive';
  import ChevronIcon from '@lucide/svelte/icons/chevron-right';
  import SearchIcon from '@lucide/svelte/icons/search';
  import SignOutIcon from '@lucide/svelte/icons/log-out';

  let hosts = $state([]);
  let host = $state('');
  let path = $state('');
  let entries = $state([]);
  let truncated = $state(false);
  let loading = $state(true);
  let ready = $state(false);
  let filter = $state('');
  let notice = $state(null);
  let signInOpen = $state(false);

  /**
   * Folders this account was refused, remembered for the visit.
   *
   * Kept so the lock stays on the row. A visitor who has met a closed folder
   * once should not have to discover it again every time they pass it, and
   * there is no way to know in advance — a listing says what is there, not
   * what can be opened.
   */
  let denied = $state(new Set());

  const current = $derived(hosts.find((entry) => entry.id === host) ?? null);
  const trail = $derived(crumbs(path));

  async function loadHosts() {
    try {
      const payload = await browse.hosts();
      hosts = payload.hosts ?? [];
      const wanted = readHash(hosts.map((entry) => entry.id));
      host = wanted.host ?? payload.default ?? hosts[0]?.id ?? '';
      path = wanted.path;
    } catch (failure) {
      notice = { kind: 'error', message: describe(failure) };
    } finally {
      ready = true;
    }
  }

  async function load() {
    if (!host) return;
    loading = true;
    try {
      const payload = await browse.list(host, path);
      entries = payload.entries ?? [];
      truncated = payload.truncated ?? false;
      notice = null;
      denied.delete(path);
      denied = denied;
    } catch (failure) {
      entries = [];
      truncated = false;
      handle(failure);
    } finally {
      loading = false;
    }
  }

  /**
   * Turns a failure into what the reader sees.
   *
   * The three cases are genuinely different and are treated differently: a
   * refusal marks the folder and steps back out of it, a rejected credential
   * reopens the sign-in dialog, and everything else is a message.
   */
  function handle(failure) {
    const code = failure instanceof ApiError ? failure.code : 'error';

    if (code === DENIED) {
      denied.add(path);
      denied = denied;
      notice = {
        kind: 'denied',
        message: describe(failure),
        action: current?.needs_credentials ? 'Use other credentials' : null,
      };
      // Step back out: leaving the reader inside a folder they cannot see the
      // contents of gives them nowhere to go but the back button.
      path = parentOf(path);
      syncHash();
      load();
      return;
    }

    if (code === NEEDS_CREDENTIALS || code === AUTH_FAILED) {
      notice = {
        kind: 'auth',
        message: describe(failure),
        action: 'Sign in',
      };
      signInOpen = true;
      return;
    }

    notice = { kind: 'error', message: describe(failure) };
  }

  function describe(failure) {
    return failure instanceof ApiError ? failure.message : 'Could not reach the router.';
  }

  function open(entry) {
    if (denied.has(childOf(path, entry.name))) {
      notice = {
        kind: 'denied',
        message: `“${entry.name}” isn't shared with the account this browser is using.`,
        action: current?.needs_credentials ? 'Use other credentials' : null,
      };
      return;
    }
    if (!entry.dir) return;
    path = childOf(path, entry.name);
    filter = '';
    syncHash();
    load();
  }

  function goto(next) {
    path = next;
    filter = '';
    syncHash();
    load();
  }

  function switchHost(next) {
    if (!next || next === host) return;
    host = next;
    path = '';
    filter = '';
    entries = [];
    denied = new Set();
    notice = null;
    syncHash();

    const target = hosts.find((entry) => entry.id === next);
    if (target && target.needs_credentials && !target.signed_in) {
      signInOpen = true;
      return;
    }
    load();
  }

  function syncHash() {
    const next = writeHash(host, path);
    if (location.hash !== next) history.pushState(null, '', next);
  }

  function onSignedIn() {
    hosts = hosts.map((entry) =>
      entry.id === host ? { ...entry, signed_in: true } : entry,
    );
    notice = null;
    denied = new Set();
    load();
  }

  async function signOut() {
    await browse.signOut().catch(() => {});
    hosts = hosts.map((entry) =>
      entry.needs_credentials ? { ...entry, signed_in: false } : entry,
    );
    entries = [];
    denied = new Set();
    path = '';
    syncHash();
    notice = {
      kind: 'auth',
      message: 'Your credentials have been forgotten.',
      action: 'Sign in',
    };
  }

  function onPopState() {
    const wanted = readHash(hosts.map((entry) => entry.id));
    host = wanted.host ?? host;
    path = wanted.path;
    load();
  }

  $effect(() => {
    loadHosts().then(load);
  });
</script>

<svelte:window onpopstate={onPopState} />

<ModeWatcher
  defaultMode="dark"
  disableTransitions={false}
  lightClassNames={['light']}
  darkClassNames={[]}
/>

<div class="flex min-h-svh flex-col">
  <header
    class="bg-background/90 sticky top-0 z-10 flex h-14 flex-none items-center gap-3 border-b px-4 backdrop-blur sm:px-6"
  >
    {#if hosts.length > 1}
      <HostPicker {hosts} value={host} onChange={switchHost} />
    {:else if current}
      <span class="silk shrink-0">{current.label}</span>
    {/if}

    <div class="ml-auto flex items-center gap-2">
      {#if current?.needs_credentials && current?.signed_in}
        <Button variant="ghost" size="sm" onclick={signOut} title="Forget my credentials">
          <SignOutIcon class="size-3.5" />
          <span class="hidden sm:inline">Forget me</span>
        </Button>
      {/if}
      <ThemeToggle />
    </div>
  </header>

  <main class="min-w-0 flex-1 px-4 py-5 pb-16 sm:px-6">
    {#if !ready}
      <p class="silk">connecting</p>
    {:else if !host}
      <p class="silk">no file server is configured</p>
    {:else}
      <div class="mb-4 flex flex-wrap items-center gap-x-3 gap-y-2">
        <nav class="flex min-w-0 flex-1 items-center gap-1 text-sm" aria-label="Breadcrumb">
          <button
            type="button"
            class="text-ink-faint hover:text-ink inline-flex items-center gap-1.5"
            onclick={() => goto('')}
          >
            <HomeIcon class="size-3.5" />
            <span class="readout">{current?.label}</span>
          </button>
          {#each trail as crumb, index (crumb.path)}
            <ChevronIcon class="text-ink-faint size-3 shrink-0" />
            <button
              type="button"
              class="readout truncate {index === trail.length - 1
                ? 'text-ink'
                : 'text-ink-faint hover:text-ink'}"
              onclick={() => goto(crumb.path)}
            >
              {crumb.name}
            </button>
          {/each}
        </nav>

        <!-- Filtering is local to the rows already on this machine, so it
             costs nothing and works while the link is down. -->
        <div class="relative w-full sm:w-56">
          <SearchIcon
            class="text-ink-faint pointer-events-none absolute top-1/2 left-2 size-3.5 -translate-y-1/2"
          />
          <Input
            class="pl-7"
            placeholder="Filter this folder"
            bind:value={filter}
            aria-label="Filter this folder"
          />
        </div>
      </div>

      {#if notice}
        <div class="mb-4">
          <Notice
            kind={notice.kind}
            message={notice.message}
            action={notice.action}
            onAction={() => (signInOpen = true)}
            onDismiss={() => (notice = null)}
          />
        </div>
      {/if}

      <Listing
        {host}
        {path}
        {entries}
        {loading}
        {truncated}
        {filter}
        {denied}
        onOpen={open}
        onUp={() => goto(parentOf(path))}
      />
    {/if}
  </main>
</div>

{#if current?.needs_credentials}
  <CredentialDialog
    bind:open={signInOpen}
    host={current.id}
    label={current.label}
    onSignedIn={onSignedIn}
  />
{/if}
