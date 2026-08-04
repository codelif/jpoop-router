<script>
  /**
   * One entry.
   *
   * The same markup at every width. A table that collapses into cards is
   * usually two component trees pretending to be one, and they drift; this is
   * a grid whose areas are redefined at `sm`, so a phone gets a two-line list
   * item and a desktop gets a table row out of the same four cells.
   *
   * Exactly one control per row, stretched over the whole row by `row-hit`.
   * That gives a 56 px touch target on a phone, one tab stop rather than
   * three, and a hover state on the row rather than on a 14 px icon.
   */
  import FileIcon from './file-icon.svelte';
  import DownloadIcon from '@lucide/svelte/icons/download';
  import ChevronIcon from '@lucide/svelte/icons/chevron-right';
  import { bytes, dateTime, since } from '$lib/format.js';

  let { entry, href = '', denied = false, selected = false, onOpen, onDownload } = $props();

  // A real link for a file, and for a file on the LAN that is the whole
  // mechanism: the browser owns the transfer, so it can resume an interrupted
  // 350 MB download instead of restarting, and the router's memory stays flat
  // however large the file. A relayed file is taken over by the page — its
  // chunks have to be checked — but the href stays honest, so a middle click,
  // a long press, or a browser without the machinery still gets the file.
  const isLink = $derived(!entry.dir && !denied);

  /**
   * Whether there is a second line worth printing.
   *
   * A share reports neither a size nor a date, so on a phone its meta line was
   * "— · —": two dashes and a separator saying nothing, under every row of the
   * screen people land on. Where the figures exist the columns still line up
   * and the dash is doing its job of holding one; where neither exists the line
   * goes, and the name centres in a row of the same height so the list keeps
   * its rhythm and its touch targets.
   */
  const hasMeta = $derived(!entry.dir || entry.mtime > 0);
</script>

<div
  role="row"
  aria-current={selected ? 'true' : undefined}
  data-row={entry.name}
  class="browse-row {hasMeta ? '' : 'browse-row-bare'} {entry.dir
    ? 'browse-row-dir'
    : ''} {denied ? 'row-denied' : ''} {selected ? 'row-selected' : ''}"
>
  <div role="cell" class="browse-cell-name">
    <FileIcon name={entry.name} dir={entry.dir} {denied} />

    {#if isLink}
      <a
        class="row-hit truncate"
        {href}
        title={entry.name}
        download={entry.name}
        onclick={onDownload}
      >{entry.name}</a>
    {:else}
      <button type="button" class="row-hit truncate" title={entry.name} onclick={onOpen}>
        {entry.name}
      </button>
    {/if}
  </div>

  <!-- A folder reports no size. Working one out means walking it, which over
       this link is minutes of round trips for a number nobody asked for. -->
  <div role="cell" class="browse-cell-size readout">
    {entry.dir ? '—' : bytes(entry.size)}
  </div>

  <div
    role="cell"
    class="browse-cell-time readout"
    title={entry.mtime ? since(entry.mtime) : ''}
  >
    {entry.mtime ? dateTime(entry.mtime) : '—'}
  </div>

  <!-- Affordance, not a second control: the stretched link above already
       covers this cell, so making it focusable would put two tab stops on one
       action and read as two things to a screen reader. -->
  <div role="cell" class="browse-cell-action" aria-hidden="true">
    {#if isLink}
      <DownloadIcon class="text-ink-faint size-3.5" />
    {:else if entry.dir && !denied}
      <ChevronIcon class="text-ink-faint size-3.5 sm:hidden" />
    {/if}
  </div>
</div>
