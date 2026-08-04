<script>
  import Sparkline from '$lib/components/sparkline.svelte';
  import { cn } from '$lib/utils.js';

  /**
   * One measurement, as it would be printed on a panel: silkscreened label,
   * the value in mono, a unit set smaller beside it.
   *
   * No card, no border of its own — gauges sit in a row separated by hairlines,
   * the way a bank of meters shares a faceplate.
   */
  let {
    label,
    value,
    unit = '',
    note = '',
    status = '',
    trend = null,
    trendColor = 'var(--trace-rx)',
  } = $props();

  const tone = $derived(
    status === 'good'
      ? 'text-good'
      : status === 'warning'
        ? 'text-warning'
        : status === 'critical'
          ? 'text-critical'
          : 'text-ink',
  );
</script>

<!-- Opaque, because the bank it sits in draws its hairlines with a 1 px grid
     gap over an etched background. A transparent gauge would let that
     background through and turn every tile the colour of the rule. -->
<div class="bg-panel flex min-w-0 flex-col gap-1 px-4 py-3">
  <span class="silk">{label}</span>
  <div class="flex items-baseline gap-1.5">
    <span class={cn('readout-lg truncate', tone)}>{value}</span>
    {#if unit}<span class="text-ink-faint readout text-[11px]">{unit}</span>{/if}
  </div>
  {#if trend}
    <div class="h-6 opacity-90">
      <Sparkline points={trend} color={trendColor} height={24} />
    </div>
  {/if}
  {#if note}
    <span class="text-ink-faint truncate text-[11px]" title={note}>{note}</span>
  {/if}
</div>
