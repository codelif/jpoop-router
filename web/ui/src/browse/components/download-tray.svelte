<script>
  /**
   * Relayed downloads in flight.
   *
   * The bar is a div rather than a <progress> so that its fill can be given a
   * transition: progress arrives in steps of whatever the last hundred
   * milliseconds brought, and an element that jumps between those steps reads
   * as a stalling download even when the link is perfectly steady. Animating
   * the transform lets the paint interpolate between reports and turns the same
   * numbers into movement.
   */
  import XIcon from '@lucide/svelte/icons/x';
  import { bytes, duration } from '$lib/format.js';

  let { downloads = [], onCancel, onDismiss } = $props();

  const fraction = (download) =>
    download.total > 0 ? Math.min(1, Math.max(0, download.loaded / download.total)) : 0;

  const percentage = (download) => Math.round(fraction(download) * 100);

  const running = (download) =>
    download.status === 'checking' ||
    download.status === 'downloading' ||
    download.status === 'assembling';

  /**
   * What is left, in seconds, or null when it cannot honestly be said.
   *
   * A rate that has not settled yet produces a number in the hours for a file
   * that will take twenty seconds, which is worse than showing nothing.
   */
  function remaining(download) {
    if (!download.rate || download.total <= download.loaded) return null;
    const seconds = (download.total - download.loaded) / download.rate;
    return seconds > 1 ? seconds : null;
  }
</script>

{#if downloads.length}
  <aside class="download-tray" aria-label="Downloads">
    {#each downloads as download (download.id)}
      {@const left = remaining(download)}
      <section class="download-item" aria-live="polite">
        <div class="flex min-w-0 items-start gap-2">
          <div class="min-w-0 flex-1">
            <p class="truncate text-[12.5px] font-medium" title={download.filename}>
              {download.filename}
            </p>
            <p class="download-detail">
              {#if download.status === 'checking'}
                checking current file
              {:else if download.status === 'assembling'}
                saving · {bytes(download.total)}
              {:else if download.status === 'error'}
                {download.message}
              {:else if download.status === 'cancelled'}
                cancelled
              {:else if download.status === 'complete'}
                complete · {bytes(download.total)}
              {:else}
                {bytes(download.loaded)} / {bytes(download.total)} · {percentage(download)}%{#if download.rate}
                  · {bytes(download.rate)}/s{/if}{#if left}
                  · {duration(left)} left{/if}
              {/if}
            </p>
          </div>
          <button
            type="button"
            class="download-action"
            onclick={() => (running(download) ? onCancel(download.id) : onDismiss(download.id))}
            aria-label={`${running(download) ? 'Cancel' : 'Dismiss'} ${download.filename}`}
          >
            <XIcon class="size-3.5" />
          </button>
        </div>
        <div
          class="download-bar"
          class:download-bar-waiting={download.status === 'checking'}
          role="progressbar"
          aria-valuemin="0"
          aria-valuemax={download.total || 1}
          aria-valuenow={download.status === 'checking' ? undefined : download.loaded}
          aria-valuetext={download.status === 'checking'
            ? 'checking current file'
            : `${percentage(download)}%`}
          aria-label={`${download.filename} download progress`}
        >
          <!-- The style directive, not a style attribute: this page runs under
               style-src 'self' with no 'unsafe-inline', which blocks a style
               attribute outright. Svelte sets this one through the CSSOM. -->
          <div class="download-bar-fill" style:scale={`${fraction(download)} 1`}></div>
        </div>
      </section>
    {/each}
  </aside>
{/if}
