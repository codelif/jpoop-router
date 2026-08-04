<script>
  import { api, ApiError, setCsrf } from '$lib/api.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import { Input } from '$lib/components/ui/input/index.js';
  import SiteFooter from '$lib/components/site-footer.svelte';

  let { onSignedIn } = $props();

  let password = $state('');
  let totp = $state('');
  let needsTotp = $state(false);
  let busy = $state(false);
  let error = $state('');

  async function submit(event) {
    event.preventDefault();
    if (busy) return;
    busy = true;
    error = '';

    try {
      const result = await api.login(password, totp);
      password = '';
      totp = '';
      setCsrf(result.csrf);
      onSignedIn();
    } catch (err) {
      if (err instanceof ApiError && /authentication code/i.test(err.message)) {
        // Only reveal that a second factor is required once the password
        // itself was correct, so the form does not confirm valid passwords.
        needsTotp = true;
      }
      error = err.message ?? 'Sign-in failed';
      password = needsTotp ? password : '';
    } finally {
      busy = false;
    }
  }
</script>

<!-- Sign-in is the instrument powered down: one mark, one field, and nothing
     else on the case. -->
<div class="flex min-h-svh flex-col">
  <div class="grid flex-1 place-items-center px-5">
  <form onsubmit={submit} class="panel relative w-full max-w-[19rem] overflow-hidden">
    <span class="edge" aria-hidden="true"></span>

    <div class="flex items-center gap-2.5 border-b px-4 py-3">
      <img class="mark" src="/logo.svg" width="22" height="22" alt="" aria-hidden="true" />
      <span class="readout text-ink text-[13px] font-medium">jpoop-router</span>
      <span class="silk ml-auto">console</span>
    </div>

    <div class="flex flex-col gap-3 px-4 py-4">
      <label class="flex flex-col gap-1.5">
        <span class="silk">Administrator password</span>
        <!-- svelte-ignore a11y_autofocus -->
        <Input
          type="password"
          bind:value={password}
          autocomplete="current-password"
          required
          autofocus
          disabled={busy}
          class="readout"
        />
      </label>

      {#if needsTotp}
        <label class="flex flex-col gap-1.5">
          <span class="silk">Authentication code</span>
          <Input
            bind:value={totp}
            inputmode="numeric"
            pattern="[0-9]*"
            maxlength={6}
            autocomplete="one-time-code"
            disabled={busy}
            class="readout tracking-[0.3em]"
          />
        </label>
      {/if}

      {#if error}
        <p class="text-critical text-[11.5px]" role="alert">{error}</p>
      {/if}

      <Button type="submit" class="mt-1 w-full" disabled={busy}>
        {busy ? 'Signing in…' : 'Sign in'}
      </Button>
    </div>
    </form>
  </div>

  <SiteFooter />
</div>

<style>
  .edge {
    position: absolute;
    top: 0;
    left: 0;
    right: 0;
    height: 2px;
    background: var(--protected);
    box-shadow: 0 0 12px color-mix(in oklab, var(--protected) 55%, transparent);
  }

  /* The wordmark beside it already names the thing, so the logo is decorative
     and stays out of the accessibility tree. */
  .mark {
    width: 22px;
    height: 22px;
    flex: none;
  }
</style>
