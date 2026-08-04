<script>
  import { bitrate } from '$lib/format.js';

  /**
   * The path a packet actually takes, drawn.
   *
   * This is the console's one question — is the router winning? — answered
   * before any number is read. Traffic leaves the LAN, crosses the router, and
   * either goes through the tunnel or straight out to a campus network that
   * can see it. The stage that is currently carrying traffic is lit; the one
   * that has dropped out is struck through.
   *
   * Teal is inside the tunnel, amber is outside it. When the tunnel fails open
   * the whole chain warms, which is legible from across the room.
   */
  let { snapshot } = $props();

  const health = $derived(snapshot.health ?? {});
  const uplink = $derived(snapshot.uplink ?? {});
  const router = $derived(snapshot.router ?? {});
  const clients = $derived(snapshot.clients ?? []);

  const tunnelled = $derived(health.effective_mode === 'tunnelled');
  const failedOpen = $derived(
    health.requested_mode === 'xray' && health.effective_mode === 'native',
  );
  const online = $derived(clients.filter((c) => c.online).length);
  const rate = $derived((health.rx_bps ?? 0) + (health.tx_bps ?? 0));

  // The flow animation's period is keyed to throughput, so the chain visibly
  // speeds up under load. Clamped at both ends: a still line reads as broken,
  // and past a few Mbps the eye cannot tell the difference anyway.
  const period = $derived(
    rate < 8_000 ? null : `${Math.max(0.45, Math.min(3.2, 2_400_000 / rate / 1000)).toFixed(2)}s`,
  );
</script>

<section
  class="panel relative overflow-hidden px-4 py-5 sm:px-6"
  data-exposed={tunnelled ? undefined : 'true'}
  aria-label="Egress path"
>
  <!-- The state is carried by the panel itself: a lit edge along the top and a
       wash beneath it, so the answer arrives before any label is read. -->
  <div class="edge" aria-hidden="true"></div>
  <div class="wash" aria-hidden="true"></div>

  <div class="chain relative flex flex-col gap-1 lg:flex-row lg:items-stretch lg:gap-0">
    <!-- LAN -->
    <div class="stage">
      <span class="silk">LAN</span>
      <span class="readout-lg value mt-1">{online}</span>
      <span class="text-ink-faint block text-[11px]">
        {online === 1 ? 'device online' : 'devices online'}
      </span>
    </div>

    <div class="link" class:flowing={period !== null} style:--period={period ?? '0s'}>
      <span class="link-label readout">{bitrate(rate)}</span>
    </div>

    <!-- Router -->
    <div class="stage">
      <span class="silk">ROUTER</span>
      <span class="readout-lg value mt-1">{router.hostname || 'router'}</span>
      <span class="text-ink-faint block text-[11px]">{router.site || '—'}</span>
    </div>

    <div class="link" class:flowing={period !== null} style:--period={period ?? '0s'}>
      <span class="link-label silk">{tunnelled ? 'TUNNELLED' : 'DIRECT'}</span>
    </div>

    <!-- Egress -->
    <div class="stage">
      <span class="silk">EGRESS</span>
      <span class="readout-lg value mt-1" class:struck={failedOpen}>
        {tunnelled ? 'xray' : 'direct'}
      </span>
      <span class="text-ink-faint block text-[11px]">
        {health.tunnel_egress || 'no tunnel egress'}
      </span>
    </div>

    <div class="link" class:flowing={period !== null} style:--period={period ?? '0s'}>
      <span class="link-label readout">
        {health.tunnel_latency_us ? `${(health.tunnel_latency_us / 1000).toFixed(0)} ms` : ''}
      </span>
    </div>

    <!-- Campus -->
    <div class="stage">
      <span class="silk">CAMPUS</span>
      <span class="readout-lg value mt-1">{uplink.ssid || '—'}</span>
      <span class="text-ink-faint block text-[11px]">
        {uplink.signal_dbm ? `${uplink.signal_dbm} dBm · ch ${uplink.channel ?? '?'}` : 'not associated'}
      </span>
    </div>
  </div>

  {#if failedOpen}
    <p class="text-exposed relative mt-4 border-t pt-3 text-[12px]" style:border-color="var(--etch-soft)">
      The tunnel stopped carrying traffic, so clients were failed open. They still
      reach the internet, so campus can see what they send.
    </p>
  {/if}
</section>

<style>
  .edge {
    position: absolute;
    top: 0;
    left: 0;
    right: 0;
    height: 2px;
    background: var(--protected);
    box-shadow: 0 0 12px color-mix(in oklab, var(--protected) 55%, transparent);
    transition: background 500ms ease;
  }

  [data-exposed] .edge {
    background: var(--exposed);
    box-shadow: 0 0 12px color-mix(in oklab, var(--exposed) 55%, transparent);
  }

  .wash {
    position: absolute;
    inset: 0;
    pointer-events: none;
    background: linear-gradient(
      175deg,
      color-mix(in oklab, var(--protected) 13%, transparent),
      transparent 55%
    );
    transition: background 500ms ease;
  }

  [data-exposed] .wash {
    background: linear-gradient(
      175deg,
      color-mix(in oklab, var(--exposed) 15%, transparent),
      transparent 55%
    );
  }

  .stage {
    flex: 0 0 auto;
    min-width: 0;
  }

  /* Fixed line boxes so the connector can be aligned to the value row by
     arithmetic rather than by eye: label 14 + the 4px gap under it puts the
     value's box at 18, and its own 23px centres the run at 29.5 from the top. */
  .stage :global(.silk) {
    display: block;
    line-height: 14px;
  }

  .value {
    display: block;
    line-height: 23px;
  }

  /*
   * Grid, not flex. A fixed stage width plus a capped link left the runs
   * sitting wherever the leftover space happened to fall; equal 1fr tracks
   * make every gap the same and centre each run inside its own.
   */
  @media (min-width: 1024px) {
    .chain {
      display: grid;
      grid-template-columns: auto 1fr auto 1fr auto 1fr auto;
      align-items: start;
    }

    .stage {
      width: auto;
    }

    .link {
      /* Aligned to the values, not to the middle of the block — centred on the
         row it spans, the run cut straight through the stage names. */
      margin-top: 18px;
      height: 23px;
      max-width: none;
    }
  }

  /*
   * The connector is two segments with the label between them, not one line
   * with the label masking its middle. Masking needed the label to carry the
   * panel's own background, and the exposure wash sits over that panel — so the
   * "mask" stopped matching its surroundings and read as a dark chip.
   */
  .link {
    position: relative;
    display: flex;
    align-items: center;
    justify-content: center;
    flex: 1 1 auto;
    min-width: 3.5rem;
    /* Keeps the run clear of the stage text on either side. */
    padding: 0 0.875rem;
  }

  .link::before,
  .link::after {
    content: '';
    flex: 1 1 auto;
    min-width: 0.75rem;
    height: 1px;
    background: repeating-linear-gradient(
      to right,
      var(--protected) 0 5px,
      transparent 5px 11px
    );
    opacity: 0.9;
    transition: background 500ms ease;
  }

  [data-exposed] .link::before,
  [data-exposed] .link::after {
    background: repeating-linear-gradient(to right, var(--exposed) 0 5px, transparent 5px 11px);
  }

  .link.flowing::before,
  .link.flowing::after {
    animation: flow var(--period) linear infinite;
  }

  @keyframes flow {
    to {
      background-position: 11px 0;
    }
  }

  .link-label {
    flex: none;
    margin: 0 0.5rem;
    font-size: 10px;
    color: var(--ink-dim);
    white-space: nowrap;
  }

  .link-label:empty {
    display: none;
  }

  /* A stage that dropped out is struck through rather than hidden: the
     operator needs to see that it was supposed to be carrying traffic. */
  .struck {
    color: var(--ink-faint);
    text-decoration: line-through;
    text-decoration-color: var(--exposed);
    text-decoration-thickness: 1px;
  }

  /*
   * Stacked, the chain becomes a rail: one continuous run down the left with
   * the stages beside it. The wide layout's centred connector does not survive
   * the rotation — the stages left-align while the line stays mid-column, so it
   * visibly joins nothing, and each label's own background chops the run into
   * stubs. One line drawn for the whole chain instead of one per gap.
   */
  @media (max-width: 1023px) {
    .chain {
      padding-left: 1.375rem;
    }

    .chain::before {
      content: '';
      position: absolute;
      left: 0.3125rem;
      top: 0.35rem;
      bottom: 0.35rem;
      width: 1px;
      background: repeating-linear-gradient(
        to bottom,
        var(--protected) 0 5px,
        transparent 5px 11px
      );
      opacity: 0.9;
    }

    [data-exposed] .chain::before {
      background: repeating-linear-gradient(
        to bottom,
        var(--exposed) 0 5px,
        transparent 5px 11px
      );
    }

    /* A node on the rail, marking where each stage sits. Centred on the line:
       the stage starts 22px in, the run sits at 5px and is 1px wide, so a 5px
       node begins at 3px — 19px back from the stage's own origin. */
    .stage::before {
      content: '';
      position: absolute;
      left: -19px;
      top: 0.55rem;
      width: 5px;
      height: 5px;
      border-radius: 1px;
      background: var(--protected);
    }

    [data-exposed] .stage::before {
      background: var(--exposed);
    }

    .stage {
      position: relative;
      padding-block: 0.35rem;
    }

    .link {
      justify-content: flex-start;
      min-height: 0;
      padding: 0 0 0 0.125rem;
    }

    /* The run is drawn once by the container here, so the per-gap segments
       are not wanted — only the label beside the rail. */
    .link::before,
    .link::after {
      display: none;
    }

    .link-label {
      padding: 0;
    }

    .link-label:empty {
      display: none;
    }
  }

</style>
