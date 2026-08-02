<script>
  import { cn } from '$lib/utils.js';

  /**
   * Label/value rows, previously re-declared as a <dl> in three views.
   *
   * `rows` is a list of [term, value, variant?] triples, where variant is
   * 'tnum' for figures that should align or 'mono' for identifiers.
   */
  let { rows = [], extra } = $props();
</script>

<dl class="divide-y">
  {#each rows as [term, value, variant] (term)}
    <div class="flex items-center justify-between gap-4 py-2">
      <dt class="text-muted-foreground flex-none text-sm">{term}</dt>
      <dd
        class={cn(
          'min-w-0 truncate text-right text-sm',
          variant === 'tnum' && 'tnum',
          variant === 'mono' && 'font-mono text-xs',
        )}
        title={value}
      >
        {value}
      </dd>
    </div>
  {/each}
  {@render extra?.()}
</dl>
