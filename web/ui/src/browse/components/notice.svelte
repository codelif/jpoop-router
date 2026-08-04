<script>
  /**
   * The inline explanation shown when something could not be read.
   *
   * Inline, and it stays. The obvious alternative is a toast, but a toast
   * scrolls away while the reader is still working out what happened, and the
   * commonest thing that happens here — a folder the browsing account has no
   * rights to — is not an error that passes. It is a fact about that folder,
   * and it should still be on screen when they look back at it.
   */
  import { Button } from '$lib/components/ui/button/index.js';
  import LockIcon from '@lucide/svelte/icons/lock';
  import AlertIcon from '@lucide/svelte/icons/triangle-alert';
  import KeyIcon from '@lucide/svelte/icons/key-round';

  let { kind = 'error', message = '', action = null, onAction, onDismiss } = $props();

  const denied = $derived(kind === 'denied');
</script>

<div
  class="panel flex items-start gap-3 px-4 py-3"
  class:border-exposed={denied}
  role={denied ? 'status' : 'alert'}
>
  {#if denied}
    <LockIcon class="text-exposed mt-0.5 size-4 shrink-0" />
  {:else if kind === 'auth'}
    <KeyIcon class="text-exposed mt-0.5 size-4 shrink-0" />
  {:else}
    <AlertIcon class="text-critical mt-0.5 size-4 shrink-0" />
  {/if}

  <div class="min-w-0 flex-1">
    <p class="silk">{denied ? 'not shared with this account' : 'could not be read'}</p>
    <p class="text-ink mt-1 text-sm">{message}</p>
  </div>

  <div class="flex shrink-0 items-center gap-1">
    {#if action}
      <Button variant="outline" size="sm" onclick={onAction}>{action}</Button>
    {/if}
    <Button variant="ghost" size="sm" onclick={onDismiss}>Dismiss</Button>
  </div>
</div>
