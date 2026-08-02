<script>
  /**
   * A trend line for a stat tile. One series, so no legend: the tile's own
   * label already says what is plotted.
   *
   * Deliberately axis-free and label-free — this is a shape cue that answers
   * "rising or falling?", not a chart you read values off. The tile's value
   * carries the number.
   */
  let {
    points = [],
    color = 'var(--trace-rx)',
    height = 28,
    /** Fills under the line at 10% — a wash, never a saturated block. */
    fill = true,
    label = '',
  } = $props();

  const WIDTH = 100;

  const path = $derived.by(() => {
    if (points.length < 2) return { line: '', area: '', last: null };

    const values = points.map((p) => Number(p) || 0);
    const peak = Math.max(...values, 1);

    // Scaling to the window's own peak rather than a fixed ceiling is what
    // makes a sparkline useful at every magnitude: idle traffic and a
    // saturated link both show their shape.
    const step = WIDTH / (values.length - 1);
    const coords = values.map((value, index) => {
      const x = index * step;
      const y = height - (value / peak) * (height - 2) - 1;
      return [x, y];
    });

    const line = coords.map(([x, y], i) => `${i === 0 ? 'M' : 'L'}${x.toFixed(2)},${y.toFixed(2)}`).join('');
    const area = `${line}L${WIDTH},${height}L0,${height}Z`;
    return { line, area, last: coords.at(-1) };
  });
</script>

<svg
  class="spark"
  viewBox="0 0 {WIDTH} {height}"
  preserveAspectRatio="none"
  role="img"
  aria-label={label || 'Recent trend'}
>
  {#if path.line}
    {#if fill}
      <path d={path.area} fill={color} opacity="0.1" />
    {/if}
    <path
      d={path.line}
      fill="none"
      stroke={color}
      stroke-width="2"
      stroke-linejoin="round"
      stroke-linecap="round"
      vector-effect="non-scaling-stroke"
    />
  {/if}
</svg>

<style>
  .spark {
    display: block;
    width: 100%;
    /* Explicit, because preserveAspectRatio="none" with height:auto sizes the
       trace from its width — in a fixed-height slot it grows straight out of
       the box and collides with whatever sits below it. */
    height: 100%;
    overflow: visible;
  }
</style>
