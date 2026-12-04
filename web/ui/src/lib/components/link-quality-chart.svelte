<script>
  /**
   * Uplink quality over a window: signal, gateway round trip and gateway loss
   * as three strips on one time axis, with outages shaded through all three.
   *
   * Three strips and not one chart, because dBm, milliseconds and percent
   * share no scale. The shared x and crosshair are what tie them together:
   * the question is always "what did the radio look like when this dropped".
   */
  let { minutes = [], outages = [], since = 0, until = 0, bucket = 60 } = $props();

  const WIDTH = 1000;
  // text lives in html around the svg, never inside it: the svg stretches to
  // any width, and stretched text is unreadable on a phone
  const LEFT = 4;
  const RIGHT = 4;
  // each strip gets a title row above it, so names never sit on the data
  const TITLE = 16;
  const STRIP = 62;
  const GAP = 10;
  const ROW = TITLE + STRIP + GAP;
  const HEIGHT = ROW * 3 - GAP;

  const strips = [
    { key: 'signal', label: 'Signal', top: TITLE, color: 'trace-signal' },
    { key: 'rtt', label: 'Gateway round trip', top: ROW + TITLE, color: 'trace-rtt' },
    { key: 'loss', label: 'Gateway loss', top: ROW * 2 + TITLE, color: 'trace-loss' },
  ];

  let svg;
  let hover = $state(null);

  const lossOf = (m) => (m.gw_sent > 0 ? (100 * m.gw_lost) / m.gw_sent : null);

  const plot = $derived.by(() => {
    const start = since;
    const end = Math.max(until, start + 60);
    const width = WIDTH - LEFT - RIGHT;
    const x = (at) => LEFT + ((at - start) / (end - start)) * width;

    const signals = minutes.map((m) => m.signal_avg).filter((v) => v);
    const sigLow = Math.min(-90, ...signals.map((v) => v - 2));
    const sigHigh = Math.max(-50, ...signals.map((v) => v + 2));
    const rtts = minutes.map((m) => (m.gw_rtt_avg_us ?? 0) / 1000).filter((v) => v > 0);
    const rttCeil = nice(Math.max(10, ...rtts));
    const losses = minutes.map(lossOf).filter((v) => v !== null);
    const lossCeil = nice(Math.max(5, ...losses));

    const scale = (strip, value, low, high) =>
      strip.top + STRIP - ((value - low) / (high - low)) * STRIP;

    // a line breaks wherever the router recorded nothing, rather than drawing
    // a confident straight line across a gap it knows nothing about
    const path = (strip, pick, low, high) => {
      let d = '';
      let prev = null;
      for (const m of minutes) {
        const v = pick(m);
        if (!v) {
          prev = null;
          continue;
        }
        const joined = prev !== null && m.at - prev <= bucket * 1.5;
        d += `${joined ? 'L' : 'M'}${x(m.at).toFixed(1)},${scale(strip, v, low, high).toFixed(1)}`;
        prev = m.at;
      }
      return d;
    };

    const barWidth = Math.max(1.5, (bucket / (end - start)) * width - 1);
    const lossBars = minutes
      .filter((m) => m.gw_lost > 0 && m.gw_sent > 0)
      .map((m) => {
        const y = scale(strips[2], Math.min(lossOf(m), lossCeil), 0, lossCeil);
        return {
          at: m.at,
          x: x(m.at),
          y,
          h: strips[2].top + STRIP - y,
        };
      });

    const bands = outages
      .map((o) => {
        const from = Math.max(o.started_at / 1000, start);
        const to = Math.min((o.ended_at || Date.now()) / 1000, end);
        return { ...o, x: x(from), w: Math.max(2, x(to) - x(from)) };
      })
      .filter((b) => b.w > 0);

    const short = end - start <= 26 * 3600;
    const times = [0, 0.25, 0.5, 0.75, 1].map((f) => start + (end - start) * f);

    return {
      start,
      end,
      width,
      x,
      short,
      times,
      bands,
      barWidth,
      lossBars,
      signal: path(strips[0], (m) => m.signal_avg, sigLow, sigHigh),
      rtt: path(strips[1], (m) => (m.gw_rtt_avg_us ?? 0) / 1000, 0, rttCeil),
      ranges: [`${sigLow} to ${sigHigh} dBm`, `0 to ${rttCeil} ms`, `0 to ${lossCeil}%`],
    };
  });

  function nice(value) {
    const magnitude = 10 ** Math.floor(Math.log10(value));
    const n = value / magnitude;
    return (n <= 1 ? 1 : n <= 2 ? 2 : n <= 5 ? 5 : 10) * magnitude;
  }

  const clock = new Intl.DateTimeFormat(undefined, { hour: '2-digit', minute: '2-digit' });
  const day = new Intl.DateTimeFormat(undefined, {
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
  });
  const stamp = (seconds, short) => (short ? clock : day).format(new Date(seconds * 1000));

  function onMove(event) {
    if (!svg || minutes.length === 0) return;
    const box = svg.getBoundingClientRect();
    const target =
      plot.start +
      (((event.clientX - box.left) / box.width) * WIDTH - LEFT) / plot.width * (plot.end - plot.start);
    let best = null;
    let gap = Infinity;
    for (const m of minutes) {
      const d = Math.abs(m.at - target);
      if (d < gap) {
        gap = d;
        best = m;
      }
    }
    // nothing recorded near the pointer is an answer too
    hover = best && gap <= bucket * 1.5 ? best : { at: target, empty: true };
  }

  const hoverOutages = $derived(
    hover
      ? outages.filter(
          (o) =>
            o.started_at / 1000 <= hover.at + bucket &&
            (o.ended_at ? o.ended_at / 1000 : Date.now() / 1000) >= hover.at,
        )
      : [],
  );
</script>

<div class="relative" style:--chart-height={`${HEIGHT}px`} style:--chart-row={`${ROW}px`}>
  <svg
    bind:this={svg}
    viewBox="0 0 {WIDTH} {HEIGHT}"
    preserveAspectRatio="none"
    role="img"
    aria-label="Uplink signal, gateway round trip and gateway loss over the selected window"
    onmousemove={onMove}
    onmouseleave={() => (hover = null)}
  >
    {#each plot.bands as band (band.id)}
      <rect
        x={band.x}
        y={0}
        width={band.w}
        height={HEIGHT}
        class="outage"
      />
    {/each}

    {#each strips as strip (strip.key)}
      <line
        x1={LEFT}
        x2={WIDTH - RIGHT}
        y1={strip.top + STRIP}
        y2={strip.top + STRIP}
        class="grid"
        vector-effect="non-scaling-stroke"
      />
      <line
        x1={LEFT}
        x2={WIDTH - RIGHT}
        y1={strip.top}
        y2={strip.top}
        class="grid faint"
        vector-effect="non-scaling-stroke"
      />
    {/each}

    <path d={plot.signal} class="line trace-signal" vector-effect="non-scaling-stroke" />
    <path d={plot.rtt} class="line trace-rtt" vector-effect="non-scaling-stroke" />
    {#each plot.lossBars as bar (bar.at)}
      <rect x={bar.x} y={bar.y} width={plot.barWidth} height={bar.h} rx="1" class="trace-loss" />
    {/each}

    {#if hover}
      <line
        x1={plot.x(hover.at)}
        x2={plot.x(hover.at)}
        y1={0}
        y2={HEIGHT}
        class="crosshair"
        vector-effect="non-scaling-stroke"
      />
    {/if}
  </svg>

  <div class="strip-names pointer-events-none" aria-hidden="true">
    {#each strips as strip, i (strip.key)}
      <span class="text-muted-foreground inline-flex items-center gap-1.5 text-xs">
        <i class={strip.color}></i>{strip.label}
        <span class="tick-text">{plot.ranges[i]}</span>
      </span>
    {/each}
  </div>

  <div class="tick-text mt-1 flex justify-between" aria-hidden="true">
    {#each plot.times as time, i (i)}
      <span class:hide-narrow={i % 2 === 1}>{stamp(time, plot.short)}</span>
    {/each}
  </div>

  {#if hover}
    <div
      class="bg-popover text-popover-foreground pointer-events-none absolute top-2 z-10 grid gap-1 rounded-md border p-2 text-xs whitespace-nowrap"
      style:left={`${Math.min(85, Math.max(15, (plot.x(hover.at) / WIDTH) * 100)).toFixed(2)}%`}
      style:transform="translateX(-50%)"
      role="status"
    >
      <span class="text-muted-foreground tnum">{stamp(hover.at, false)}</span>
      {#if hover.empty}
        <span class="text-muted-foreground">Nothing recorded</span>
      {:else}
        <span class="tnum">
          Signal {hover.signal_avg ?? '—'} dBm{hover.signal_min ? `, worst ${hover.signal_min}` : ''}
        </span>
        <span class="tnum">
          RTT {hover.gw_rtt_avg_us ? `${(hover.gw_rtt_avg_us / 1000).toFixed(1)} ms` : '—'}{hover.gw_rtt_max_us
            ? `, max ${(hover.gw_rtt_max_us / 1000).toFixed(1)}`
            : ''}
        </span>
        <span class="tnum">
          Loss {hover.gw_sent ? `${hover.gw_lost}/${hover.gw_sent}` : '—'}
          {#if hover.not_ready_s}· no route {hover.not_ready_s}s{/if}
        </span>
      {/if}
      {#each hoverOutages as outage (outage.id)}
        <span class="outage-note">Outage: {outage.kind}{outage.cause ? `, ${outage.cause}` : ''}</span>
      {/each}
    </div>
  {/if}
</div>

<style>
  svg {
    display: block;
    width: 100%;
    height: var(--chart-height);
  }

  .strip-names {
    position: absolute;
    top: 0;
    left: 0;
    display: grid;
    grid-template-rows: repeat(3, var(--chart-row));
    align-items: start;
    padding-left: 4px;
    line-height: 1;
  }

  .grid {
    stroke: var(--etch-soft);
    stroke-width: 1;
  }

  .grid.faint {
    stroke-dasharray: 2 4;
  }

  .crosshair {
    stroke: var(--ink-faint);
    stroke-width: 1;
  }

  .outage {
    fill: var(--critical);
    opacity: 0.14;
  }

  .outage-note {
    color: var(--critical);
  }

  .line {
    fill: none;
    stroke-width: 1.5;
    stroke-linejoin: round;
  }

  path.trace-signal {
    stroke: var(--chart-5);
  }

  path.trace-rtt {
    stroke: var(--chart-3);
  }

  rect.trace-loss {
    fill: var(--chart-4);
  }

  .tick-text {
    color: var(--ink-faint);
    font-size: 10px;
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
  }

  @media (max-width: 640px) {
    .hide-narrow {
      display: none;
    }
  }

  i {
    width: 8px;
    height: 8px;
    border-radius: 2px;
    display: inline-block;
    flex: none;
  }

  i.trace-signal {
    background: var(--chart-5);
  }

  i.trace-rtt {
    background: var(--chart-3);
  }

  i.trace-loss {
    background: var(--chart-4);
  }
</style>
