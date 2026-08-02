<script>
  /**
   * The heading block every view opens with. Previously each view re-declared
   * its own `.page-head` and `h1` at slightly different sizes.
   */
  let { title, description = '', actions, children } = $props();
</script>

<header class="mb-6 flex flex-wrap items-start justify-between gap-4">
  <div class="min-w-0">
    <h1 class="text-2xl font-semibold tracking-tight">{title}</h1>
    {#if description}
      <p class="text-muted-foreground mt-1 max-w-[66ch] text-sm">{description}</p>
    {/if}
    {@render children?.()}
  </div>
  {#if actions}
    <div class="flex flex-none items-center gap-2">{@render actions()}</div>
  {/if}
</header>
