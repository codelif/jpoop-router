<script>
  import * as Card from '$lib/components/ui/card/index.js';
  import Sparkline from '$lib/components/sparkline.svelte';
  import { cn } from '$lib/utils.js';

  let {
    label,
    value,
    unit = '',
    detail = '',
    status = '',
    trend = null,
    trendColor = 'var(--chart-1)',
  } = $props();

  const tone = $derived(
    status === 'good'
      ? 'text-good'
      : status === 'warning'
        ? 'text-warning'
        : status === 'serious'
          ? 'text-serious'
          : status === 'critical'
            ? 'text-critical'
            : '',
  );
</script>

<Card.Root class="gap-0 py-4">
  <Card.Header class="px-4">
    <Card.Description class="text-xs font-medium tracking-wide uppercase">
      {label}
    </Card.Description>
  </Card.Header>
  <Card.Content class="px-4">
    <div class={cn('flex items-baseline gap-1.5 text-3xl font-semibold tracking-tight', tone)}>
      <span class="tnum">{value}</span>
      {#if unit}<span class="text-muted-foreground text-base font-normal">{unit}</span>{/if}
    </div>

    {#if trend}
      <div class="mt-2 h-6">
        <Sparkline points={trend} color={trendColor} />
      </div>
    {/if}

    {#if detail}
      <p class="text-muted-foreground mt-2 truncate text-xs" title={detail}>{detail}</p>
    {/if}
  </Card.Content>
</Card.Root>
