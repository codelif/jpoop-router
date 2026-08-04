import {
  contentDisposition,
  etagFor,
  fetchChunkWithRetry,
  ifRangeMatches,
  lastModifiedFor,
  normalizeManifest,
  parseRange,
  parseVirtualDownloadURL,
  requestManifest,
} from './download.js';

const downloads = new Map();
const MAX_DOWNLOADS = 32;
const DOWNLOAD_IDLE_MS = 30 * 60 * 1000;

function deleteState(state) {
  if (downloads.get(state.id) === state) downloads.delete(state.id);
}

function sweepDownloads() {
  const now = Date.now();
  for (const state of downloads.values()) {
    if (state.active.size === 0 && state.expiresAt <= now) downloads.delete(state.id);
  }
}

function rememberState(state) {
  sweepDownloads();
  if (downloads.size >= MAX_DOWNLOADS && !downloads.has(state.id)) return false;
  state.expiresAt = Date.now() + DOWNLOAD_IDLE_MS;
  downloads.set(state.id, state);
  return true;
}

self.addEventListener('activate', (event) => event.waitUntil(self.clients.claim()));

self.addEventListener('message', (event) => {
  const message = event.data;
  if (message?.type !== 'prepare' || !message.id || !event.ports[0]) return;

  const port = event.ports[0];
  try {
    if (downloads.has(message.id)) throw new Error('That download is already active.');
    const state = {
      id: message.id,
      host: message.host,
      path: message.path,
      manifest: normalizeManifest(message.manifest),
      port,
      active: new Set(),
      cancellation: 0,
      expiresAt: 0,
    };
    if (!rememberState(state)) throw new Error('Too many downloads are active. Try again shortly.');
    port.onmessage = (portEvent) => {
      if (portEvent.data?.type !== 'cancel') return;
      state.cancellation += 1;
      for (const controller of state.active) controller.abort();
      deleteState(state);
    };
    port.postMessage({ type: 'ready' });
  } catch (failure) {
    port.postMessage({ type: 'error', message: failure.message });
  }
});

self.addEventListener('fetch', (event) => {
  const target = parseVirtualDownloadURL(event.request.url);
  if (!target) return;
  let finish;
  const lifetime = new Promise((resolve) => {
    finish = resolve;
  });
  event.respondWith(virtualResponse(event.request, target, finish));
  event.waitUntil(lifetime);
});

async function virtualResponse(request, target, finish) {
  let state = downloads.get(target.id);
  let streaming = false;
  try {
    if (request.method !== 'GET' && request.method !== 'HEAD') {
      return new Response(null, { status: 405, headers: { Allow: 'GET, HEAD' } });
    }

    if (!state) {
      state = {
        id: target.id,
        host: target.host,
        path: target.path,
        manifest: await requestManifest(fetch, target.host, target.path, request.signal),
        port: null,
        active: new Set(),
        cancellation: 0,
        expiresAt: 0,
      };
      // A resumed browser request must still work after worker state loss. If
      // every tracked slot is active, serve this request without retaining it.
      rememberState(state);
    }

    const manifest = state.manifest;
    let range = parseRange(request.headers.get('Range'), manifest.size);
    if (range && !range.unsatisfiable && !ifRangeMatches(request.headers.get('If-Range'), manifest)) {
      range = null;
    }

    const headers = responseHeaders(manifest);
    if (range?.unsatisfiable) {
      headers.set('Content-Range', `bytes */${manifest.size}`);
      headers.set('Content-Length', '0');
      deleteState(state);
      return new Response(null, { status: 416, headers });
    }

    const start = range?.start ?? 0;
    const end = range?.end ?? manifest.size - 1;
    const length = manifest.size === 0 ? 0 : end - start + 1;
    headers.set('Content-Length', String(length));
    if (range) headers.set('Content-Range', `bytes ${start}-${end}/${manifest.size}`);

    if (request.method === 'HEAD') {
      return new Response(null, { status: range ? 206 : 200, headers });
    }

    const body = streamDownload(state, start, end, request.signal, finish);
    const response = new Response(body, { status: range ? 206 : 200, headers });
    streaming = true;
    return response;
  } catch (failure) {
    if (state) deleteState(state);
    state?.port?.postMessage({ type: 'error', message: describeFailure(failure) });
    return new Response('Download unavailable.', {
      status: 502,
      headers: { 'Content-Type': 'text/plain; charset=utf-8', 'Cache-Control': 'no-store' },
    });
  } finally {
    if (!streaming) finish();
  }
}

function responseHeaders(manifest) {
  return new Headers({
    'Accept-Ranges': 'bytes',
    'Cache-Control': 'no-store',
    'Content-Type': 'application/octet-stream',
    'Content-Disposition': contentDisposition(manifest.filename),
    ETag: etagFor(manifest),
    'Last-Modified': lastModifiedFor(manifest),
  });
}

function streamDownload(state, start, end, requestSignal, finish) {
  let position = start;
  let reported = start;
  let refreshed = false;
  let stopped = false;
  let activeFetch = null;
  const cancellation = state.cancellation;

  const stop = () => activeFetch?.abort();
  requestSignal?.addEventListener('abort', stop, { once: true });

  return new ReadableStream({
    async pull(controller) {
      if (stopped) return;
      if (state.cancellation !== cancellation) {
        stopped = true;
        requestSignal?.removeEventListener('abort', stop);
        controller.error(new DOMException('Download cancelled.', 'AbortError'));
        deleteState(state);
        finish();
        return;
      }
      if (position > end) {
        stopped = true;
        requestSignal?.removeEventListener('abort', stop);
        controller.close();
        if (end === state.manifest.size - 1) {
          state.port?.postMessage({ type: 'complete', loaded: position, total: state.manifest.size });
          deleteState(state);
        }
        finish();
        return;
      }

      activeFetch = new AbortController();
      state.active.add(activeFetch);
      state.expiresAt = Date.now() + DOWNLOAD_IDLE_MS;
      try {
        const chunk = Math.floor(position / state.manifest.chunk_size);
        const chunkStart = chunk * state.manifest.chunk_size;
        const from = position - chunkStart;
        const reportChunkProgress = (received) => {
          const relevant = Math.max(0, received - from);
          const loaded = Math.min(end + 1, position + relevant);
          if (loaded <= reported) return;
          reported = loaded;
          state.port?.postMessage({
            type: 'progress',
            loaded,
            total: state.manifest.size,
          });
        };
        let body;
        try {
          body = await fetchChunkWithRetry(fetch, state.manifest, chunk, {
            signal: activeFetch.signal,
            onProgress: reportChunkProgress,
          });
        } catch (failure) {
          if (!failure?.stale || refreshed) throw failure;
          refreshed = true;
          const current = await requestManifest(fetch, state.host, state.path, activeFetch.signal);
          if (current.digest !== state.manifest.digest) {
            throw new Error('The source file changed. This download was stopped to avoid mixing versions.');
          }
          state.manifest = current;
          body = await fetchChunkWithRetry(fetch, state.manifest, chunk, {
            signal: activeFetch.signal,
            onProgress: reportChunkProgress,
          });
        }

        const through = Math.min(body.byteLength, end - chunkStart + 1);
        const slice = new Uint8Array(body, from, through - from);
        position += slice.byteLength;
        controller.enqueue(slice);
        state.port?.postMessage({ type: 'progress', loaded: position, total: state.manifest.size });
      } catch (failure) {
        stopped = true;
        requestSignal?.removeEventListener('abort', stop);
        controller.error(failure);
        state.port?.postMessage({ type: 'error', message: describeFailure(failure) });
        deleteState(state);
        finish();
      } finally {
        state.active.delete(activeFetch);
        activeFetch = null;
      }
    },
    cancel() {
      stopped = true;
      requestSignal?.removeEventListener('abort', stop);
      stop();
      deleteState(state);
      finish();
    },
  });
}

function describeFailure(failure) {
  if (failure?.name === 'AbortError') return 'Download cancelled.';
  return failure?.message || 'The download failed.';
}
