<script>
  /**
   * A view's opening block.
   *
   * The section name already sits in the top strip, so this does not repeat it
   * as a heading — it carries the one line of orientation the view needs and
   * the controls that act on the whole view.
   */
  let { title, description = '', actions, children } = $props();
</script>

<header class="mb-4 flex flex-wrap items-start justify-between gap-3">
  <div class="min-w-0">
    {#if description}
      <p class="text-ink-dim max-w-[70ch] text-[12.5px]">{description}</p>
    {/if}
    {@render children?.()}
  </div>
  {#if actions}
    <div class="flex flex-none items-center gap-2">{@render actions()}</div>
  {/if}
</header>
