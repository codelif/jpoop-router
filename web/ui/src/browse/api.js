/**
 * The file browser's API client.
 *
 * Small on purpose. A file on the LAN is still fetched by browser navigation;
 * only a relayed file is pulled through the page, and then it is the manifest
 * this asks for and `download-client.js` that moves the bytes.
 */

import { request, ApiError } from '$lib/http.js';
import { requestManifest } from './download.js';

export { ApiError };

/** Codes the interface treats specially. Everything else is just a message. */
export const DENIED = 'denied';
export const AUTH_FAILED = 'auth_failed';
export const NEEDS_CREDENTIALS = 'needs_credentials';

export const browse = {
  hosts: () => request('GET', '/api/browse/hosts'),
  /**
   * Lists one folder.
   *
   * `all` is only meaningful at a host's root, where some hosts answer with a
   * short featured list and a flag saying the server has more. Asking for
   * everything is a separate document with its own cache entry and ETag, so it
   * never has to be guessed at from the short one.
   */
  list: (host, path, all = false) =>
    request(
      'GET',
      `/api/browse/list?host=${encodeURIComponent(host)}&path=${encodeURIComponent(path)}` +
        (all ? '&all=1' : ''),
    ),
  signIn: (host, username, password) =>
    request('POST', '/api/browse/session', { host, username, password }),
  signOut: () => request('DELETE', '/api/browse/session'),
  manifest: (host, path, signal) => requestManifest(fetch, host, path, signal),
};

/**
 * The URL a download link points at.
 *
 * A plain href, not a fetch: the browser then handles the transfer itself,
 * which is what makes an interrupted download of a 350 MB lecture resumable
 * and keeps the console's memory flat regardless of file size.
 */
export function downloadURL(host, path) {
  return `/api/browse/file?host=${encodeURIComponent(host)}&path=${encodeURIComponent(path)}`;
}

/**
 * Splits a path into the crumbs a breadcrumb renders.
 *
 * Each carries the full path to itself, so clicking one navigates directly
 * rather than walking back a level at a time.
 */
export function crumbs(path) {
  if (!path) return [];
  const parts = path.split('/').filter(Boolean);
  return parts.map((name, index) => ({
    name,
    path: parts.slice(0, index + 1).join('/'),
  }));
}

/** The path one level up, or the empty string at a host's root. */
export function parentOf(path) {
  if (!path) return '';
  const index = path.lastIndexOf('/');
  return index < 0 ? '' : path.slice(0, index);
}

/** Joins a folder path and an entry name. */
export function childOf(path, name) {
  return path ? `${path}/${name}` : name;
}

/**
 * Reads the location hash as a host and a path.
 *
 * The form is `#/host/Share/Folder`, so a link to a folder is a link someone
 * can send to someone else, and the browser's own back button works without
 * this page asking the router for anything.
 */
export function readHash(known) {
  const raw = decodeURIComponent(location.hash.replace(/^#\/?/, ''));
  if (!raw) return { host: null, path: '' };

  const slash = raw.indexOf('/');
  const host = slash < 0 ? raw : raw.slice(0, slash);
  const path = slash < 0 ? '' : raw.slice(slash + 1);

  // An unknown host in a stale link falls back to the default rather than
  // producing an error the reader cannot act on.
  if (known && !known.includes(host)) return { host: null, path: '' };
  return { host, path };
}

/** Builds the hash for a host and path. */
export function writeHash(host, path) {
  const target = path ? `${host}/${path}` : host;
  return '#/' + target.split('/').map(encodeURIComponent).join('/');
}
