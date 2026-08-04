/**
 * The bare request layer, shared by both pages.
 *
 * It lives apart from api.js because the file browser needs exactly this and
 * nothing else. Importing the console's client would drag the event-stream
 * subscriber and its delta-merging along with it into a bundle downloaded by
 * every visitor who opens the front page — code that page will never run.
 */

let csrfToken = null;

export function setCsrf(token) {
  csrfToken = token;
}

export function getCsrf() {
  return csrfToken;
}

export class ApiError extends Error {
  constructor(status, code, message) {
    super(message);
    this.status = status;
    this.code = code;
  }

  /** True when the session is no longer valid. */
  get unauthenticated() {
    return this.status === 401;
  }
}

export async function request(method, path, body) {
  const headers = {};
  const options = { method, headers, credentials: 'same-origin' };

  if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  if (method !== 'GET' && csrfToken) {
    headers['X-CSRF-Token'] = csrfToken;
  }

  let response;
  try {
    response = await fetch(path, options);
  } catch {
    // A network failure here almost always means the router itself is
    // rebooting or the tunnel dropped — worth saying plainly.
    throw new ApiError(0, 'offline', 'Cannot reach the router.');
  }

  // The daemon returns the session's CSRF token on every safe request, so a
  // reloaded page recovers it from its first snapshot rather than holding a
  // session it cannot mutate anything with.
  const issued = response.headers.get('X-CSRF-Token');
  if (issued) csrfToken = issued;

  if (response.status === 204) return null;

  const text = await response.text();
  let payload = null;
  if (text) {
    try {
      payload = JSON.parse(text);
    } catch {
      payload = null;
    }
  }

  if (!response.ok) {
    throw new ApiError(
      response.status,
      payload?.code ?? 'error',
      payload?.message ?? `Request failed (${response.status})`,
    );
  }
  return payload;
}
