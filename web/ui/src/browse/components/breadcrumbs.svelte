<script>
  /**
   * Where you are, and every way back.
   *
   * The host control is the root of the path rather than a separate row above
   * it, because on a 390 px screen a row costs more than it is worth. Each
   * crumb carries its own full path, so clicking one navigates straight there
   * rather than walking up a level at a time.
   *
   * Deep paths are the interesting case. `Study Material / Computer Science &
   * IT / Semester 3 / Assignments` does not fit a phone, and the two usual
   * answers are both bad: letting it scroll sideways hides the end you are
   * actually in, and truncating each crumb turns them all into ellipses. So the
   * middle collapses into one control that opens the rest. The last crumb, the
   * folder you are actually looking at, is never the one that gets shortened.
   */
  import HostPicker from './host-picker.svelte';
  import HomeIcon from '@lucide/svelte/icons/house';
  import ChevronIcon from '@lucide/svelte/icons/chevron-right';

  let { hosts = [], host = '', trail = [], onNavigate, onSwitchHost } = $props();

  let expanded = $state(false);

  /**
   * How much of the trail fits, which is a different answer on a phone.
   *
   * A 390 px header already spends about 250 px on the host control, the home
   * button, the two header actions and the gutters. What is left is one crumb.
   * Showing two put the folder you are actually in underneath the admin button,
   * which is the one crumb that must never be the one that gets cut.
   *
   * Measured rather than assumed, because the breakpoint that matters here is
   * the header's, and `sm` is only a good guess at it.
   */
  let narrow = $state(false);
  $effect(() => {
    const query = window.matchMedia('(width < 40rem)');
    const sync = () => (narrow = query.matches);
    sync();
    query.addEventListener('change', sync);
    return () => query.removeEventListener('change', sync);
  });

  const LEAD = $derived(narrow ? 0 : 1);
  const TAIL = $derived(narrow ? 1 : 2);

  // Two different questions. On a wide screen the saving is in element count,
  // so collapsing four crumbs into four is pointless and it waits for five. On
  // a phone the saving is in width: replacing one crumb with an ellipsis turns
  // 110 px into 24 px, so the second crumb is already worth collapsing, and
  // leaving it meant two half-legible names instead of one whole one.
  const collapsible = $derived(narrow ? trail.length > 1 : trail.length > LEAD + TAIL + 1);
  const hiddenCount = $derived(collapsible ? trail.length - LEAD - TAIL : 0);

  const shown = $derived.by(() => {
    if (!collapsible || expanded) return trail.map((crumb) => ({ crumb, gap: false }));
    return [
      ...trail.slice(0, LEAD).map((crumb) => ({ crumb, gap: false })),
      { crumb: trail[LEAD], gap: true },
      ...trail.slice(-TAIL).map((crumb) => ({ crumb, gap: false })),
    ];
  });

  // A new folder is a new question about what fits; re-collapse rather than
  // leaving the trail expanded from wherever it was last opened.
  $effect(() => {
    trail;
    expanded = false;
  });
</script>

<nav class="flex min-w-0 flex-1 items-center gap-0.5" aria-label="Breadcrumb">
  <HostPicker {hosts} value={host} onChange={onSwitchHost} />

  <!-- Only once there is somewhere to go back to. At a root it would be a
       control that does nothing, and the header is the last place to spend a
       tap target on that. -->
  {#if trail.length}
    <button
      type="button"
      class="text-ink-faint hover:text-ink inline-flex size-7 shrink-0 items-center justify-center
             rounded-[2px] transition-colors"
      onclick={() => onNavigate('')}
      title="Back to all shares"
      aria-label="Back to all shares"
    >
      <HomeIcon class="size-3.5" />
    </button>
  {/if}

  {#each shown as { crumb, gap }, index (crumb.path)}
    <ChevronIcon class="text-ink-faint size-3 shrink-0" />
    {#if gap}
      <button
        type="button"
        class="text-ink-faint hover:text-ink readout h-7 shrink-0 rounded-[2px] px-1.5
               text-[12.5px] transition-colors"
        onclick={() => (expanded = true)}
        title="Show {hiddenCount} more {hiddenCount === 1 ? 'folder' : 'folders'}"
        aria-label="Show {hiddenCount} hidden folders in this path"
      >
        …
      </button>
    {:else}
      <!-- Not a flex box, deliberately: `text-overflow` has nothing to act on
           inside one, so a crumb that was too long ran under the header's own
           buttons instead of ending in an ellipsis. Centred by line height
           rather than by alignment for the same reason. -->
      <button
        type="button"
        class="readout h-7 min-w-0 truncate rounded-[2px] px-1 text-[12.5px] leading-7
               transition-colors {index === shown.length - 1
          ? 'text-ink'
          : 'text-ink-faint hover:text-ink'}"
        aria-current={index === shown.length - 1 ? 'location' : undefined}
        onclick={() => onNavigate(crumb.path)}
      >
        {crumb.name}
      </button>
    {/if}
  {/each}
</nav>
