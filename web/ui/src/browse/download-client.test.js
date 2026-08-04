import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import test from 'node:test';

import { normalizeManifest } from './download.js';
import { MAX_BUFFERED_BYTES, fitsInMemory, runBufferedDownload } from './download-client.js';

const CHUNK_SIZE = 4;

function chunksOf(count) {
  return Array.from({ length: count }, (_unused, index) =>
    Uint8Array.from([index * 4, index * 4 + 1, index * 4 + 2, index * 4 + 3]),
  );
}

function manifestFor(chunks, changes = {}) {
  return {
    filename: 'lecture.mp4',
    size: chunks.reduce((total, chunk) => total + chunk.length, 0),
    mtime: 1_700_000_000,
    digest: 'a'.repeat(64),
    chunk_size: CHUNK_SIZE,
    chunk_count: chunks.length,
    chunk_hashes: Buffer.concat(
      chunks.map((chunk) => createHash('sha256').update(chunk).digest()),
    ).toString('base64url'),
    profile: 'br6-1m-v2',
    public: true,
    cacheable: false,
    relayed: true,
    capability: 'secret-token',
    ...changes,
  };
}

/** A fetcher that answers chunk requests from `chunks`, tracking concurrency. */
function chunkServer(chunks, { onRequest } = {}) {
  const state = { inFlight: 0, peak: 0, requested: [] };
  const fetcher = async (url, options) => {
    const index = Number(new URL(url, 'https://router.invalid').searchParams.get('chunk'));
    state.requested.push(index);
    state.inFlight += 1;
    state.peak = Math.max(state.peak, state.inFlight);
    try {
      const override = await onRequest?.(index, options);
      if (override) return override;
      // A turn of the event loop, so overlapping requests actually overlap.
      await new Promise((resolve) => setTimeout(resolve, 1));
      return new Response(chunks[index], {
        headers: { 'X-Raw-Length': String(chunks[index].length) },
      });
    } finally {
      state.inFlight -= 1;
    }
  };
  return { fetcher, state };
}

async function bytesOf(blob) {
  return [...new Uint8Array(await blob.arrayBuffer())];
}

test('chunks fetched out of order are assembled in order', async () => {
  const chunks = chunksOf(6);
  const manifest = normalizeManifest(manifestFor(chunks));
  const { fetcher, state } = chunkServer(chunks);

  const blob = await runBufferedDownload({
    manifest,
    host: 'nas',
    path: 'Share/lecture.mp4',
    fetcher,
  });

  assert.deepEqual(await bytesOf(blob), chunks.flatMap((chunk) => [...chunk]));
  assert.equal(blob.size, manifest.size);
  assert.equal(state.peak, 2, 'two chunk requests are in flight, never three');
});

test('progress counts every chunk in flight and ends on the total', async () => {
  const chunks = chunksOf(4);
  const manifest = normalizeManifest(manifestFor(chunks));
  const { fetcher } = chunkServer(chunks);
  const seen = [];

  await runBufferedDownload({
    manifest,
    host: 'nas',
    path: 'Share/lecture.mp4',
    fetcher,
    onProgress: (loaded) => seen.push(loaded),
  });

  assert.ok(seen.length > 0, 'progress was reported');
  assert.equal(seen.at(-1), manifest.size);
  // Coalescing may drop intermediate values but must never invent one past the
  // end, which is what a bar reading 104% is made of.
  assert.ok(Math.max(...seen) <= manifest.size);
});

test('a single chunk stops the whole download and aborts its siblings', async () => {
  const chunks = chunksOf(8);
  const manifest = normalizeManifest(manifestFor(chunks));
  const aborts = [];
  const { fetcher, state } = chunkServer(chunks, {
    onRequest: async (index, options) => {
      options.signal?.addEventListener('abort', () => aborts.push(index));
      if (index === 1) return new Response(null, { status: 403 });
      return null;
    },
  });

  await assert.rejects(
    runBufferedDownload({
      manifest,
      host: 'nas',
      path: 'Share/lecture.mp4',
      fetcher,
      attempts: 1,
    }),
    /403/,
  );
  // The pool stops handing out work rather than fetching the whole file to
  // throw it away.
  assert.ok(Math.max(...state.requested) < 7, `requested up to ${Math.max(...state.requested)}`);
  assert.ok(aborts.length > 0, 'the sibling in flight was aborted');
});

test('a cancelled download rejects and asks for nothing more', async () => {
  const chunks = chunksOf(8);
  const manifest = normalizeManifest(manifestFor(chunks));
  const controller = new AbortController();
  const { fetcher, state } = chunkServer(chunks, {
    onRequest: (index) => {
      if (index >= 2) controller.abort();
      return null;
    },
  });

  await assert.rejects(
    runBufferedDownload({
      manifest,
      host: 'nas',
      path: 'Share/lecture.mp4',
      fetcher,
      signal: controller.signal,
    }),
  );
  assert.ok(state.requested.length < chunks.length, 'the pool stopped early');
});

test('a stale chunk remanifests once and the download continues', async () => {
  const chunks = chunksOf(4);
  const fresh = manifestFor(chunks, { capability: 'reissued-token' });
  const manifest = normalizeManifest(manifestFor(chunks));
  let manifests = 0;
  const capabilities = [];
  // The two chunks in flight when the capability lapses, which is how this
  // actually happens: not one chunk at a time.
  const expired = new Set([0, 1]);

  const { fetcher } = chunkServer(chunks, {
    onRequest: (index, options) => {
      capabilities.push(options.headers.Authorization);
      // Every chunk in flight meets the expired capability at once.
      if (expired.delete(index)) return new Response(null, { status: 410 });
      return null;
    },
  });

  const routed = async (url, options) => {
    if (url === '/api/browse/download-manifest') {
      manifests += 1;
      return new Response(JSON.stringify(fresh), {
        headers: { 'Content-Type': 'application/json' },
      });
    }
    return fetcher(url, options);
  };

  const blob = await runBufferedDownload({
    manifest,
    host: 'nas',
    path: 'Share/lecture.mp4',
    fetcher: routed,
  });

  assert.deepEqual(await bytesOf(blob), chunks.flatMap((chunk) => [...chunk]));
  assert.equal(manifests, 1, 'the router is asked to rehash the file once, not per chunk');
  assert.ok(capabilities.includes('Pi-Chunk reissued-token'), 'the reissued capability is used');
});

test('a file that changed under a stale retry is refused rather than mixed', async () => {
  const chunks = chunksOf(2);
  const manifest = normalizeManifest(manifestFor(chunks));
  const changed = manifestFor(chunks, { digest: 'b'.repeat(64) });

  const { fetcher } = chunkServer(chunks, {
    onRequest: () => new Response(null, { status: 410 }),
  });
  const routed = async (url, options) =>
    url === '/api/browse/download-manifest'
      ? new Response(JSON.stringify(changed), { headers: { 'Content-Type': 'application/json' } })
      : fetcher(url, options);

  await assert.rejects(
    runBufferedDownload({ manifest, host: 'nas', path: 'Share/lecture.mp4', fetcher: routed }),
    /changed/,
  );
});

test('files too large to hold a copy of are left to the browser', () => {
  assert.equal(fitsInMemory({ size: MAX_BUFFERED_BYTES }), true);
  assert.equal(fitsInMemory({ size: MAX_BUFFERED_BYTES + 1 }), false);
});
