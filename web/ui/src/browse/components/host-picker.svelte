<script>
  /**
   * The host control, and the first thing in the header.
   *
   * A native <select> rather than the vendored one. The vendored component is
   * built on bits-ui, which brings a floating-element positioner, a focus
   * scope, and a presence layer to render a list of two fixed entries for
   * people on a metered campus link. The native element is styled to match and
   * gets keyboard handling, screen-reader behaviour, and a proper full-height
   * picker on a phone for nothing.
   *
   * It sits where a breadcrumb root would, and does that job too: the host name
   * is the first thing in the path, so making it the control that changes hosts
   * costs a row of screen that a phone cannot spare. Sized to its own text
   * rather than to a fixed width, so a short host name does not leave a gap the
   * crumbs could have used.
   *
   * It is still a closed list. There is no field anywhere on this page that
   * takes a hostname, because a file browser that accepts one is a proxy into
   * whatever the router can reach.
   */
  import ChevronIcon from '@lucide/svelte/icons/chevron-down';

  let { hosts = [], value = '', onChange } = $props();

  const label = $derived(hosts.find((host) => host.id === value)?.label ?? value);
</script>

<!--
  Pulled left by exactly its own padding, so the host name starts on the page
  gutter rather than six pixels inside it. The gutter is the strongest vertical
  line on the screen: the panel edge, the toolbar and the item count all sit on
  it, and the first word in the header sitting off it is visible even though
  nobody could say why.
-->
<div class="relative -ml-1.5 flex h-7 shrink-0 items-center">
  <!-- The visible text. The select above it is transparent and stretched over
       the top, which is the only way to size a native select to its own
       content without measuring text. -->
  <span
    class="readout text-ink pointer-events-none inline-flex items-center gap-1 rounded-[2px]
           px-1.5 text-[12.5px]"
    aria-hidden="true"
  >
    {label}
    {#if hosts.length > 1}
      <ChevronIcon class="text-ink-faint size-3" />
    {/if}
  </span>

  {#if hosts.length > 1}
    <select
      class="focus-visible:ring-ring absolute inset-0 h-full w-full cursor-pointer opacity-0
             focus-visible:opacity-100 focus-visible:ring-1 focus-visible:outline-none"
      aria-label="File server"
      {value}
      onchange={(event) => onChange(event.currentTarget.value)}
    >
      {#each hosts as host (host.id)}
        <option value={host.id}>{host.label}</option>
      {/each}
    </select>
  {/if}
</div>
