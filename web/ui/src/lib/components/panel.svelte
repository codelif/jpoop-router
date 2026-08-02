<script>
  import { cn } from '$lib/utils.js';

  /**
   * An etched region of the instrument case.
   *
   * Deliberately not shadcn's Card: no shadow, 3px radius, and the title is a
   * silkscreened label above a hairline rather than a heading inside a box.
   * Cards float; panels are part of the case.
   */
  let { label = '', note = '', actions, children, class: className, bleed = false } = $props();
</script>

<section class={cn('panel flex min-w-0 flex-col', className)}>
  {#if label || actions}
    <header class="flex items-baseline justify-between gap-3 border-b px-4 py-2.5">
      <div class="flex min-w-0 items-baseline gap-2.5">
        <h2 class="silk">{label}</h2>
        {#if note}<span class="text-ink-faint truncate text-[11px]">{note}</span>{/if}
      </div>
      {#if actions}<div class="flex flex-none items-center gap-1">{@render actions()}</div>{/if}
    </header>
  {/if}
  <div class={cn('min-w-0 flex-1', bleed ? '' : 'px-4 py-3.5')}>
    {@render children?.()}
  </div>
</section>
