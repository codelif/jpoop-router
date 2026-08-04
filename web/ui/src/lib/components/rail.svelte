<script>
  import Status from '$lib/components/status.svelte';
  import { cn } from '$lib/utils.js';

  /**
   * The navigation rail.
   *
   * Silkscreened section names down the side of the case, with a lit marker on
   * the active one. Not shadcn's Sidebar: no collapse toggle, no floating
   * panel, no rounded chrome — a fixed strip that reads as part of the housing.
   */
  let {
    view,
    onNavigate,
    router = {},
    connection = 'live',
    sections,
    class: className,
  } = $props();
</script>

<!--
  Sticky, and exactly one viewport tall.

  As an ordinary flex child it stretched to the height of its container, which
  is the page rather than the window. On a long view — Clients with fifty
  devices, Events with a full log — that put the connection indicator and the
  version at the foot of the *document*, so the one thing on this page that
  says whether the numbers above it are live could only be seen by scrolling
  past all of them. It is now pinned to the window, and the section list
  scrolls inside it if it ever needs to.
-->
<nav
  class={cn(
    'bg-sidebar sticky top-0 hidden h-svh w-[184px] flex-none flex-col border-r md:flex',
    className,
  )}
  aria-label="Sections"
>
  <div class="flex h-14 flex-none items-center gap-2.5 border-b px-4">
    <span class="mark" aria-hidden="true"></span>
    <!-- The product first, the machine second. It used to read "pi / CAMPUS",
         which names the host this happens to run on rather than the thing the
         operator opened; the hostname is still worth having, so it moves to the
         line that was already carrying an identifier. -->
    <span class="min-w-0">
      <span class="readout text-ink block truncate text-[13px] leading-tight font-medium">
        jpoop-router
      </span>
      <span class="silk block truncate">
        {[router.hostname, router.site].filter(Boolean).join(' · ') || 'console'}
      </span>
    </span>
  </div>

  <ul class="min-h-0 flex-1 overflow-y-auto py-3">
    {#each sections as section (section.id)}
      <li>
        <button
          type="button"
          class={cn(
            'group relative flex w-full items-center gap-2.5 py-1.5 pr-3 pl-4 text-left transition-colors',
            view === section.id ? 'text-ink' : 'text-ink-dim hover:text-ink',
          )}
          aria-current={view === section.id ? 'page' : undefined}
          onclick={() => onNavigate(section.id)}
        >
          <span
            class={cn(
              'absolute top-1/2 left-0 h-3.5 w-px -translate-y-1/2 transition-colors',
              view === section.id ? 'bg-protected' : 'bg-transparent',
            )}
            aria-hidden="true"
          ></span>
          <span class="readout text-[12.5px]">{section.label}</span>
        </button>
      </li>
    {/each}
  </ul>

  <div class="flex-none border-t px-4 py-3">
    <Status
      status={connection === 'live' ? 'good' : 'warning'}
      label={connection === 'live' ? 'live' : 'reconnecting'}
      title={connection === 'live'
        ? 'Receiving updates from the router'
        : 'The update stream dropped; values may be stale'}
      class="text-[11px]"
    />
    <p class="readout text-ink-faint mt-1 truncate text-[10px]">{router.version || ''}</p>
  </div>
</nav>

<style>
  /* The one piece of ornament, and it earns its place: a lit indicator, the
     way a device tells you it has power before it tells you anything else. */
  .mark {
    width: 7px;
    height: 7px;
    flex: none;
    border-radius: 1px;
    background: var(--protected);
    box-shadow: 0 0 6px color-mix(in oklab, var(--protected) 70%, transparent);
  }
</style>
