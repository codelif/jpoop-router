<script>
  import * as Table from '$lib/components/ui/table/index.js';
  import { Skeleton } from '$lib/components/ui/skeleton/index.js';
  import { bytes, dateTime, since } from '$lib/format.js';
  import { childOf, downloadURL } from '../api.js';

  import FolderIcon from '@lucide/svelte/icons/folder';
  import FileIcon from '@lucide/svelte/icons/file';
  import LockIcon from '@lucide/svelte/icons/lock';
  import DownloadIcon from '@lucide/svelte/icons/download';
  import ArrowUpIcon from '@lucide/svelte/icons/corner-left-up';

  let {
    host,
    path = '',
    entries = [],
    loading = false,
    truncated = false,
    filter = '',
    /** Paths this account was refused, remembered for the visit. */
    denied = new Set(),
    onOpen,
    onUp,
  } = $props();

  let sortKey = $state('name');
  let sortAscending = $state(true);

  /**
   * Sorting and filtering are done here rather than by asking the router
   * again. The rows are already on this machine; re-fetching them in a
   * different order would be a round trip over a campus link to rearrange
   * something the browser is holding.
   */
  const visible = $derived.by(() => {
    const needle = filter.trim().toLowerCase();
    const rows = needle
      ? entries.filter((entry) => entry.name.toLowerCase().includes(needle))
      : entries.slice();

    const direction = sortAscending ? 1 : -1;
    rows.sort((left, right) => {
      // Folders lead in every ordering. They are how you move, not what you
      // came for, and burying them among a thousand files makes a directory
      // impossible to walk.
      if (left.dir !== right.dir) return left.dir ? -1 : 1;
      switch (sortKey) {
        case 'size':
          return (left.size - right.size) * direction;
        case 'mtime':
          return (left.mtime - right.mtime) * direction;
        default:
          return left.name.localeCompare(right.name, undefined, { numeric: true }) * direction;
      }
    });
    return rows;
  });

  function sortBy(key) {
    if (sortKey === key) {
      sortAscending = !sortAscending;
      return;
    }
    sortKey = key;
    // Names read naturally forwards; a size or a date is nearly always asked
    // for largest-or-newest first.
    sortAscending = key === 'name';
  }

  function indicator(key) {
    if (sortKey !== key) return '';
    return sortAscending ? '↑' : '↓';
  }

  const isDenied = (entry) => denied.has(childOf(path, entry.name));
</script>

<div class="panel overflow-hidden">
  <Table.Root>
    <Table.Header>
      <Table.Row>
        <Table.Head class="w-full">
          <button type="button" class="hover:text-ink" onclick={() => sortBy('name')}>
            Name {indicator('name')}
          </button>
        </Table.Head>
        <Table.Head class="hidden w-28 text-right whitespace-nowrap sm:table-cell">
          <button type="button" class="hover:text-ink" onclick={() => sortBy('size')}>
            {indicator('size')} Size
          </button>
        </Table.Head>
        <Table.Head class="w-44 text-right whitespace-nowrap">
          <button type="button" class="hover:text-ink" onclick={() => sortBy('mtime')}>
            {indicator('mtime')} Modified
          </button>
        </Table.Head>
        <Table.Head class="w-10"></Table.Head>
      </Table.Row>
    </Table.Header>

    <Table.Body>
      {#if loading}
        {#each { length: 8 } as _, row (row)}
          <Table.Row>
            <Table.Cell><Skeleton class="h-4 w-48" /></Table.Cell>
            <Table.Cell class="hidden sm:table-cell"><Skeleton class="ml-auto h-4 w-14" /></Table.Cell>
            <Table.Cell><Skeleton class="ml-auto h-4 w-28" /></Table.Cell>
            <Table.Cell></Table.Cell>
          </Table.Row>
        {/each}
      {:else}
        {#if path}
          <Table.Row class="hover:bg-accent/40 cursor-pointer" onclick={onUp}>
            <Table.Cell colspan={4}>
              <span class="text-ink-dim flex items-center gap-2">
                <ArrowUpIcon class="size-3.5" />
                <span class="readout">..</span>
              </span>
            </Table.Cell>
          </Table.Row>
        {/if}

        {#each visible as entry (entry.name)}
          {@const refused = isDenied(entry)}
          <Table.Row
            class={refused ? 'row-denied' : 'hover:bg-accent/40'}
            onclick={() => onOpen(entry)}
          >
            <Table.Cell class="max-w-0">
              <span class="flex items-center gap-2">
                {#if refused}
                  <LockIcon class="text-exposed size-3.5 shrink-0" />
                {:else if entry.dir}
                  <FolderIcon class="text-protected size-3.5 shrink-0" />
                {:else}
                  <FileIcon class="text-ink-faint size-3.5 shrink-0" />
                {/if}
                <span class="truncate" title={entry.name}>{entry.name}</span>
              </span>
            </Table.Cell>

            <!-- A folder reports no size. Working one out means walking it,
                 which on this link is minutes of round trips for a number
                 nobody asked for. -->
            <Table.Cell class="readout text-ink-dim hidden text-right sm:table-cell">
              {entry.dir ? '—' : bytes(entry.size)}
            </Table.Cell>

            <Table.Cell
              class="readout text-ink-dim text-right whitespace-nowrap"
              title={entry.mtime ? since(entry.mtime) : ''}
            >
              {entry.mtime ? dateTime(entry.mtime) : '—'}
            </Table.Cell>

            <Table.Cell class="text-right">
              {#if !entry.dir && !refused}
                <!-- A plain link, so the browser owns the transfer: it can
                     resume an interrupted one instead of starting over, and
                     the router's memory stays flat however large the file. -->
                <a
                  class="text-ink-faint hover:text-ink inline-flex p-1"
                  href={downloadURL(host, childOf(path, entry.name))}
                  onclick={(event) => event.stopPropagation()}
                  title="Download {entry.name}"
                  aria-label="Download {entry.name}"
                >
                  <DownloadIcon class="size-3.5" />
                </a>
              {/if}
            </Table.Cell>
          </Table.Row>
        {/each}

        {#if visible.length === 0}
          <Table.Row>
            <Table.Cell colspan={4}>
              <p class="text-muted-foreground py-8 text-center text-sm">
                {#if filter}
                  Nothing here matches “{filter}”.
                {:else}
                  This folder is empty.
                {/if}
              </p>
            </Table.Cell>
          </Table.Row>
        {/if}
      {/if}
    </Table.Body>
  </Table.Root>
</div>

{#if truncated}
  <p class="silk mt-2">
    showing the first {entries.length} entries — this folder holds more
  </p>
{/if}
