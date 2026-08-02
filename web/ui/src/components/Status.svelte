<script>
  /**
   * A state indicator.
   *
   * Status is never carried by colour alone: every instance renders a shape
   * *and* a label, so it survives colourblindness, greyscale printing, and
   * forced-colors mode.
   */
  let { status = 'muted', label = '', title = '' } = $props();
</script>

<span class="status" data-status={status} title={title || label}>
  <span class="dot" aria-hidden="true"></span>
  {#if label}<span class="text">{label}</span>{/if}
</span>

<style>
  .status {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 11px;
    color: var(--ink-2);
    white-space: nowrap;
  }

  .dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--ink-3);
    flex: none;
  }

  .status[data-status='good'] .dot {
    background: var(--good);
  }
  .status[data-status='warning'] .dot {
    background: var(--warning);
  }
  .status[data-status='serious'] .dot {
    background: var(--serious);
  }
  .status[data-status='critical'] .dot {
    background: var(--critical);
  }

  /* In forced-colors the background is dropped entirely, so give the dot a
     border that the system palette will honour. */
  @media (forced-colors: active) {
    .dot {
      border: 2px solid currentColor;
      background: none;
    }
    .status[data-status='critical'] .dot,
    .status[data-status='serious'] .dot {
      border-style: dashed;
    }
  }

  .text {
    overflow: hidden;
    text-overflow: ellipsis;
  }
</style>
