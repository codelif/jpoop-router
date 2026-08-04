<script>
  import { bitrate, clockTime } from '$lib/format.js';
  import { decimate, bucketsFor } from '$lib/decimate.js';

  /**
   * Live WAN throughput: download and upload against one shared axis.
   *
   * Both series are bits per second, so they belong on the same scale — a
   * second y-axis would invent a relationship between them that the data does
   * not contain. Upload on this link is roughly a tenth of download, and the
   * chart showing that honestly is the point.
   */
  let { points = [], height = 150 } = $props();

  const WIDTH = 1000;
  const PAD = { top: 12, right: 12, bottom: 20, left: 52 };

  let hover = $state(null);
  let svg;
  /** The rendered width, so the series is thinned to what can be seen. */
  let box = $state(0);

  // Fifteen minutes at a sample a second is 900 points, which is three per
  // pixel column on a phone. Thinning to the envelope draws the same picture
  // out of a third of the path data, and everything downstream — the hover
  // index included — works from this array so the two cannot disagree.
  const shown = $derived(
    decimate(points, bucketsFor(box), (p) =>
      Math.max(Number(p.rx_bps) || 0, Number(p.tx_bps) || 0),
    ),
  );

  const plot = $derived.by(() => {
    const width = WIDTH - PAD.left - PAD.right;
    const plotHeight = height - PAD.top - PAD.bottom;

    if (shown.length < 2) {
      return { empty: true, width, plotHeight };
    }

    const rx = shown.map((p) => Number(p.rx_bps) || 0);
    const tx = shown.map((p) => Number(p.tx_bps) || 0);

    // A floor on the ceiling keeps an idle link from rendering as violent
    // noise amplified from a handful of stray bytes.
    const peak = Math.max(...rx, ...tx, 64_000);
    const ceiling = niceCeiling(peak);

    const x = (i) => PAD.left + (i / (shown.length - 1)) * width;
    const y = (value) => PAD.top + plotHeight - (value / ceiling) * plotHeight;

    const line = (values) =>
      values.map((v, i) => `${i === 0 ? 'M' : 'L'}${x(i).toFixed(1)},${y(v).toFixed(1)}`).join('');
    const area = (values) =>
      `${line(values)}L${x(values.length - 1).toFixed(1)},${PAD.top + plotHeight}L${PAD.left},${PAD.top + plotHeight}Z`;

    return {
      empty: false,
      width,
      plotHeight,
      ceiling,
      x,
      y,
      rxLine: line(rx),
      rxArea: area(rx),
      txLine: line(tx),
      txArea: area(tx),
      // Four gridlines including zero: enough to read magnitude, few enough
      // to stay recessive.
      ticks: [0, 0.25, 0.5, 0.75, 1].map((fraction) => ({
        value: ceiling * fraction,
        y: PAD.top + plotHeight - fraction * plotHeight,
      })),
    };
  });

  /** Rounds a peak up to a clean 1/2/5 × 10ⁿ so axis labels read well. */
  function niceCeiling(value) {
    const magnitude = 10 ** Math.floor(Math.log10(value));
    const normalised = value / magnitude;
    const step = normalised <= 1 ? 1 : normalised <= 2 ? 2 : normalised <= 5 ? 5 : 10;
    return step * magnitude;
  }

  function onMove(event) {
    if (plot.empty || !svg) return;
    const rect = svg.getBoundingClientRect();
    const ratio = (event.clientX - rect.left) / rect.width;
    const index = Math.round(ratio * WIDTH - PAD.left) / (WIDTH - PAD.left - PAD.right);
    const i = Math.round(index * (shown.length - 1));
    if (i >= 0 && i < shown.length) hover = i;
  }
</script>

<div class="wrap" style:--plot-height={`${height}px`} bind:clientWidth={box}>
  <div class="legend">
    <span class="key"><i class="swatch-rx"></i>Download</span>
    <span class="key"><i class="swatch-tx"></i>Upload</span>
  </div>

  <svg
    bind:this={svg}
    viewBox="0 0 {WIDTH} {height}"
    preserveAspectRatio="none"
    role="img"
    aria-label="WAN throughput over the last fifteen minutes"
    onmousemove={onMove}
    onmouseleave={() => (hover = null)}
  >
    {#if plot.empty}
      <text x={WIDTH / 2} y={height / 2} class="empty" text-anchor="middle">
        Waiting for samples
      </text>
    {:else}
      {#each plot.ticks as tick}
        <line
          x1={PAD.left}
          x2={WIDTH - PAD.right}
          y1={tick.y}
          y2={tick.y}
          class="grid"
          vector-effect="non-scaling-stroke"
        />
        <text x={PAD.left - 8} y={tick.y + 3} class="tick" text-anchor="end">
          {bitrate(tick.value)}
        </text>
      {/each}

      <path d={plot.rxArea} fill="var(--trace-rx)" opacity="0.1" />
      <path d={plot.txArea} fill="var(--trace-tx)" opacity="0.1" />
      <path
        d={plot.rxLine}
        fill="none"
        stroke="var(--trace-rx)"
        stroke-width="2"
        stroke-linejoin="round"
        vector-effect="non-scaling-stroke"
      />
      <path
        d={plot.txLine}
        fill="none"
        stroke="var(--trace-tx)"
        stroke-width="2"
        stroke-linejoin="round"
        vector-effect="non-scaling-stroke"
      />

      {#if hover !== null && shown[hover]}
        <line
          x1={plot.x(hover)}
          x2={plot.x(hover)}
          y1={PAD.top}
          y2={PAD.top + plot.plotHeight}
          class="crosshair"
          vector-effect="non-scaling-stroke"
        />
        <!-- 2px surface ring keeps the markers legible where the two series
             cross each other. -->
        <circle
          cx={plot.x(hover)}
          cy={plot.y(shown[hover].rx_bps || 0)}
          r="4"
          fill="var(--trace-rx)"
          stroke="var(--panel)"
          stroke-width="2"
        />
        <circle
          cx={plot.x(hover)}
          cy={plot.y(shown[hover].tx_bps || 0)}
          r="4"
          fill="var(--trace-tx)"
          stroke="var(--panel)"
          stroke-width="2"
        />
      {/if}
    {/if}
  </svg>

  {#if hover !== null && shown[hover]}
    <div
      class="tip"
      style:left={`${((plot.x(hover) / WIDTH) * 100).toFixed(2)}%`}
      role="status"
    >
      <span class="tip-time tnum">{clockTime(shown[hover].at)}</span>
      <span class="tip-row">
        <i class="swatch-rx"></i>
        <span class="tnum">{bitrate(shown[hover].rx_bps || 0)}</span>
      </span>
      <span class="tip-row">
        <i class="swatch-tx"></i>
        <span class="tnum">{bitrate(shown[hover].tx_bps || 0)}</span>
      </span>
    </div>
  {/if}
</div>

<style>
  .wrap {
    position: relative;
  }

  svg {
    display: block;
    width: 100%;
    /* Fixed, not auto. preserveAspectRatio="none" means auto would scale the
       plot with its width, so a wide screen produced a tall chart that was
       mostly empty. */
    height: var(--plot-height);
  }

  .grid {
    stroke: var(--etch-soft);
    stroke-width: 1;
  }

  .crosshair {
    stroke: var(--etch-soft);
    stroke-width: 1;
  }

  .tick,
  .empty {
    fill: var(--ink-faint);
    font-size: 9px;
    font-family: var(--font-mono);
    font-family: inherit;
    font-variant-numeric: tabular-nums;
  }

  .empty {
    font-size: 11px;
  }

  .legend {
    display: flex;
    gap: 14px;
    margin-bottom: 6px;
  }

  .key {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    /* Legend text wears an ink token; the swatch beside it carries identity. */
    color: var(--ink-faint);
    font-size: 11px;
  }

  /* Swatches carry their colour through a class rather than a style
     attribute: the console's CSP sets `style-src 'self'` with no
     'unsafe-inline', which blocks inline style attributes outright. */
  .key i,
  .tip-row i {
    width: 8px;
    height: 8px;
    border-radius: 2px;
    display: inline-block;
    flex: none;
  }

  .swatch-rx {
    background: var(--trace-rx);
  }

  .swatch-tx {
    background: var(--trace-tx);
  }

  .tip {
    position: absolute;
    top: 8px;
    transform: translateX(-50%);
    background: var(--popover);
    border: 1px solid var(--etch-soft);
    border-radius: var(--radius-md);
    padding: 6px 8px;
    display: grid;
    gap: 3px;
    pointer-events: none;
    font-size: 11px;
    white-space: nowrap;
    z-index: 2;
  }

  .tip-time {
    color: var(--ink-faint);
    font-size: 10px;
  }

  .tip-row {
    display: flex;
    align-items: center;
    gap: 6px;
    color: var(--ink);
  }
</style>
