<script>
  import { toggleMode, mode } from 'mode-watcher';
  import { Button } from '$lib/components/ui/button/index.js';
  import SunIcon from '@lucide/svelte/icons/sun';
  import MoonIcon from '@lucide/svelte/icons/moon';
</script>

<Button
  variant="ghost"
  size="icon"
  onclick={toggleMode}
  title="Switch between light and dark"
  aria-label="Switch between light and dark"
>
  {#if mode.current === 'dark'}
    <MoonIcon class="size-4" />
  {:else}
    <SunIcon class="size-4" />
  {/if}
</Button>
