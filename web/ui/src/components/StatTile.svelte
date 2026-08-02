<script>
  import Sparkline from './Sparkline.svelte';

  /**
   * A compact figure. The value is the chart — a one-bar bar chart would say
   * the same thing with more ink.
   */
  let {
    label,
    value,
    unit = '',
    detail = '',
    status = '',
    trend = null,
    trendColor = 'var(--series-1)',
  } = $props();
</script>

<div class="tile">
  <div class="label">{label}</div>
  <div class="value">
    <!-- Proportional figures: tabular spacing makes a number like 121 look
         loose at display size. Tables get tabular-nums instead. -->
    <span class="number" class:status={status} data-status={status}>{value}</span>
    {#if unit}<span class="unit">{unit}</span>{/if}
  </div>
  {#if trend && trend.length > 1}
    <div class="trend">
      <Sparkline points={trend} color={trendColor} height={22} label={`${label} trend`} />
    </div>
  {/if}
  {#if detail}
    <div class="detail">{detail}</div>
  {/if}
</div>

<style>
  .tile {
    background: var(--surface-1);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    padding: 12px 14px;
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
  }

  .label {
    color: var(--ink-3);
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.06em;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .value {
    display: flex;
    align-items: baseline;
    gap: 4px;
    min-width: 0;
  }

  .number {
    font-size: 22px;
    font-weight: 600;
    letter-spacing: -0.02em;
    color: var(--ink-1);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .number[data-status='good'] {
    color: var(--good);
  }
  .number[data-status='warning'] {
    color: var(--warning);
  }
  .number[data-status='serious'] {
    color: var(--serious);
  }
  .number[data-status='critical'] {
    color: var(--critical);
  }

  .unit {
    color: var(--ink-3);
    font-size: 11px;
    flex: none;
  }

  .trend {
    margin: 4px 0 2px;
  }

  .detail {
    color: var(--ink-3);
    font-size: 11px;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
</style>
