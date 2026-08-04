<script>
  /**
   * The host dropdown.
   *
   * A native <select> rather than the vendored one. The vendored component is
   * built on bits-ui, which brings a floating-element positioner, a focus
   * scope, and a presence layer — most of a 290 kB shared chunk — to render a
   * list of two fixed entries for people on a metered campus link. The native
   * element is styled to match, and gets keyboard handling, screen-reader
   * behaviour, and a proper touch picker on a phone for nothing.
   *
   * It is still a closed list. There is no field anywhere on this page that
   * takes a hostname, because a file browser that accepts one is a proxy into
   * whatever the router can reach.
   */
  import ChevronIcon from '@lucide/svelte/icons/chevrons-up-down';

  let { hosts = [], value = '', onChange } = $props();
</script>

<div class="relative">
  <select
    class="border-input bg-ground text-ink hover:bg-accent/40 focus-visible:ring-ring
           h-8 w-40 appearance-none rounded-[2px] border py-1 pr-7 pl-2.5 text-[12.5px]
           focus-visible:ring-1 focus-visible:outline-none"
    aria-label="File server"
    {value}
    onchange={(event) => onChange(event.currentTarget.value)}
  >
    {#each hosts as host (host.id)}
      <option value={host.id}>{host.label}</option>
    {/each}
  </select>
  <ChevronIcon
    class="text-ink-faint pointer-events-none absolute top-1/2 right-2 size-3.5 -translate-y-1/2"
  />
</div>
