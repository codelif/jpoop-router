import { virtualDownloadURL } from './download.js';

let registrationPromise;

export function supportsProgressiveDownloads() {
  return (
    'serviceWorker' in navigator &&
    'ReadableStream' in window &&
    'MessageChannel' in window &&
    typeof crypto.randomUUID === 'function' &&
    typeof crypto.subtle?.digest === 'function'
  );
}

async function activeDownloadWorker() {
  if (!registrationPromise) {
    registrationPromise = navigator.serviceWorker
      .register('/download-worker.js', {
        scope: '/_download/',
        type: 'module',
        updateViaCache: 'none',
      })
      .then(waitForActivation)
      .catch((failure) => {
        registrationPromise = null;
        throw failure;
      });
  }
  return registrationPromise;
}

async function waitForActivation(registration) {
  const worker = registration.installing ?? registration.waiting;
  if (!worker) {
    if (registration.active) return registration.active;
    throw new Error('The download worker did not install.');
  }

  return new Promise((resolve, reject) => {
    const timeout = setTimeout(() => reject(new Error('The download worker did not become ready.')), 15_000);
    const changed = () => {
      if (worker.state === 'activated') {
        clearTimeout(timeout);
        worker.removeEventListener('statechange', changed);
        resolve(worker);
      } else if (worker.state === 'redundant') {
        clearTimeout(timeout);
        worker.removeEventListener('statechange', changed);
        reject(new Error('The download worker could not be activated.'));
      }
    };
    worker.addEventListener('statechange', changed);
    changed();
  });
}

export async function startProgressiveDownload({ id, host, path, manifest, signal, onMessage }) {
  if (signal?.aborted) throw new DOMException('Download cancelled.', 'AbortError');
  const worker = await activeDownloadWorker();
  const channel = new MessageChannel();
  let readyResolve;
  let readyReject;
  const ready = new Promise((resolve, reject) => {
    readyResolve = resolve;
    readyReject = reject;
  });
  const timeout = setTimeout(() => readyReject(new Error('The download worker did not answer.')), 5000);

  channel.port1.onmessage = (event) => {
    if (event.data?.type === 'ready') {
      clearTimeout(timeout);
      readyResolve();
      return;
    }
    if (event.data?.type === 'error' && readyReject) {
      clearTimeout(timeout);
      readyReject(new Error(event.data.message));
      readyReject = null;
      return;
    }
    onMessage(event.data);
  };
  worker.postMessage({ type: 'prepare', id, host, path, manifest }, [channel.port2]);
  await ready;
  if (signal?.aborted) throw new DOMException('Download cancelled.', 'AbortError');
  readyReject = null;

  const link = document.createElement('a');
  link.href = virtualDownloadURL(id, host, path);
  link.download = manifest.filename;
  link.hidden = true;
  document.body.append(link);
  link.click();
  link.remove();

  return {
    cancel: () => channel.port1.postMessage({ type: 'cancel' }),
  };
}
