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
      <span class="readout-lg mt-1 block">{online}</span>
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
      <span class="readout-lg mt-1 block">{router.hostname || 'router'}</span>
      <span class="text-ink-faint block text-[11px]">{router.site || '—'}</span>
    </div>

    <div class="link" class:flowing={period !== null} style:--period={period ?? '0s'}>
      <span class="link-label silk">{tunnelled ? 'TUNNELLED' : 'DIRECT'}</span>
    </div>

    <!-- Egress -->
    <div class="stage">
      <span class="silk">EGRESS</span>
      <span class="readout-lg mt-1 block" class:struck={failedOpen}>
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
      <span class="readout-lg mt-1 block">{uplink.ssid || '—'}</span>
      <span class="text-ink-faint block text-[11px]">
        {uplink.signal_dbm ? `${uplink.signal_dbm} dBm · ch ${uplink.channel ?? '?'}` : 'not associated'}
      </span>
    </div>
  </div>

  {#if failedOpen}
    <p class="text-exposed relative mt-4 border-t pt-3 text-[12px]" style:border-color="var(--etch-soft)">
      The tunnel stopped carrying traffic, so clients were failed open. They still
      reach the internet — campus can see what they send.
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

  @media (min-width: 1024px) {
    .stage {
      width: 8.5rem;
    }

    /* The run between stages is capped: stretched to fill a wide screen it
       stops reading as a signal path and starts reading as empty space. */
    .link {
      max-width: 11rem;
    }
  }

  /*
   * The connector. On a wide screen it is a horizontal run between stages; on a
   * narrow one the chain stacks and the run turns vertical, because a diagram
   * that only reads in landscape is useless on the device this console is most
   * often opened on.
   */
  .link {
    position: relative;
    display: flex;
    align-items: center;
    justify-content: center;
    flex: 1 1 auto;
    min-width: 3.5rem;
    min-height: 2.25rem;
    padding: 0 0.75rem;
  }

  .link::before {
    content: '';
    position: absolute;
    left: 0;
    right: 0;
    top: 50%;
    height: 1px;
    background: repeating-linear-gradient(
      to right,
      var(--protected) 0 5px,
      transparent 5px 11px
    );
    opacity: 0.9;
    transition: background 500ms ease;
  }

  [data-exposed] .link::before {
    background: repeating-linear-gradient(to right, var(--exposed) 0 5px, transparent 5px 11px);
  }

  .link.flowing::before {
    animation: flow var(--period) linear infinite;
  }

  @keyframes flow {
    to {
      background-position: 11px 0;
    }
  }

  .link-label {
    position: relative;
    padding: 0 0.5rem;
    background: var(--panel);
    font-size: 10px;
    color: var(--ink-dim);
    white-space: nowrap;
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

    /* The run is drawn once by the container, so the per-gap connector is not
       wanted here — only its label, sitting on the line. */
    .link::before {
      display: none;
    }

    /* The run no longer passes behind these, so the background that was
       masking it would just read as a chip. */
    .link-label {
      padding: 0 0.5rem 0 0;
      background: none;
    }

    .link-label:empty {
      display: none;
    }
  }

</style>
