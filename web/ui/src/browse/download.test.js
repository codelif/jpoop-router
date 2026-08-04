import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import test from 'node:test';

import {
  ChunkError,
  chunkURL,
  createProgressReporter,
  createRateEstimator,
  fetchChunkWithRetry,
  normalizeManifest,
} from './download.js';

function hashChunks(chunks) {
  return Buffer.concat(chunks.map((chunk) => createHash('sha256').update(chunk).digest())).toString(
    'base64url',
  );
}

function makeManifest({ chunks = [[1, 2, 3, 4], [5, 6, 7, 8], [9, 10]], ...changes } = {}) {
  const value = {
    filename: 'notes.pdf',
    size: chunks.reduce((total, chunk) => total + chunk.length, 0),
    mtime: 1_700_000_000,
    digest: 'a'.repeat(64),
    chunk_size: 4,
    chunk_count: chunks.length,
    chunk_hashes: hashChunks(chunks.map((chunk) => Uint8Array.from(chunk))),
    profile: 'br6-v1',
    public: true,
    cacheable: true,
    relayed: true,
    capability: 'secret-token',
    ...changes,
  };
  return normalizeManifest(value);
}

const manifest = makeManifest();

test('manifests are normalized and reject inconsistent chunk counts', () => {
  assert.deepEqual(normalizeManifest(manifest), manifest);
  assert.throws(() => normalizeManifest({ ...manifest, chunk_count: 2 }), /invalid/);
  assert.throws(() => normalizeManifest({ ...manifest, chunk_hashes: manifest.chunk_hashes.slice(1) }), /invalid/);
  assert.throws(() => normalizeManifest({ ...manifest, chunk_hashes: `${manifest.chunk_hashes}=` }), /invalid/);
  const single = makeManifest({ chunks: [[1, 2, 3, 4]] });
  const alphabet = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_';
  const last = single.chunk_hashes.at(-1);
  const noncanonical = single.chunk_hashes.slice(0, -1) + alphabet[alphabet.indexOf(last) + 1];
  assert.throws(() => normalizeManifest({ ...single, chunk_hashes: noncanonical }), /invalid/);
  assert.throws(() => normalizeManifest({ ...manifest, digest: 'ABC' }), /invalid/);
  assert.equal(makeManifest({ chunks: [], size: 0 }).chunk_hashes, '');
});

test('public cache gateway failures fall back to origin with omitted credentials', async () => {
  const calls = [];
  const fetcher = async (url, options) => {
    calls.push({ url, options });
    if (calls.length === 1) return new Response(null, { status: 503 });
    return new Response(new Uint8Array([1, 2, 3, 4]), {
      headers: { 'X-Raw-Length': '4' },
    });
  };

  const body = await fetchChunkWithRetry(fetcher, manifest, 0, { pause: async () => {} });
  assert.equal(body.byteLength, 4);
  assert.equal(calls[0].url, chunkURL('public', manifest, 0));
  assert.equal(calls[1].url, chunkURL('origin', manifest, 0));
  assert.equal(calls[0].options.credentials, 'omit');
  assert.equal(calls[0].options.headers.Authorization, 'Pi-Chunk secret-token');
});

test('private chunks retry decoded-length failures and include credentials', async () => {
  const calls = [];
  const fetcher = async (url, options) => {
    calls.push({ url, options });
    const bytes = calls.length === 1 ? [1] : [1, 2];
    return new Response(new Uint8Array(bytes), { headers: { 'X-Raw-Length': String(bytes.length) } });
  };
  const privateManifest = makeManifest({ chunks: [[1, 2]], public: false });

  const body = await fetchChunkWithRetry(fetcher, privateManifest, 0, { pause: async () => {} });
  assert.equal(body.byteLength, 2);
  assert.equal(calls.length, 2);
  assert.equal(calls[0].url, chunkURL('private', privateManifest, 0));
  assert.equal(calls[0].options.credentials, 'include');
});

test('progress is reported while a decoded chunk stream is still arriving', async () => {
  const streamed = makeManifest({
    chunks: [[1, 2, 3, 4, 5, 6]],
    chunk_size: 6,
    cacheable: false,
  });
  const progress = [];
  const response = new Response(
    new ReadableStream({
      start(controller) {
        controller.enqueue(Uint8Array.from([1, 2]));
        controller.enqueue(Uint8Array.from([3, 4]));
        controller.enqueue(Uint8Array.from([5, 6]));
        controller.close();
      },
    }),
    { headers: { 'X-Raw-Length': '6' } },
  );

  const body = await fetchChunkWithRetry(async () => response, streamed, 0, {
    onProgress: (loaded) => progress.push(loaded),
  });

  assert.deepEqual([...new Uint8Array(body)], [1, 2, 3, 4, 5, 6]);
  assert.deepEqual(progress, [0, 2, 4, 6]);
});

test('a corrupt cached chunk falls back to origin before returning bytes', async () => {
  const calls = [];
  const fetcher = async (url) => {
    calls.push(url);
    const bytes = calls.length === 1 ? [9, 9, 9, 9] : [1, 2, 3, 4];
    return new Response(new Uint8Array(bytes), { headers: { 'X-Raw-Length': '4' } });
  };

  const body = await fetchChunkWithRetry(fetcher, manifest, 0, { pause: async () => {} });
  assert.deepEqual([...new Uint8Array(body)], [1, 2, 3, 4]);
  assert.equal(calls[0], chunkURL('public', manifest, 0));
  assert.equal(calls[1], chunkURL('origin', manifest, 0));
});

test('a corrupt origin chunk is retried and never returned', async () => {
  const direct = makeManifest({ chunks: [[1, 2, 3, 4]], cacheable: false });
  let calls = 0;
  await assert.rejects(
    fetchChunkWithRetry(
      async () => {
        calls += 1;
        return new Response(new Uint8Array([4, 3, 2, 1]), {
          headers: { 'X-Raw-Length': '4' },
        });
      },
      direct,
      0,
      { attempts: 2, pause: async () => {} },
    ),
    /integrity/,
  );
  assert.equal(calls, 2);
});

test('stale chunks are reported immediately for one-time remanifesting', async () => {
  await assert.rejects(
    fetchChunkWithRetry(
      async () => new Response(null, { status: 410 }),
      manifest,
      0,
      { pause: async () => {} },
    ),
    (failure) => failure instanceof ChunkError && failure.stale && failure.status === 410,
  );
});

test('progress is coalesced to the interval and never loses the last value', () => {
  const sent = [];
  let clock = 0;
  const timers = new Map();
  let nextTimer = 1;
  const reporter = createProgressReporter((value) => sent.push(value), {
    interval: 100,
    now: () => clock,
    setTimer: (fn, delay) => {
      const id = nextTimer++;
      timers.set(id, { fn, at: clock + delay });
      return id;
    },
    clearTimer: (id) => timers.delete(id),
  });
  const run = () => {
    for (const [id, timer] of [...timers]) {
      if (timer.at <= clock) {
        timers.delete(id);
        timer.fn();
      }
    }
  };

  reporter.report(10);
  assert.deepEqual(sent, [10], 'the first report goes out at once');

  // A burst inside one interval collapses to the newest value, not the oldest.
  reporter.report(20);
  reporter.report(30);
  reporter.report(40);
  assert.deepEqual(sent, [10]);
  clock = 100;
  run();
  assert.deepEqual(sent, [10, 40]);

  // Whatever arrives after the last tick still has to be delivered.
  clock = 120;
  reporter.report(55);
  reporter.flush();
  assert.deepEqual(sent, [10, 40, 55]);
  assert.equal(timers.size, 0);
});

test('rate estimation converges on a steady link and ignores single stalls', () => {
  const estimator = createRateEstimator({ halfLife: 1000 });
  let rate = 0;
  // A megabyte a second, sampled ten times a second.
  for (let step = 1; step <= 60; step += 1) {
    rate = estimator.sample(step * 100_000, step * 100);
  }
  assert.ok(rate > 900_000 && rate < 1_100_000, `rate = ${rate}`);

  // One report where nothing moved must not halve the reading.
  const stalled = estimator.sample(60 * 100_000, 6100);
  assert.ok(stalled > 800_000, `stalled = ${stalled}`);
});
