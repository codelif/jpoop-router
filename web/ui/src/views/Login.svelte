<script>
  import { api, ApiError } from '../lib/api.js';
  import Button from '../components/Button.svelte';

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
      onSignedIn(result.csrf);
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

<div class="page">
  <form onsubmit={submit}>
    <div class="head">
      <span class="mark" aria-hidden="true"></span>
      <h1>Router</h1>
    </div>

    <label>
      <span>Administrator password</span>
      <!-- svelte-ignore a11y_autofocus -->
      <input
        type="password"
        bind:value={password}
        autocomplete="current-password"
        required
        autofocus
        disabled={busy}
      />
    </label>

    {#if needsTotp}
      <label>
        <span>Authentication code</span>
        <input
          type="text"
          bind:value={totp}
          inputmode="numeric"
          pattern="[0-9]*"
          maxlength="6"
          autocomplete="one-time-code"
          class="tnum"
          disabled={busy}
        />
      </label>
    {/if}

    {#if error}
      <p class="error" role="alert">{error}</p>
    {/if}

    <Button type="submit" variant="primary" busy={busy}>
      {#snippet children()}{busy ? 'Checking…' : 'Sign in'}{/snippet}
    </Button>
  </form>
</div>

<style>
  .page {
    min-height: 100vh;
    display: grid;
    place-items: center;
    padding: 20px;
  }

  form {
    width: min(320px, 100%);
    display: grid;
    gap: 14px;
    background: var(--surface-1);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    padding: 22px;
  }

  .head {
    display: flex;
    align-items: center;
    gap: 9px;
  }

  .mark {
    width: 9px;
    height: 9px;
    border-radius: 2px;
    background: var(--accent);
  }

  h1 {
    font-size: 15px;
    font-weight: 600;
  }

  label {
    display: grid;
    gap: 5px;
  }

  label span {
    color: var(--ink-2);
    font-size: 11.5px;
  }

  input {
    background: var(--surface-2);
    border: 1px solid var(--line-strong);
    border-radius: var(--radius-sm);
    padding: 8px 10px;
    font-size: 13px;
    width: 100%;
  }

  input:focus {
    border-color: var(--accent);
  }

  .error {
    color: var(--critical);
    font-size: 11.5px;
  }
</style>
