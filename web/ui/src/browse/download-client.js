/**
 * The relayed download, run in the page.
 *
 * A relayed file is fetched a megabyte at a time so that each piece can be
 * checksummed and served from the VPS cache; the browser's own downloader
 * cannot do that, so something has to hold the pieces until they are all here.
 * This holds them as Blobs and hands the browser one object URL at the end.
 *
 * It used to hold them in a service worker instead, streaming them back
 * through a virtual URL so the file landed on disk as it arrived. That does not
 * work: an `<a download>` click is not a navigation — Blink hands the URL
 * straight to the download manager, which consults no service worker at any
 * scope — so the request went to the network, matched no route, and the browser
 * saved the 1.3 kB single-page shell under the file's name and called it done.
 *
 * The cost of doing it this way is that nothing reaches disk until the last
 * chunk arrives, and the bytes exist twice for a moment. The gain is that it
 * works in every browser, including the phones this page mostly serves.
 *
 * Each chunk becomes a Blob the instant it is verified. That is the detail that
 * makes a 350 MB lecture survivable on a phone: Blob bytes live in the browser
 * process's store, which pages to disk, rather than in this tab's heap.
 */

import { createProgressReporter, fetchChunkWithRetry, requestManifest } from './download.js';

/**
 * The largest file this path will buffer.
 *
 * Above it the plain link is the better download: it streams to disk, it
 * resumes, and it does not ask a phone to hold a copy first. The server-side
 * metadata limit is no help in choosing this — it caps the manifest, which
 * works out at roughly a terabyte of file.
 */
export const MAX_BUFFERED_BYTES = 2 * 1024 ** 3;

/**
 * Chunk requests in flight.
 *
 * Two, not more, and the ceiling is the router's rather than the phone's:
 * per_source_downloads defaults to 3 and an origin chunk holds one of those
 * slots for as long as the Pi takes to read and compress a megabyte. Three
 * would leave one address unable to start a second download at all. Two keeps
 * the link busy through the gap where a chunk is being verified — which is the
 * whole point — and leaves a slot free.
 */
const CONCURRENCY = 2;

export function supportsProgressiveDownloads() {
  return (
    typeof Blob === 'function' &&
    typeof URL.createObjectURL === 'function' &&
    typeof crypto.subtle?.digest === 'function'
  );
}

/** Whether a file is small enough to be worth buffering. */
export function fitsInMemory(manifest) {
  return manifest.size <= MAX_BUFFERED_BYTES;
}

/** Hands a URL to the browser as a download. */
export function triggerDownload(href, filename) {
  const link = document.createElement('a');
  link.href = href;
  link.download = filename;
  link.hidden = true;
  document.body.append(link);
  link.click();
  link.remove();
}

/**
 * Saves a finished download.
 *
 * The object URL is revoked on a delay rather than immediately: the download
 * manager reads the blob asynchronously after the click returns, and revoking
 * it in the same turn cancels the download it was created for.
 */
export function saveBlob(blob, filename) {
  const url = URL.createObjectURL(blob);
  triggerDownload(url, filename);
  setTimeout(() => URL.revokeObjectURL(url), 60_000);
}

/**
 * Unregisters the retired download worker.
 *
 * Every device that visited before this change still has it installed and
 * scoped to /_download/ — which is to say, every device that met the bug. It
 * has nothing to intercept any more, but leaving a dead worker registered on a
 * phone is not something to rely on the browser to tidy up.
 */
export async function forgetDownloadWorker() {
  if (!('serviceWorker' in navigator)) return;
  try {
    const registrations = await navigator.serviceWorker.getRegistrations();
    await Promise.all(
      registrations
        .filter((registration) => new URL(registration.scope).pathname.startsWith('/_download/'))
        .map((registration) => registration.unregister()),
    );
  } catch {
    // A browser that refuses to enumerate its registrations has nothing this
    // page can do about it, and the page works either way.
  }
}

/**
 * Fetches every chunk of a file and returns it as one Blob.
 *
 * Chunks are fetched out of order by a small pool and placed by index, which is
 * safe here in a way it never was for the streaming worker: nothing is
 * assembled until the last one lands. Keeping a request in flight while another
 * chunk is being hashed is what removes the per-megabyte stall from the
 * progress bar.
 */
export async function runBufferedDownload({
  manifest,
  host,
  path,
  signal,
  onProgress,
  onAssemble,
  fetcher = fetch,
  concurrency = CONCURRENCY,
  attempts,
}) {
  const parts = new Array(manifest.chunk_count);
  const received = new Array(manifest.chunk_count).fill(0);

  // One controller for the whole download, so that a failure in any chunk stops
  // the others rather than leaving them to finish work nobody will use.
  const controller = new AbortController();
  const abort = () => controller.abort();
  if (signal?.aborted) abort();
  signal?.addEventListener('abort', abort, { once: true });

  const reporter = createProgressReporter((loaded) => onProgress?.(loaded));
  const total = () => received.reduce((sum, value) => sum + value, 0);

  let current = manifest;
  let refreshing = null;
  let refreshingFor = null;

  /**
   * Re-reads the manifest after the source is reported stale.
   *
   * Keyed on the manifest that went stale, for two reasons. Several chunks are
   * in flight when a capability expires and they all fail at once; without
   * this, each would ask the router to rehash the whole file. And a chunk that
   * failed against a manifest somebody else has already replaced needs no
   * request at all — it just needs the newer one.
   */
  function refreshManifest(generation) {
    if (current !== generation) return Promise.resolve();
    if (refreshingFor !== generation) {
      refreshingFor = generation;
      refreshing = requestManifest(fetcher, host, path, controller.signal).then((latest) => {
        if (latest.digest !== generation.digest) {
          throw new Error(
            'The source file changed. This download was stopped to avoid mixing versions.',
          );
        }
        current = latest;
      });
    }
    return refreshing;
  }

  async function fetchChunk(index) {
    const onChunkProgress = (loaded) => {
      received[index] = loaded;
      reporter.report(total());
    };
    // Two passes: one against the manifest in hand, and one against a reissued
    // manifest if the first pass says the capability or the source has moved on.
    for (let pass = 0; ; pass += 1) {
      const generation = current;
      try {
        return await fetchChunkWithRetry(fetcher, generation, index, {
          signal: controller.signal,
          onProgress: onChunkProgress,
          ...(attempts === undefined ? {} : { attempts }),
        });
      } catch (failure) {
        if (!failure?.stale || pass > 0) throw failure;
        await refreshManifest(generation);
      }
    }
  }

  let next = 0;
  async function pump() {
    while (next < manifest.chunk_count) {
      if (controller.signal.aborted) throw controller.signal.reason;
      const index = next++;
      // A Blob straight away: this releases the megabyte from the tab's heap,
      // which is what lets a large file finish on a device with little of it.
      parts[index] = new Blob([await fetchChunk(index)]);
      reporter.report(total());
    }
  }

  try {
    const width = Math.max(1, Math.min(concurrency, manifest.chunk_count));
    await Promise.all(Array.from({ length: width }, pump));
    reporter.flush();
    onAssemble?.();
    return new Blob(parts, { type: 'application/octet-stream' });
  } catch (failure) {
    abort();
    reporter.stop();
    throw failure;
  } finally {
    signal?.removeEventListener('abort', abort);
  }
}
