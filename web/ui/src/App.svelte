<script>
  import { api, subscribe, setCsrf, ApiError } from './lib/api.js';
  import Rail from './components/Rail.svelte';
  import Login from './views/Login.svelte';
  import Overview from './views/Overview.svelte';
  import Clients from './views/Clients.svelte';
  import Uplink from './views/Uplink.svelte';
  import Credentials from './views/Credentials.svelte';
  import Usage from './views/Usage.svelte';
  import Events from './views/Events.svelte';
  import Control from './views/Control.svelte';

  let authenticated = $state(false);
  let ready = $state(false);
  let snapshot = $state(null);
  let connection = $state('connecting');
  let view = $state(initialView());
  let toast = $state(null);

  let unsubscribe = null;

  function initialView() {
    const hash = location.hash.replace('#', '');
    return hash || 'overview';
  }

  function navigate(next) {
    view = next;
    history.replaceState(null, '', `#${next}`);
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
      if (!(error instanceof ApiError) || !error.unauthenticated) {
        // A daemon that is down is not the same as being signed out; say so
        // rather than showing a login form that will not help.
        if (error instanceof ApiError && error.status !== 401) {
          toast = { kind: 'error', text: error.message };
        }
      }
      authenticated = false;
    } finally {
      ready = true;
    }
  }

  function startStream() {
    unsubscribe?.();
    unsubscribe = subscribe({
      onSnapshot: (next) => {
        snapshot = next;
      },
      onStatus: (status) => {
        connection = status;
      },
    });
  }

  async function onSignedIn(csrf) {
    setCsrf(csrf);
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
      if (successText) toast = { kind: 'ok', text: successText };
      return result;
    } catch (error) {
      if (error instanceof ApiError && error.unauthenticated) {
        authenticated = false;
        snapshot = null;
        return null;
      }
      toast = { kind: 'error', text: error.message ?? 'Something went wrong' };
      return null;
    }
  }

  $effect(() => {
    if (!toast) return;
    const timer = setTimeout(() => (toast = null), toast.kind === 'error' ? 7000 : 3000);
    return () => clearTimeout(timer);
  });

  $effect(() => {
    restore();
    return () => unsubscribe?.();
  });

  // The CSRF token lives only in memory. A page reload therefore has no token
  // until the first authenticated response supplies one, which the snapshot
  // response does via its own header-free path: re-check the session.
  $effect(() => {
    if (authenticated && !snapshot) return;
  });

  const router = $derived(snapshot?.router ?? {});
</script>

{#if !ready}
  <div class="boot" role="status">Loading…</div>
{:else if !authenticated}
  <Login onSignedIn={onSignedIn} />
{:else}
  <div class="shell">
    <Rail {view} onNavigate={navigate} {router} {connection} />

    <main>
      {#if !snapshot}
        <div class="boot" role="status">Waiting for the router…</div>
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
        <Control {snapshot} {act} onSignOut={signOut} />
      {/if}
    </main>
  </div>
{/if}

{#if toast}
  <div class="toast" data-kind={toast.kind} role="status" aria-live="polite">
    {toast.text}
  </div>
{/if}

<style>
  .shell {
    display: flex;
    min-height: 100vh;
    align-items: stretch;
  }

  main {
    flex: 1;
    min-width: 0;
    padding: 18px 20px 40px;
  }

  .boot {
    display: grid;
    place-items: center;
    min-height: 60vh;
    color: var(--ink-3);
  }

  .toast {
    position: fixed;
    bottom: 16px;
    right: 16px;
    max-width: min(420px, calc(100vw - 32px));
    padding: 9px 13px;
    border-radius: var(--radius);
    background: var(--surface-2);
    border: 1px solid var(--line-strong);
    color: var(--ink-1);
    font-size: 12px;
    box-shadow: 0 8px 24px rgb(0 0 0 / 0.28);
    z-index: 50;
  }

  .toast[data-kind='error'] {
    border-color: color-mix(in oklab, var(--critical) 55%, var(--line-strong));
  }

  .toast[data-kind='ok'] {
    border-color: color-mix(in oklab, var(--good) 45%, var(--line-strong));
  }

  @media (max-width: 760px) {
    .shell {
      flex-direction: column;
    }

    main {
      padding: 14px 12px 32px;
    }
  }
</style>
