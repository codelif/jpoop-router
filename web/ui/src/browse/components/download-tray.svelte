<script>
  import XIcon from '@lucide/svelte/icons/x';
  import { bytes } from '$lib/format.js';

  let { downloads = [], onCancel, onDismiss } = $props();

  const percentage = (download) =>
    download.total > 0 ? Math.min(100, Math.round((download.loaded / download.total) * 100)) : 0;
</script>

{#if downloads.length}
  <aside class="download-tray" aria-label="Downloads">
    {#each downloads as download (download.id)}
      <section class="download-item" aria-live="polite">
        <div class="flex min-w-0 items-start gap-2">
          <div class="min-w-0 flex-1">
            <p class="truncate text-[12.5px] font-medium" title={download.filename}>
              {download.filename}
            </p>
            <p class="download-detail">
              {#if download.status === 'checking'}
                checking current file
              {:else if download.status === 'error'}
                {download.message}
              {:else if download.status === 'cancelled'}
                cancelled
              {:else if download.status === 'complete'}
                complete · {bytes(download.total)}
              {:else}
                {bytes(download.loaded)} / {bytes(download.total)} · {percentage(download)}%
              {/if}
            </p>
          </div>
          {#if download.status === 'checking' || download.status === 'downloading'}
            <button
              type="button"
              class="download-action"
              onclick={() => onCancel(download.id)}
              aria-label={`Cancel ${download.filename}`}
            >
              <XIcon class="size-3.5" />
            </button>
          {:else}
            <button
              type="button"
              class="download-action"
              onclick={() => onDismiss(download.id)}
              aria-label={`Dismiss ${download.filename}`}
            >
              <XIcon class="size-3.5" />
            </button>
          {/if}
        </div>
        <progress
          class="download-progress"
          max={download.total || 1}
          value={download.status === 'checking' ? undefined : download.loaded}
          aria-label={`${download.filename} download progress`}
        ></progress>
      </section>
    {/each}
  </aside>
{/if}
