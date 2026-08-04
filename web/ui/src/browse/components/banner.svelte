<script>
  /**
   * A state the page is in, as opposed to something that just happened.
   *
   * The split with the toast is the whole point of this component existing.
   * "This host wants your credentials", "the file server is not answering",
   * "today's budget is spent" — none of those pass on their own, and a message
   * that auto-dismisses would leave the page looking merely empty. They stay
   * until the thing they describe changes.
   *
   * A refused folder is the opposite: it is an answer to a click, the row keeps
   * a lock to remember it by, and repainting the page around it was the bug
   * this split was written to fix. That one is a toast.
   */
  import { Button } from '$lib/components/ui/button/index.js';
  import KeyIcon from '@lucide/svelte/icons/key-round';
  import AlertIcon from '@lucide/svelte/icons/triangle-alert';

  let { kind = 'error', message = '', action = null, onAction, onDismiss } = $props();

  const auth = $derived(kind === 'auth');
</script>

<div
  class="panel mb-3 flex items-start gap-3 px-4 py-3"
  class:border-exposed={auth}
  role={auth ? 'status' : 'alert'}
>
  {#if auth}
    <KeyIcon class="text-exposed mt-0.5 size-4 shrink-0" />
  {:else}
    <AlertIcon class="text-critical mt-0.5 size-4 shrink-0" />
  {/if}

  <div class="min-w-0 flex-1">
    <p class="silk">{auth ? 'sign-in needed' : 'could not be read'}</p>
    <p class="text-ink mt-1 text-[12.5px]">{message}</p>
  </div>

  <div class="flex shrink-0 items-center gap-1">
    {#if action}
      <Button variant="outline" size="sm" class="h-7" onclick={onAction}>{action}</Button>
    {/if}
    <Button variant="ghost" size="sm" class="h-7" onclick={onDismiss}>Dismiss</Button>
  </div>
</div>
