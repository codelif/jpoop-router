<script>
  import { bitrate } from '$lib/format.js';
  import { decimate, bucketsFor } from '$lib/decimate.js';

  /**
   * Long-range throughput from the one-minute rollups.
   *
   * Same discipline as the live chart: download and upload share one axis,
   * because both are bits per second and a second axis would invent a
   * relationship the data does not contain.
   *
   * Unlike the live chart this one spans days, so the x-axis is labelled — at
   * a fortnight's width "somewhere along here" is not good enough to act on.
   */
  let { samples = [], height = 240 } = $props();

  const WIDTH = 1000;
  const PAD = { top: 12, right: 12, bottom: 24, left: 56 };

  let hover = $state(null);
  let svg;
  /** The rendered width, so the series is thinned to what can be seen. */
  let box = $state(0);

  // A fortnight of one-minute rollups is twenty thousand samples, and the
  // widest this chart is ever drawn is about nine hundred pixels — sixty
  // samples a column, fifty-nine of them painted over. Thinning to the
  // envelope is the same picture for a fraction of the path data. Everything
  // below indexes this array, hover included, so they cannot disagree.
  const shown = $derived(
    decimate(samples, bucketsFor(box), (s) =>
      Math.max(Number(s.rx_bps) || 0, Number(s.tx_bps) || 0),
    ),
  );

  const plot = $derived.by(() => {
    const width = WIDTH - PAD.left - PAD.right;
    const plotHeight = height - PAD.top - PAD.bottom;
    if (shown.length < 2) return { empty: true, width, plotHeight };

    const rx = shown.map((s) => Number(s.rx_bps) || 0);
    const tx = shown.map((s) => Number(s.tx_bps) || 0);
    const peak = Math.max(...rx, ...tx, 64_000);
    const ceiling = niceCeiling(peak);

    const first = shown[0].at;
    const last = shown.at(-1).at;
    const span = Math.max(1, last - first);

    const x = (i) => PAD.left + ((shown[i].at - first) / span) * width;
    const y = (value) => PAD.top + plotHeight - (value / ceiling) * plotHeight;

    const line = (values) =>
      values
        .map((v, i) => `${i === 0 ? 'M' : 'L'}${x(i).toFixed(1)},${y(v).toFixed(1)}`)
        .join('');
    const area = (values) =>
      `${line(values)}L${x(values.length - 1).toFixed(1)},${PAD.top + plotHeight}L${PAD.left},${
        PAD.top + plotHeight
      }Z`;

    // Six labels across, whatever the range: enough to place a spike, few
    // enough not to collide at a fortnight's width. The outermost two are
    // anchored inward so they do not run off the edge of the viewBox.
    const times = [0, 0.2, 0.4, 0.6, 0.8, 1].map((f) => ({
      at: first + span * f,
      x: PAD.left + f * width,
      anchor: f === 0 ? 'start' : f === 1 ? 'end' : 'middle',
    }));

    return {
      empty: false,
      width,
      plotHeight,
      ceiling,
      x,
      y,
      first,
      span,
      rxLine: line(rx),
      rxArea: area(rx),
      txLine: line(tx),
      txArea: area(tx),
      ticks: [0, 0.25, 0.5, 0.75, 1].map((f) => ({
        value: ceiling * f,
        y: PAD.top + plotHeight - f * plotHeight,
      })),
      times,
    };
  });

  /** Rounds a peak up to a clean 1/2/5 × 10ⁿ so axis labels read well. */
  function niceCeiling(value) {
    const magnitude = 10 ** Math.floor(Math.log10(value));
    const normalised = value / magnitude;
    const step = normalised <= 1 ? 1 : normalised <= 2 ? 2 : normalised <= 5 ? 5 : 10;
    return step * magnitude;
  }

  const dayFormat = new Intl.DateTimeFormat(undefined, {
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
  });

  function onMove(event) {
    if (plot.empty || !svg) return;
    const box = svg.getBoundingClientRect();
    const ratio = (event.clientX - box.left) / box.width;
    const target = plot.first + plot.span * ((ratio * WIDTH - PAD.left) / plot.width);
    // Nearest by time, not by index: the rollups have gaps wherever the
    // router was off, and an index walk would silently misattribute them.
    let best = 0;
    let bestGap = Infinity;
    for (let i = 0; i < shown.length; i += 1) {
      const gap = Math.abs(shown[i].at - target);
      if (gap < bestGap) {
        bestGap = gap;
        best = i;
      }
    }
    hover = best;
  }
</script>

<div class="relative" style:--plot-height={`${height}px`} bind:clientWidth={box}>
  <div class="mb-2 flex gap-4 text-xs">
    <span class="text-muted-foreground inline-flex items-center gap-1.5">
      <i class="swatch-rx"></i>Download
    </span>
    <span class="text-muted-foreground inline-flex items-center gap-1.5">
      <i class="swatch-tx"></i>Upload
    </span>
  </div>

  <svg
    bind:this={svg}
    viewBox="0 0 {WIDTH} {height}"
    preserveAspectRatio="none"
    role="img"
    aria-label="Throughput over the selected range"
    onmousemove={onMove}
    onmouseleave={() => (hover = null)}
  >
    {#if plot.empty}
      <text x={WIDTH / 2} y={height / 2} class="empty" text-anchor="middle">
        Waiting for samples
      </text>
    {:else}
      {#each plot.ticks as tick (tick.y)}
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

      {#each plot.times as time (time.x)}
        <text x={time.x} y={height - 6} class="tick" text-anchor={time.anchor}>
          {dayFormat.format(new Date(time.at * 1000))}
        </text>
      {/each}

      <path d={plot.rxArea} fill="var(--trace-rx)" opacity="0.1" />
      <path d={plot.txArea} fill="var(--trace-tx)" opacity="0.1" />
      <path
        d={plot.rxLine}
        fill="none"
        stroke="var(--trace-rx)"
        stroke-width="1.5"
        stroke-linejoin="round"
        vector-effect="non-scaling-stroke"
      />
      <path
        d={plot.txLine}
        fill="none"
        stroke="var(--trace-tx)"
        stroke-width="1.5"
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
      {/if}
    {/if}
  </svg>

  {#if hover !== null && shown[hover]}
    <div
      class="bg-popover text-popover-foreground pointer-events-none absolute top-8 z-10 grid gap-1 rounded-md border p-2 text-xs whitespace-nowrap"
      style:left={`${((plot.x(hover) / WIDTH) * 100).toFixed(2)}%`}
      style:transform="translateX(-50%)"
      role="status"
    >
      <span class="text-muted-foreground tnum">
        {dayFormat.format(new Date(shown[hover].at * 1000))}
      </span>
      <span class="flex items-center gap-1.5">
        <i class="swatch-rx"></i>
        <span class="tnum">{bitrate(shown[hover].rx_bps || 0)}</span>
      </span>
      <span class="flex items-center gap-1.5">
        <i class="swatch-tx"></i>
        <span class="tnum">{bitrate(shown[hover].tx_bps || 0)}</span>
      </span>
    </div>
  {/if}
</div>

<style>
  svg {
    display: block;
    width: 100%;
    height: var(--plot-height);
  }

  .grid {
    stroke: var(--etch-soft);
    stroke-width: 1;
  }

  .crosshair {
    stroke: var(--ink-faint);
    stroke-width: 1;
  }

  .tick,
  .empty {
    fill: var(--ink-faint);
    font-size: 9px;
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
  }

  .empty {
    font-size: 11px;
  }

  /* Colour through a class, not a style attribute: the console's CSP sets
     `style-src 'self'` with no 'unsafe-inline'. */
  i {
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
</style>
