<script>
  /**
   * The sign-in prompt for a host that wants the visitor's own credentials.
   *
   * A native <dialog>, not the vendored one: showModal() already gives a focus
   * trap, an inert background, Escape to close, and the top layer, which is
   * the entire reason the library component exists. Using it here would put
   * bits-ui's portal and presence machinery into a bundle that every anonymous
   * visitor downloads in order to read a list of files.
   */
  import { Button } from '$lib/components/ui/button/index.js';
  import { Input } from '$lib/components/ui/input/index.js';
  import { browse, ApiError } from '../api.js';

  let { open = $bindable(false), host, label, onSignedIn } = $props();

  let element = $state(null);
  let username = $state('');
  let password = $state('');
  let busy = $state(false);
  let error = $state('');

  $effect(() => {
    if (!element) return;
    if (open && !element.open) {
      element.showModal();
    } else if (!open && element.open) {
      element.close();
    }
  });

  // Clearing on close matters. Leaving a typed password in a component that is
  // merely hidden keeps it in the page's memory for the rest of the visit,
  // which is not what the notice below it promises.
  function reset() {
    password = '';
    error = '';
    busy = false;
  }

  async function submit(event) {
    event.preventDefault();
    if (busy) return;
    busy = true;
    error = '';
    try {
      await browse.signIn(host, username, password);
      const who = username;
      reset();
      open = false;
      onSignedIn?.(who);
    } catch (failure) {
      error = failure instanceof ApiError ? failure.message : 'Could not reach the router.';
      busy = false;
    }
  }
</script>

<dialog
  bind:this={element}
  class="bg-popover text-ink border-etch m-auto w-[calc(100vw-2rem)] max-w-100 rounded-[3px]
         border p-0 backdrop:bg-black/60 backdrop:backdrop-blur-[2px]"
  onclose={() => {
    open = false;
    reset();
  }}
  oncancel={() => {
    open = false;
    reset();
  }}
>
  <form class="grid gap-3 p-5" onsubmit={submit}>
    <div class="grid gap-1">
      <h2 class="text-ink text-sm font-medium">Sign in to {label}</h2>
      <p class="text-ink-faint text-xs">
        Use your own {label} credentials — the same ones you use for wifi.
      </p>
    </div>

    <div class="grid gap-1.5">
      <label class="silk" for="browse-username">Username</label>
      <!-- svelte-ignore a11y_autofocus -->
      <Input
        id="browse-username"
        bind:value={username}
        autocomplete="username"
        autocapitalize="none"
        autocorrect="off"
        spellcheck="false"
        autofocus
        required
      />
    </div>

    <div class="grid gap-1.5">
      <label class="silk" for="browse-password">Password</label>
      <Input
        id="browse-password"
        type="password"
        bind:value={password}
        autocomplete="current-password"
        required
      />
    </div>

    {#if error}
      <p class="text-critical text-sm" role="alert">{error}</p>
    {/if}

    <!--
      Said plainly, because it is the only reason anyone should be willing to
      type a campus password into a router's web page.
    -->
    <p class="text-ink-faint border-etch-soft border-t pt-3 text-xs">
      Sent over HTTPS to this router and held in memory for this session only.
      Not written to disk, not written to any log, and forgotten when you sign
      out, after 30 minutes of inactivity, or whenever the router restarts.
    </p>

    <div class="mt-1 flex justify-end gap-2">
      <Button type="button" variant="ghost" onclick={() => (open = false)}>Cancel</Button>
      <Button type="submit" disabled={busy || !username || !password}>
        {busy ? 'Checking…' : 'Sign in'}
      </Button>
    </div>
  </form>
</dialog>
