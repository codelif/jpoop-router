/**
 * Console API client.
 *
 * Every mutating request carries the CSRF token the daemon issued with the
 * session. A 401 means the session is gone, and the caller is expected to fall
 * back to the sign-in screen rather than retry.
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

async function request(method, path, body) {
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

export const api = {
  login: (password, totp) => request('POST', '/api/session', { password, totp: totp ?? '' }),
  logout: () => request('DELETE', '/api/session'),
  revokeAllSessions: () => request('POST', '/api/session/revoke-all'),
  revokeSession: (id) => request('POST', '/api/sessions/revoke', { id }),
  changePassword: (current, next, confirm) =>
    request('POST', '/api/password', { current, new: next, confirm }),
  totpBegin: (password) => request('POST', '/api/totp/begin', { password }),
  totpConfirm: (code) => request('POST', '/api/totp/confirm', { code }),
  totpDisable: (password, code) => request('POST', '/api/totp/disable', { password, code }),

  snapshot: () => request('GET', '/api/snapshot'),
  events: (limit = 200) => request('GET', `/api/events?limit=${limit}`),
  usage: (limit = 400) => request('GET', `/api/usage?limit=${limit}`),
  samples: (hours = 24) => request('GET', `/api/samples?hours=${hours}&limit=3000`),
  clients: () => request('GET', '/api/clients'),
  sessions: () => request('GET', '/api/sessions'),
  scan: () => request('GET', '/api/uplink/scan'),
  firmware: () => request('GET', '/api/firmware'),
  backups: () => request('GET', '/api/backups'),

  saveCredential: (credential) => request('POST', '/api/credentials', credential),
  toggleCredential: (id, enabled) => request('POST', '/api/credentials/toggle', { id, enabled }),
  archiveCredential: (id) => request('POST', '/api/credentials/archive', { id }),
  moveCredential: (id, direction) => request('POST', '/api/credentials/move', { id, direction }),
  preferCredential: (id) => request('POST', '/api/credentials/prefer', { id }),

  setEgressMode: (mode) => request('POST', '/api/egress/mode', { mode }),
  restartTunnel: () => request('POST', '/api/egress/restart'),
  runHealth: () => request('POST', '/api/health/run'),
  captiveLogin: () => request('POST', '/api/captive/login'),
  selectUplink: (profile) => request('POST', '/api/uplink/select', { profile }),
  labelClient: (mac, label) => request('POST', '/api/clients/label', { mac, label }),
  blockClient: (mac, blocked) => request('POST', '/api/clients/block', { mac, blocked }),
};

/**
 * Subscribes to the server-sent snapshot stream.
 *
 * EventSource reconnects on its own, so the only thing to handle here is
 * telling the caller whether the connection is currently live — the dashboard
 * marks itself stale rather than silently showing frozen numbers.
 */
export function subscribe({ onSnapshot, onStatus }) {
  let source = null;
  let closed = false;
  let retry = null;

  const open = () => {
    if (closed) return;
    source = new EventSource('/api/stream', { withCredentials: true });

    source.addEventListener('open', () => onStatus?.('live'));

    source.addEventListener('snapshot', (event) => {
      onStatus?.('live');
      try {
        onSnapshot?.(JSON.parse(event.data));
      } catch {
        // A malformed frame is not worth tearing the stream down for.
      }
    });

    source.addEventListener('error', () => {
      onStatus?.('stale');
      // EventSource retries by itself, but only while the response was a
      // valid stream. A 401 closes it for good, so re-open deliberately.
      if (source.readyState === EventSource.CLOSED && !closed) {
        clearTimeout(retry);
        retry = setTimeout(open, 3000);
      }
    });
  };

  open();

  return () => {
    closed = true;
    clearTimeout(retry);
    source?.close();
  };
}
