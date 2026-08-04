const MANIFEST_PATH = '/api/browse/download-manifest';
const CHUNK_PREFIX = '/api/browse/chunk/';
const FALLBACK_STATUSES = new Set([502, 503, 504]);
const STALE_STATUSES = new Set([409, 410]);

export class ChunkError extends Error {
  constructor(message, { status = 0, stale = false, retryOrigin = false } = {}) {
    super(message);
    this.status = status;
    this.stale = stale;
    this.retryOrigin = retryOrigin;
  }
}

function decodeChunkHashes(encoded, count) {
  if (count > Number.MAX_SAFE_INTEGER / 32) throw new Error('The download manifest is invalid.');
  const byteLength = count * 32;
  if (typeof encoded !== 'string' || encoded.length !== Math.ceil((byteLength * 8) / 6)) {
    throw new Error('The download manifest is invalid.');
  }
  if (byteLength === 0) {
    if (encoded !== '') throw new Error('The download manifest is invalid.');
    return new Uint8Array();
  }
  if (!/^[A-Za-z0-9_-]+$/.test(encoded)) throw new Error('The download manifest is invalid.');
  try {
    const standard = encoded.replace(/-/g, '+').replace(/_/g, '/');
    const binary = atob(standard + '='.repeat((4 - (standard.length % 4)) % 4));
    if (binary.length !== byteLength) throw new Error();
    const decoded = Uint8Array.from(binary, (character) => character.charCodeAt(0));
    const canonical = btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
    if (canonical !== encoded) throw new Error();
    return decoded;
  } catch {
    throw new Error('The download manifest is invalid.');
  }
}

export function normalizeManifest(value) {
  if (!value || typeof value !== 'object') throw new Error('The download manifest is invalid.');

  const manifest = {
    filename: value.filename,
    size: Number(value.size),
    mtime: Number(value.mtime),
    digest: value.digest,
    chunk_size: Number(value.chunk_size),
    chunk_count: Number(value.chunk_count),
    chunk_hashes: value.chunk_hashes,
    profile: value.profile,
    public: value.public,
    cacheable: value.cacheable,
    relayed: value.relayed,
    capability: value.capability,
  };
  const expectedChunks = manifest.size === 0 ? 0 : Math.ceil(manifest.size / manifest.chunk_size);
  if (
    typeof manifest.filename !== 'string' ||
    !manifest.filename ||
    !Number.isSafeInteger(manifest.size) ||
    manifest.size < 0 ||
    !Number.isInteger(manifest.mtime) ||
    !/^[a-f0-9]{64}$/.test(manifest.digest) ||
    !Number.isSafeInteger(manifest.chunk_size) ||
    manifest.chunk_size <= 0 ||
    !Number.isSafeInteger(manifest.chunk_count) ||
    manifest.chunk_count !== expectedChunks ||
    typeof manifest.profile !== 'string' ||
    !manifest.profile ||
    typeof manifest.public !== 'boolean' ||
    typeof manifest.cacheable !== 'boolean' ||
    typeof manifest.relayed !== 'boolean' ||
    typeof manifest.capability !== 'string' ||
    !manifest.capability
  ) {
    throw new Error('The download manifest is invalid.');
  }
  const hashes = decodeChunkHashes(manifest.chunk_hashes, manifest.chunk_count);
  Object.defineProperty(manifest, '_chunk_hashes', { value: hashes });
  return manifest;
}

export async function requestManifest(fetcher, host, path, signal) {
  const response = await fetcher(MANIFEST_PATH, {
    method: 'POST',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ host, path }),
    signal,
  });
  if (!response.ok) {
    let message = `Could not check the current file (${response.status}).`;
    try {
      const payload = await response.json();
      if (payload?.message) message = payload.message;
    } catch {
      // The status still gives a useful failure when the response is not JSON.
    }
    throw new Error(message);
  }
  return normalizeManifest(await response.json());
}

/**
 * Coalesces progress into a rate an interface can redraw at.
 *
 * A chunk arriving over a fast link reports every few kilobytes, which is
 * hundreds of updates a second; each one is a reactive assignment and a layout
 * write, and on a phone that is the difference between a bar that slides and a
 * bar that judders. The trailing send is what keeps it honest — the last value
 * is always delivered, so a download never stops one update short of its own
 * total.
 */
export function createProgressReporter(
  emit,
  { interval = 100, now = () => Date.now(), setTimer = setTimeout, clearTimer = clearTimeout } = {},
) {
  let latest = null;
  let sentAt = -Infinity;
  let timer = null;

  const send = () => {
    timer = null;
    if (latest === null) return;
    sentAt = now();
    const value = latest;
    latest = null;
    emit(value);
  };

  return {
    report(value) {
      latest = value;
      if (timer !== null) return;
      const waited = now() - sentAt;
      if (waited >= interval) {
        send();
        return;
      }
      timer = setTimer(send, interval - waited);
    },
    flush() {
      if (timer !== null) clearTimer(timer);
      send();
    },
    stop() {
      if (timer !== null) clearTimer(timer);
      timer = null;
      latest = null;
    },
  };
}

/**
 * Estimates transfer rate, smoothed enough to read.
 *
 * An instantaneous byte delta divided by the gap between two progress reports
 * swings by an order of magnitude between one chunk and the next, which makes
 * both the rate and the time remaining unreadable. This weights recent samples
 * by an exponential half-life instead, so the figure tracks a genuine change in
 * throughput within a couple of seconds and ignores the jitter under it.
 */
export function createRateEstimator({ halfLife = 3000 } = {}) {
  let previousAt = null;
  let previousLoaded = 0;
  let rate = 0;

  return {
    /** Returns bytes per second, or 0 until there is enough to say. */
    sample(loaded, at) {
      if (previousAt === null) {
        previousAt = at;
        previousLoaded = loaded;
        return rate;
      }
      const elapsed = at - previousAt;
      if (elapsed <= 0) return rate;
      const moved = Math.max(0, loaded - previousLoaded);
      previousAt = at;
      previousLoaded = loaded;

      const instant = (moved / elapsed) * 1000;
      // Weight by elapsed time, not by sample count: reports do not arrive at a
      // fixed cadence, and a burst of them should not outweigh a slow second.
      const weight = 1 - 2 ** (-elapsed / halfLife);
      rate = rate === 0 ? instant : rate + (instant - rate) * weight;
      return rate;
    },
  };
}

export function chunkURL(kind, manifest, chunk) {
  const query = new URLSearchParams({
    digest: manifest.digest,
    chunk: String(chunk),
    profile: manifest.profile,
  });
  return `${CHUNK_PREFIX}${kind}?${query}`;
}

function chunkOptions(manifest, signal) {
  return {
    headers: { Authorization: `Pi-Chunk ${manifest.capability}` },
    credentials: manifest.public ? 'omit' : 'include',
    signal,
  };
}

async function fetchPublic(fetcher, manifest, chunk, signal) {
  if (!manifest.cacheable) {
    return {
      response: await fetcher(chunkURL('origin', manifest, chunk), chunkOptions(manifest, signal)),
      cached: false,
    };
  }
  try {
    const cached = await fetcher(chunkURL('public', manifest, chunk), chunkOptions(manifest, signal));
    if (!FALLBACK_STATUSES.has(cached.status)) return { response: cached, cached: true };
  } catch (failure) {
    if (signal?.aborted) throw failure;
  }
  return {
    response: await fetcher(chunkURL('origin', manifest, chunk), chunkOptions(manifest, signal)),
    cached: false,
  };
}

async function readDecodedBody(response, expected, retryOrigin, onProgress) {
  if (!response.body?.getReader) {
    const body = await response.arrayBuffer();
    onProgress?.(body.byteLength);
    return body;
  }

  const reader = response.body.getReader();
  const parts = [];
  let received = 0;
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      received += value.byteLength;
      if (received > expected) {
        await reader.cancel();
        throw new ChunkError('The chunk exceeded its expected decoded length.', { retryOrigin });
      }
      parts.push(value);
      onProgress?.(received);
    }
  } finally {
    reader.releaseLock();
  }

  const body = new Uint8Array(received);
  let offset = 0;
  for (const part of parts) {
    body.set(part, offset);
    offset += part.byteLength;
  }
  return body.buffer;
}

async function readVerifiedChunk(response, manifest, chunk, expected, retryOrigin, onProgress) {
  if (STALE_STATUSES.has(response.status)) {
    throw new ChunkError('The source file is no longer current.', {
      status: response.status,
      stale: true,
    });
  }
  if (!response.ok) {
    throw new ChunkError(`Chunk ${chunk + 1} failed (${response.status}).`, {
      status: response.status,
    });
  }

  const declared = Number(response.headers.get('X-Raw-Length'));
  const body = await readDecodedBody(response, expected, retryOrigin, onProgress);
  if (declared !== expected || body.byteLength !== expected) {
    throw new ChunkError(`Chunk ${chunk + 1} had the wrong decoded length.`, { retryOrigin });
  }
  const actual = new Uint8Array(await crypto.subtle.digest('SHA-256', body));
  const offset = chunk * 32;
  let different = actual.length !== 32;
  for (let index = 0; index < 32; index += 1) {
    different = actual[index] !== manifest._chunk_hashes[offset + index] || different;
  }
  if (different) {
    throw new ChunkError(`Chunk ${chunk + 1} failed its integrity check.`, { retryOrigin });
  }
  return body;
}

export async function fetchChunkWithRetry(
  fetcher,
  manifest,
  chunk,
  {
    signal,
    attempts = 3,
    onProgress,
    pause = (delay) => new Promise((resolve) => setTimeout(resolve, delay)),
  } = {},
) {
  const expected = Math.min(manifest.chunk_size, manifest.size - chunk * manifest.chunk_size);
  let lastFailure;

  for (let attempt = 0; attempt < attempts; attempt += 1) {
    try {
      onProgress?.(0);
      const fetched = manifest.public
        ? await fetchPublic(fetcher, manifest, chunk, signal)
        : {
            response: await fetcher(
              chunkURL('private', manifest, chunk),
              chunkOptions(manifest, signal),
            ),
            cached: false,
          };
      try {
        return await readVerifiedChunk(
          fetched.response,
          manifest,
          chunk,
          expected,
          fetched.cached,
          onProgress,
        );
      } catch (failure) {
        if (!failure?.retryOrigin) throw failure;
        onProgress?.(0);
        const origin = await fetcher(
          chunkURL('origin', manifest, chunk),
          chunkOptions(manifest, signal),
        );
        return await readVerifiedChunk(origin, manifest, chunk, expected, false, onProgress);
      }
    } catch (failure) {
      if (signal?.aborted || failure?.name === 'AbortError' || failure?.stale) throw failure;
      lastFailure = failure;
      if (attempt + 1 < attempts) await pause(150 * 2 ** attempt);
    }
  }
  throw lastFailure ?? new ChunkError(`Chunk ${chunk + 1} failed.`);
}
