<script>
  /**
   * The folder itself.
   *
   * Presentational: sorting, filtering and selection are decided by Browse and
   * arrive here already applied, because the keyboard map has to agree with
   * this list exactly and the cheapest way to guarantee that is for there to be
   * one list.
   */
  import { Skeleton } from '$lib/components/ui/skeleton/index.js';
  import Row from './row.svelte';
  import { childOf, downloadURL } from '../api.js';

  import ArrowUpIcon from '@lucide/svelte/icons/corner-left-up';
  import LockIcon from '@lucide/svelte/icons/lock';
  import FolderOpenIcon from '@lucide/svelte/icons/folder-open';
  import SearchXIcon from '@lucide/svelte/icons/search-x';
  import LayersIcon from '@lucide/svelte/icons/layers';

  let {
    host,
    path = '',
    entries = [],
    /** How many rows the folder holds before the filter, for the empty states. */
    total = 0,
    loading = false,
    /** A reload of a folder already on screen, as opposed to the first paint. */
    refreshing = false,
    truncated = false,
    /** The server has shares beyond the featured ones shown here. */
    more = false,
    showingAll = false,
    filter = '',
    denied = new Set(),
    selected = -1,
    /** The keyboard is on the ".." row, which is not one of the entries. */
    parentSelected = false,
    onOpen,
    onDownload,
    onUp,
    onSort,
    onShowAll,
    sortKey = 'name',
    sortAscending = true,
  } = $props();

  const COLUMNS = [
    { key: 'name', label: 'Name', cell: 'browse-cell-name' },
    { key: 'size', label: 'Size', cell: 'browse-cell-size' },
    { key: 'mtime', label: 'Modified', cell: 'browse-cell-time' },
  ];

  const indicator = (key) => (sortKey !== key ? '' : sortAscending ? '↑' : '↓');
  const isDenied = (entry) => denied.has(childOf(path, entry.name));
  const everythingLocked = $derived(total > 0 && entries.every(isDenied));
</script>

<!--
  No `overflow-hidden`, deliberately. It clipped the rows to the panel's 3 px
  radius, but `overflow: hidden` also makes this element the nearest scroll
  container for anything sticky inside it — and this one never scrolls, so the
  column headings could never have stuck to the top of the window however
  correct their own rules were. The rows square off two 3 px corners instead,
  which is the cheaper thing to give up.
-->
<div class="panel" role="table" aria-busy={refreshing} aria-rowcount={total}>
  <!-- Silkscreened column headings, and the sort control on anything wider
       than a phone. Below `sm` there are no columns to click, so the same
       choice lives in the toolbar's select instead. -->
  <div role="row" class="browse-row browse-head hidden sm:grid">
    {#each COLUMNS as column (column.key)}
      <div
        role="columnheader"
        class={column.cell}
        aria-sort={sortKey === column.key ? (sortAscending ? 'ascending' : 'descending') : 'none'}
      >
        <button
          type="button"
          class="hover:text-ink transition-colors"
          onclick={() => onSort(column.key)}
        >
          {column.label}
          {indicator(column.key)}
        </button>
      </div>
    {/each}
    <div role="columnheader" class="browse-cell-action"><span class="sr-only">Download</span></div>
  </div>

  <div role="rowgroup" class={refreshing ? 'opacity-55 transition-opacity' : 'transition-opacity'}>
    {#if loading}
      {#each { length: 8 } as _, index (index)}
        <div role="row" class="browse-row">
          <div role="cell" class="browse-cell-name">
            <Skeleton class="size-4 shrink-0 rounded-[2px]" />
            <Skeleton class="h-3.5 w-40 max-w-[60%]" />
          </div>
          <div role="cell" class="browse-cell-size"><Skeleton class="ml-auto h-3 w-12" /></div>
          <div role="cell" class="browse-cell-time"><Skeleton class="ml-auto h-3 w-24" /></div>
          <div role="cell" class="browse-cell-action"></div>
        </div>
      {/each}
    {:else}
      {#if path}
        <!-- Bare for the same reason a share is: there is no size and no date
             to print, so the row is one centred line at the height of every
             other, rather than a name with an empty second line under it. -->
        <div
          role="row"
          aria-current={parentSelected ? 'true' : undefined}
          class="browse-row browse-row-bare {parentSelected ? 'row-selected' : ''}"
        >
          <div role="cell" class="browse-cell-name">
            <ArrowUpIcon class="text-ink-faint size-4 shrink-0" />
            <button type="button" class="row-hit readout text-ink-dim" onclick={onUp}>..</button>
          </div>
          <div role="cell" class="browse-cell-size"></div>
          <div role="cell" class="browse-cell-time"></div>
          <div role="cell" class="browse-cell-action"></div>
        </div>
      {/if}

      {#each entries as entry, index (entry.name)}
        <Row
          {entry}
          denied={isDenied(entry)}
          selected={index === selected}
          href={downloadURL(host, childOf(path, entry.name))}
          onOpen={() => onOpen(entry)}
          onDownload={(event) => onDownload(event, entry)}
        />
      {/each}

      {#if entries.length === 0}
        <p class="text-ink-faint flex flex-col items-center gap-2 px-4 py-12 text-center text-[12.5px]">
          {#if filter}
            <SearchXIcon class="size-5" />
            Nothing here matches “{filter}”.
          {:else}
            <FolderOpenIcon class="size-5" />
            This folder is empty.
          {/if}
        </p>
      {:else if everythingLocked}
        <!-- Worth saying outright. A screen of locked rows looks like a fault,
             and it is not one: it is a folder that exists and is not yours. -->
        <p class="text-ink-faint border-t px-4 py-3 text-center text-[12.5px]">
          <LockIcon class="mr-1.5 inline size-3.5 align-[-2px]" />
          Nothing here is open to the account this browser is using.
        </p>
      {/if}
    {/if}
  </div>

  <!--
    The share list a host answers with is mostly folders that refuse this
    account, so the root shows the few that work. Everything else is still
    here, one request away — the short list is a default, never a boundary.
  -->
  {#if more && !loading}
    <button type="button" class="browse-more transition-colors" onclick={onShowAll}>
      <LayersIcon class="size-3.5" />
      Show every share on this server
    </button>
  {/if}
</div>

{#if truncated}
  <p class="silk mt-2">
    showing the first {entries.length} entries, and this folder holds more
  </p>
{:else if showingAll}
  <p class="silk mt-2">
    showing every share, and most are not open to this account
  </p>
{/if}
