<script>
  /**
   * The controls above the listing.
   *
   * One row at every width. The host control used to sit here and now lives in
   * the header, where it doubles as the root of the breadcrumb: on a phone that
   * was a whole row spent saying something the path already said.
   *
   * The sort control appears only below `sm`, where the column headings that
   * would otherwise carry it are not on screen.
   */
  import { Input } from '$lib/components/ui/input/index.js';
  import { Button } from '$lib/components/ui/button/index.js';

  import SearchIcon from '@lucide/svelte/icons/search';
  import LinkIcon from '@lucide/svelte/icons/link';
  import ArrowDownIcon from '@lucide/svelte/icons/arrow-down-narrow-wide';
  import ArrowUpIcon from '@lucide/svelte/icons/arrow-up-narrow-wide';

  let {
    filter = $bindable(''),
    sortKey = 'name',
    sortAscending = true,
    count = 0,
    onSort,
    onToggleDirection,
    onCopyLink,
    filterElement = $bindable(null),
  } = $props();
</script>

<div class="mb-3 flex items-center">
  <div class="ml-auto flex w-full items-center gap-1.5 sm:w-auto">
    <!-- Filtering is over rows already on this machine, so it costs nothing,
         works while the link is down, and never re-asks the router. -->
    <div class="relative min-w-0 flex-1 sm:w-60 sm:flex-none">
      <SearchIcon
        class="text-ink-faint pointer-events-none absolute top-1/2 left-2 size-3.5 -translate-y-1/2"
      />
      <Input
        bind:ref={filterElement}
        class="h-8 pl-7"
        placeholder={count ? `Filter ${count} items` : 'Filter this folder'}
        bind:value={filter}
        aria-label="Filter this folder"
        type="search"
        autocomplete="off"
        autocorrect="off"
        spellcheck="false"
      />
    </div>

    <!-- Sorting lives on the column headings from `sm` up. On a phone there
         are no headings, so it lives here instead of nowhere. -->
    <div class="flex shrink-0 items-center gap-1.5 sm:hidden">
      <select
        class="border-input bg-ground text-ink focus-visible:ring-ring h-8 rounded-[2px] border
               px-2 text-[12.5px] focus-visible:ring-1 focus-visible:outline-none"
        aria-label="Sort by"
        value={sortKey}
        onchange={(event) => onSort(event.currentTarget.value)}
      >
        <option value="name">Name</option>
        <option value="size">Size</option>
        <option value="mtime">Modified</option>
      </select>
      <Button
        variant="ghost"
        size="icon"
        class="size-8"
        onclick={onToggleDirection}
        aria-label={sortAscending ? 'Sort descending' : 'Sort ascending'}
      >
        {#if sortAscending}
          <ArrowUpIcon class="size-3.5" />
        {:else}
          <ArrowDownIcon class="size-3.5" />
        {/if}
      </Button>
    </div>

    <!-- The address bar already holds a shareable link — the page is hash
         routed precisely so it does — but nobody copies one off a phone's
         address bar, so it is worth a button. -->
    <Button
      variant="ghost"
      size="icon"
      class="size-8 shrink-0"
      onclick={onCopyLink}
      title="Copy a link to this folder"
      aria-label="Copy a link to this folder"
    >
      <LinkIcon class="size-3.5" />
    </Button>
  </div>
</div>
