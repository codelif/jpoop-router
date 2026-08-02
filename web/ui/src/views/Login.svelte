<script>
  import { api, ApiError, setCsrf } from '$lib/api.js';
  import * as Card from '$lib/components/ui/card/index.js';
  import { Button } from '$lib/components/ui/button/index.js';
  import { Input } from '$lib/components/ui/input/index.js';
  import { Label } from '$lib/components/ui/label/index.js';
  import RouterIcon from '@lucide/svelte/icons/router';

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

<div class="grid min-h-svh place-items-center p-4">
  <Card.Root class="w-full max-w-sm">
    <Card.Header class="items-center text-center">
      <div
        class="bg-primary text-primary-foreground mx-auto mb-2 flex size-10 items-center justify-center rounded-lg"
      >
        <RouterIcon class="size-5" />
      </div>
      <Card.Title class="text-xl">Router</Card.Title>
      <Card.Description>Sign in to the console</Card.Description>
    </Card.Header>

    <form onsubmit={submit}>
      <Card.Content class="space-y-4">
        <div class="space-y-2">
          <Label for="password">Administrator password</Label>
          <!-- svelte-ignore a11y_autofocus -->
          <Input
            id="password"
            type="password"
            bind:value={password}
            autocomplete="current-password"
            required
            autofocus
            disabled={busy}
          />
        </div>

        {#if needsTotp}
          <div class="space-y-2">
            <Label for="totp">Authentication code</Label>
            <Input
              id="totp"
              type="text"
              bind:value={totp}
              inputmode="numeric"
              pattern="[0-9]*"
              maxlength={6}
              autocomplete="one-time-code"
              class="tnum"
              disabled={busy}
            />
          </div>
        {/if}

        {#if error}
          <p class="text-destructive text-sm" role="alert">{error}</p>
        {/if}
      </Card.Content>

      <Card.Footer class="mt-6">
        <Button type="submit" class="w-full" disabled={busy}>
          {busy ? 'Signing in…' : 'Sign in'}
        </Button>
      </Card.Footer>
    </form>
  </Card.Root>
</div>
