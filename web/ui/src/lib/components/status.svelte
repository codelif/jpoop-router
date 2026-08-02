<script>
  import { cn } from '$lib/utils.js';

  /**
   * A state indicator: a coloured dot *and* a text label, never colour alone.
   *
   * Deliberately not a Badge. The pairing is the accessibility rule this
   * console follows, and the forced-colors branch below keeps the dots
   * distinguishable when the user's palette replaces ours entirely.
   */
  let { status = 'muted', label = '', title = '', class: className } = $props();
</script>

<span class={cn('inline-flex items-center gap-2 text-sm', className)} {title}>
  <span class="dot" data-status={status} aria-hidden="true"></span>
  {#if label}<span>{label}</span>{/if}
</span>

<style>
  .dot {
    width: 0.5rem;
    height: 0.5rem;
    flex: none;
    border-radius: 9999px;
    background: var(--muted-foreground);
  }

  .dot[data-status='good'] {
    background: var(--good);
  }

  .dot[data-status='warning'] {
    background: var(--warning);
  }

  .dot[data-status='serious'] {
    background: var(--serious);
  }

  .dot[data-status='critical'] {
    background: var(--critical);
  }

  /* When the user's own palette replaces ours, colour carries nothing. Fall
     back to shape so the states stay distinguishable. */
  @media (forced-colors: active) {
    .dot {
      background: none;
      border: 1px solid currentColor;
    }

    .dot[data-status='good'] {
      background: currentColor;
    }

    .dot[data-status='warning'],
    .dot[data-status='serious'] {
      border-style: dashed;
    }

    .dot[data-status='critical'] {
      border-width: 2px;
    }
  }
</style>
