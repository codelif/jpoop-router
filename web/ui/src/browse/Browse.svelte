<script>
  /**
   * The public file browser.
   *
   * This is the front page of the router's hostname and it answers to anyone.
   * Most people who open it will never know the dashboard at /admin exists, and
   * nothing here can reach it: the browse endpoints hold no console privilege
   * and this page never asks for any.
   *
   * The state machine's one rule, and the reason it is written this way:
   * **navigation commits only on success**. A folder that refuses this account
   * is the commonest thing that happens here, and the obvious implementation —
   * walk in, fail, walk back out — costs a history entry, a second request, and
   * a visible bounce through a folder nobody ever saw. Asking first and moving
   * afterwards makes a refusal cost nothing at all.
   */
  import { ModeWatcher } from 'mode-watcher';
  import { toast } from 'svelte-sonner';
  import { Toaster } from '$lib/components/ui/sonner/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import ThemeToggle from '$lib/components/theme-toggle.svelte';

  import Toolbar from './components/toolbar.svelte';
  import Breadcrumbs from './components/breadcrumbs.svelte';
  import Listing from './components/listing.svelte';
  import Banner from './components/banner.svelte';
  import CredentialDialog from './components/credential-dialog.svelte';
  import DownloadTray from './components/download-tray.svelte';
  import SiteFooter from '$lib/components/site-footer.svelte';

  import { bytes } from '$lib/format.js';
  import { resolveKey, swallows } from './keys.js';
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
    downloadURL,
  } from './api.js';
  import { createRateEstimator } from './download.js';
  import {
    fitsInMemory,
    forgetDownloadWorker,
    runBufferedDownload,
    saveBlob,
    supportsProgressiveDownloads,
    triggerDownload,
  } from './download-client.js';

  import SignOutIcon from '@lucide/svelte/icons/log-out';
  import AdminIcon from '@lucide/svelte/icons/sliders-horizontal';

  let hosts = $state([]);
  let host = $state('');
  let path = $state('');
  let entries = $state([]);
  let truncated = $state(false);
  let more = $state(false);
  let showingAll = $state(false);

  let loading = $state(true);
  let refreshing = $state(false);
  let ready = $state(false);

  let filter = $state('');
  let sortKey = $state('name');
  let sortAscending = $state(true);
  /**
   * Which row the keyboard is on.
   *
   * NONE is nothing selected, PARENT is the ".." row, and anything from zero up
   * indexes `visible`. The parent row needed a value of its own: it is rendered
   * outside the entry list, so an index into `visible` could never reach it and
   * arrowing up simply stopped at the first folder.
   */
  const NONE = -2;
  const PARENT = -1;
  let selected = $state(NONE);

  let notice = $state(null);
  let signInOpen = $state(false);
  let filterElement = $state(null);
  let relayed = $state(false);
  let downloads = $state([]);
  /** Abort controllers by download id: cancelling is aborting, and nothing else. */
  const downloadSessions = new Map();
  const downloadRates = new Map();

  /**
   * Folders this account was refused, remembered for the visit.
   *
   * The toast says what happened; this is what remembers it. A visitor who met
   * a closed folder five minutes ago should not have to discover it again, and
   * there is no way to know in advance — a listing says what is in a directory,
   * never what can be opened.
   */
  let denied = $state(new Set());

  /**
   * Guards against a slow answer overwriting a fast one.
   *
   * Two clicks in a row on a link this slow is normal, and without this the
   * first folder's listing can land after the second's and replace it.
   */
  let request = 0;

  /** Scroll offsets by folder, so going back returns you to the row you left. */
  const offsets = new Map();

  const current = $derived(hosts.find((entry) => entry.id === host) ?? null);
  const trail = $derived(crumbs(path));

  // Sorting and filtering are two derivations, not one. Merged, every keystroke
  // in the filter re-sorts every row; split, typing filters an array that is
  // already in order — which in a 2,000-entry directory is the difference
  // between a responsive field and a stuttering one.
  const sorted = $derived.by(() => {
    const rows = entries.slice();
    const direction = sortAscending ? 1 : -1;
    rows.sort((left, right) => {
      // Folders lead in every ordering. They are how you move, not what you
      // came for, and burying them among a thousand files makes a directory
      // impossible to walk.
      if (left.dir !== right.dir) return left.dir ? -1 : 1;
      switch (sortKey) {
        case 'size':
          return (left.size - right.size) * direction;
        case 'mtime':
          return (left.mtime - right.mtime) * direction;
        default:
          return left.name.localeCompare(right.name, undefined, { numeric: true }) * direction;
      }
    });
    return rows;
  });

  const visible = $derived.by(() => {
    const needle = filter.trim().toLowerCase();
    if (!needle) return sorted;
    return sorted.filter((entry) => entry.name.toLowerCase().includes(needle));
  });

  const footprint = $derived(
    visible.reduce((total, entry) => total + (entry.dir ? 0 : entry.size), 0),
  );

  async function loadHosts() {
    try {
      const payload = await browse.hosts();
      hosts = payload.hosts ?? [];
      relayed = payload.budget?.relayed ?? false;
      const wanted = readHash(hosts.map((entry) => entry.id));
      host = wanted.host ?? payload.default ?? hosts[0]?.id ?? '';
      return wanted.path;
    } catch (failure) {
      notice = { kind: 'error', message: describe(failure) };
      return '';
    } finally {
      ready = true;
    }
  }

  /**
   * Asks for a folder and moves there if it answers.
   *
   * `target` is not written to `path` until the response arrives, which is the
   * whole trick: a refusal leaves the page exactly where it was.
   */
  async function go(target, { push = true, all = false } = {}) {
    if (!host) return;

    const token = ++request;
    const settled = entries.length > 0 && !loading;
    // Rows already on screen stay there, dimmed, rather than being replaced by
    // skeletons. Blanking a folder to draw it again half a second later reads
    // as slower than it is, even when it is not.
    refreshing = settled;
    loading = !settled;

    if (target !== path) offsets.set(key(host, path), window.scrollY);

    try {
      const payload = await browse.list(host, target, all);
      if (token !== request) return;

      path = target;
      entries = payload.entries ?? [];
      truncated = payload.truncated ?? false;
      more = payload.more ?? false;
      showingAll = all;
      selected = NONE;
      filter = '';

      // Reaching it clears any memory of it having been closed: rights change,
      // and a lock that outlived the refusal would be a lie.
      if (denied.has(target)) {
        const nextDenied = new Set(denied);
        nextDenied.delete(target);
        denied = nextDenied;
      }
      if (notice?.kind !== 'auth') notice = null;

      if (push) syncHash();
      restore(key(host, target));
    } catch (failure) {
      if (token !== request) return;
      handle(failure, target);
    } finally {
      if (token === request) {
        loading = false;
        refreshing = false;
      }
    }
  }

  /**
   * Turns a failure into what the reader sees.
   *
   * Three genuinely different cases, treated differently. A refusal is an
   * answer about one folder and gets a toast plus a lock on the row; a rejected
   * credential is a state the page is in and gets the dialog; everything else
   * is a message that stays until it is dismissed.
   */
  function handle(failure, attempted) {
    const code = failure instanceof ApiError ? failure.code : 'error';

    if (code === DENIED) {
      denied = new Set(denied).add(attempted);
      toast.error(describe(failure), {
        // Long enough to read a sentence naming an account, and the lock on the
        // row outlasts it anyway.
        duration: 6000,
        action: current?.needs_credentials
          ? { label: 'Sign in', onClick: () => (signInOpen = true) }
          : undefined,
      });
      return;
    }

    if (code === NEEDS_CREDENTIALS || code === AUTH_FAILED) {
      entries = [];
      truncated = false;
      more = false;
      notice = { kind: 'auth', message: describe(failure), action: 'Sign in' };
      signInOpen = true;
      return;
    }

    notice = { kind: 'error', message: describe(failure) };
  }

  function describe(failure) {
    return failure instanceof ApiError ? failure.message : 'Could not reach the router.';
  }

  const key = (id, at) => id + '\n' + at;

  function restore(id) {
    const offset = offsets.get(id) ?? 0;
    // After the rows exist, or there is nothing to scroll to yet.
    requestAnimationFrame(() => window.scrollTo(0, offset));
  }

  function open(entry) {
    const target = childOf(path, entry.name);
    if (denied.has(target)) {
      // Deliberately says no more than the server's own refusal does. On a
      // host the router browses for everyone, naming the account would publish
      // a campus enrolment number to an anonymous visitor.
      toast.error(`“${entry.name}” isn't shared with the account this browser uses.`, {
        duration: 6000,
      });
      return;
    }
    if (!entry.dir) return;
    go(target);
  }

  function updateDownload(id, changes) {
    downloads = downloads.map((download) =>
      download.id === id ? { ...download, ...changes } : download,
    );
  }

  function removeDownload(id) {
    downloads = downloads.filter((download) => download.id !== id);
    downloadSessions.delete(id);
    downloadRates.delete(id);
  }

  /**
   * Takes over a file link when the file is coming through the relay.
   *
   * The bytes have to pass through this page for a relayed file — each
   * megabyte is checksummed against the manifest and may be served from the
   * VPS cache — so the browser cannot simply be pointed at the file. Anything
   * else, including every modified click, is left to the browser: the link
   * under this handler is a real link to a real file.
   */
  async function download(event, entry) {
    if (
      !relayed ||
      !supportsProgressiveDownloads() ||
      event.defaultPrevented ||
      event.button !== 0 ||
      event.metaKey ||
      event.ctrlKey ||
      event.shiftKey ||
      event.altKey
    ) {
      return;
    }

    event.preventDefault();
    const filePath = childOf(path, entry.name);
    const href = downloadURL(host, filePath);
    const id = crypto.randomUUID();
    downloads = [
      ...downloads,
      { id, filename: entry.name, status: 'checking', loaded: 0, total: entry.size, rate: 0 },
    ];

    const controller = new AbortController();
    downloadSessions.set(id, controller);
    downloadRates.set(id, createRateEstimator());
    try {
      const manifest = await browse.manifest(host, filePath, controller.signal);
      // A file the router will serve directly, or one too large to hold a copy
      // of, is a better download as a plain link than as anything this page can
      // arrange: it streams to disk and the browser can resume it.
      if (!manifest.relayed || !fitsInMemory(manifest)) {
        removeDownload(id);
        triggerDownload(href, entry.name);
        return;
      }
      updateDownload(id, {
        filename: manifest.filename,
        total: manifest.size,
        status: 'downloading',
      });

      const blob = await runBufferedDownload({
        manifest,
        host,
        path: filePath,
        signal: controller.signal,
        onProgress: (loaded) => trackProgress(id, loaded),
        // Concatenating the pieces and handing them over is not instant on a
        // large file, and a bar stopped dead at 100% reads as a failure.
        onAssemble: () => updateDownload(id, { status: 'assembling' }),
      });

      saveBlob(blob, manifest.filename);
      updateDownload(id, { status: 'complete', loaded: manifest.size, total: manifest.size });
      setTimeout(() => removeDownload(id), 10_000);
    } catch (failure) {
      // A cancelled download already says so in the tray, and its entry is on
      // its way out.
      if (controller.signal.aborted) return;
      // Nothing was saved, so the plain link is still a real download and the
      // reader gets their file. Losing the progress bar is worth not losing the
      // file.
      removeDownload(id);
      triggerDownload(href, entry.name);
    } finally {
      downloadSessions.delete(id);
    }
  }

  function trackProgress(id, loaded) {
    const rate = downloadRates.get(id)?.sample(loaded, performance.now()) ?? 0;
    updateDownload(id, { status: 'downloading', loaded, rate });
  }

  function cancelDownload(id) {
    downloadSessions.get(id)?.abort();
    updateDownload(id, { status: 'cancelled', message: 'Download cancelled.' });
    setTimeout(() => removeDownload(id), 4000);
  }

  function switchHost(next) {
    if (!next || next === host) return;
    host = next;
    entries = [];
    denied = new Set();
    notice = null;
    more = false;
    showingAll = false;

    const target = hosts.find((entry) => entry.id === next);
    if (target?.needs_credentials && !target.signed_in) {
      path = '';
      loading = false;
      syncHash();
      signInOpen = true;
      return;
    }
    go('');
  }

  function syncHash() {
    const next = writeHash(host, path);
    if (location.hash !== next) history.pushState(null, '', next);
  }

  function sortBy(next) {
    if (sortKey === next) {
      sortAscending = !sortAscending;
      return;
    }
    sortKey = next;
    // Names read naturally forwards; a size or a date is nearly always wanted
    // largest-or-newest first.
    sortAscending = next === 'name';
  }

  async function copyLink() {
    try {
      await navigator.clipboard.writeText(location.href);
      toast.success('Link to this folder copied.');
    } catch {
      toast.error('This browser would not let the page use the clipboard.');
    }
  }

  function onSignedIn() {
    hosts = hosts.map((entry) => (entry.id === host ? { ...entry, signed_in: true } : entry));
    notice = null;
    denied = new Set();
    go('', { push: false });
  }

  async function signOut() {
    await browse.signOut().catch(() => {});
    hosts = hosts.map((entry) =>
      entry.needs_credentials ? { ...entry, signed_in: false } : entry,
    );
    entries = [];
    denied = new Set();
    path = '';
    more = false;
    showingAll = false;
    syncHash();
    notice = {
      kind: 'auth',
      message: 'Your credentials have been forgotten.',
      action: 'Sign in',
    };
  }

  function onPopState() {
    const wanted = readHash(hosts.map((entry) => entry.id));
    if (wanted.host && wanted.host !== host) {
      host = wanted.host;
      entries = [];
    }
    go(wanted.path, { push: false });
  }

  function onKeyDown(event) {
    const action = resolveKey(event, { dialogOpen: signInOpen });
    if (!action) return;
    if (swallows(action)) event.preventDefault();

    switch (action) {
      case 'next':
        selected = Math.min(Math.max(selected + 1, floor), visible.length - 1);
        break;
      case 'previous':
        selected = Math.max(selected - 1, floor);
        break;
      case 'first':
        selected = floor;
        break;
      case 'last':
        selected = visible.length - 1;
        break;
      case 'open':
        if (selected === PARENT) {
          if (path) go(parentOf(path));
        } else if (selected >= 0 && visible[selected]) {
          const entry = visible[selected];
          if (entry.dir || denied.has(childOf(path, entry.name))) open(entry);
          // A file is a download, and a download is a navigation the browser
          // owns. Clicking the row's own link keeps that true for the keyboard
          // as well, rather than reimplementing it with a fetch.
          else document.querySelector(`[data-row="${CSS.escape(entry.name)}"] a`)?.click();
        }
        break;
      case 'up':
        if (path) go(parentOf(path));
        break;
      case 'filter':
        filterElement?.focus();
        break;
      case 'clear':
        filter = '';
        selected = NONE;
        break;
      case 'blur':
        filterElement?.blur();
        break;
    }
  }

  /** The lowest row the selection can reach: ".." when there is one. */
  const floor = $derived(path ? PARENT : 0);

  // A filtered list is a shorter list, and a selection past its end is a
  // keypress that does nothing with no way to tell why.
  $effect(() => {
    if (selected >= visible.length) selected = Math.max(visible.length - 1, floor);
  });

  $effect(() => {
    loadHosts().then((wanted) => go(wanted, { push: false }));
    forgetDownloadWorker();
  });
</script>

<svelte:window onpopstate={onPopState} onkeydown={onKeyDown} />

<ModeWatcher
  defaultMode="dark"
  disableTransitions={false}
  lightClassNames={['light']}
  darkClassNames={[]}
/>
<Toaster closeButton position="bottom-right" mobileOffset={{ bottom: '1rem' }} />

<!--
  No title, no wordmark, no logo. The header is where somebody is reading a
  folder path on a 390 px screen, and a brand sitting in it costs them the one
  thing they opened the page for. The attribution is in the footer instead.
-->
<div class="flex min-h-svh flex-col">
  <header
    class="bg-background/90 sticky top-0 z-20 flex h-12 flex-none items-center gap-1 border-b px-3
           backdrop-blur sm:h-14 sm:px-5"
  >
    {#if ready && host}
      <Breadcrumbs
        {hosts}
        {host}
        {trail}
        onNavigate={(next) => go(next)}
        onSwitchHost={switchHost}
      />
    {/if}

    <div class="ml-auto flex flex-none items-center gap-0.5">
      {#if current?.needs_credentials && current?.signed_in}
        <Button
          variant="ghost"
          size="sm"
          class="h-8 gap-1.5 px-2"
          onclick={signOut}
          title="Forget my credentials"
        >
          <SignOutIcon class="size-3.5" />
          <span class="hidden sm:inline">Forget me</span>
        </Button>
      {/if}
      <!-- A plain link, not a route: the console is a separate bundle and this
           page has no business loading any of it. -->
      <a
        href="/admin"
        class="text-ink-faint hover:text-ink hover:bg-accent/40 inline-flex h-8 items-center gap-1.5
               rounded-[2px] px-2 text-[12px] transition-colors"
        title="Router console"
      >
        <AdminIcon class="size-3.5" />
        <span class="hidden sm:inline">Admin</span>
      </a>
      <ThemeToggle />
    </div>
  </header>

  <main class="min-w-0 flex-1 px-3 pt-4 pb-8 sm:px-5">
    {#if !ready}
      <p class="silk">connecting</p>
    {:else if !host}
      <p class="silk">no file server is configured</p>
    {:else}
      <Toolbar
        bind:filter
        bind:filterElement
        {sortKey}
        {sortAscending}
        count={entries.length}
        onSort={sortBy}
        onToggleDirection={() => (sortAscending = !sortAscending)}
        onCopyLink={copyLink}
      />

      {#if notice}
        <Banner
          kind={notice.kind}
          message={notice.message}
          action={notice.action}
          onAction={() => (signInOpen = true)}
          onDismiss={() => (notice = null)}
        />
      {/if}

      <Listing
        {host}
        {path}
        entries={visible}
        total={entries.length}
        {loading}
        {refreshing}
        {truncated}
        {more}
        {showingAll}
        {filter}
        {denied}
        {selected}
        {sortKey}
        {sortAscending}
        onOpen={open}
        onDownload={download}
        parentSelected={selected === PARENT}
        onUp={() => go(parentOf(path))}
        onSort={sortBy}
        onShowAll={() => go(path, { push: false, all: true })}
      />

      {#if !loading && visible.length}
        <p class="silk mt-2.5 flex flex-wrap items-center gap-x-3 gap-y-1">
          <span>{visible.length} {visible.length === 1 ? 'item' : 'items'}</span>
          {#if footprint}<span>{bytes(footprint)}</span>{/if}
          <span class="ml-auto hidden sm:inline">↑↓ move · enter open · / filter</span>
        </p>
      {/if}
    {/if}
  </main>

  <div class="pb-[env(safe-area-inset-bottom)]">
    <SiteFooter />
  </div>
</div>

<DownloadTray {downloads} onCancel={cancelDownload} onDismiss={removeDownload} />

{#if current?.needs_credentials}
  <CredentialDialog
    bind:open={signInOpen}
    host={current.id}
    label={current.label}
    onSignedIn={onSignedIn}
  />
{/if}
