/**
 * Console API client.
 *
 * Every mutating request carries the CSRF token the daemon issued with the
 * session. A 401 means the session is gone, and the caller is expected to fall
 * back to the sign-in screen rather than retry.
 *
 * The transport itself lives in http.js, because the public file browser needs
 * that and none of the streaming below it.
 */

import { request, setCsrf, getCsrf, ApiError } from './http.js';

export { setCsrf, getCsrf, ApiError };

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

  session: () => request('GET', '/api/session'),
  snapshot: () => request('GET', '/api/snapshot'),
  events: (limit = 200) => request('GET', `/api/events?limit=${limit}`),
  usage: (limit = 400) => request('GET', `/api/usage?limit=${limit}`),
  samples: (hours = 24) => request('GET', `/api/samples?hours=${hours}&limit=3000`),
  clients: () => request('GET', '/api/clients'),
  sessions: () => request('GET', '/api/sessions'),
  scan: () => request('GET', '/api/uplink/scan'),
  diag: (hours = 24) => request('GET', `/api/diag?hours=${hours}`),
  firmware: () => request('GET', '/api/firmware'),
  backups: () => request('GET', '/api/backups'),
  fileserver: () => request('GET', '/api/fileserver'),

  archivedCredentials: () => request('GET', '/api/credentials/archived'),
  saveCredential: (credential) => request('POST', '/api/credentials', credential),
  toggleCredential: (id, enabled) => request('POST', '/api/credentials/toggle', { id, enabled }),
  archiveCredential: (id) => request('POST', '/api/credentials/archive', { id }),
  restoreCredential: (id) => request('POST', '/api/credentials/restore', { id }),
  moveCredential: (id, direction) => request('POST', '/api/credentials/move', { id, direction }),
  reorderCredentials: (ids) => request('POST', '/api/credentials/reorder', { ids }),
  preferCredential: (id) => request('POST', '/api/credentials/prefer', { id }),
  // A null limit restores the site default; 0 means this account is never
  // capped. The distinction is why this takes a value rather than a number.
  credentialLimits: (id, limit, lowUsageDays) =>
    request('POST', '/api/credentials/limits', { id, limit, low_usage_days: lowUsageDays }),

  setEgressMode: (mode) => request('POST', '/api/egress/mode', { mode }),
  restartTunnel: () => request('POST', '/api/egress/restart'),
  runHealth: () => request('POST', '/api/health/run'),
  captiveLogin: () => request('POST', '/api/captive/login'),
  selectUplink: (profile) => request('POST', '/api/uplink/select', { profile }),
  labelClient: (mac, label) => request('POST', '/api/clients/label', { mac, label }),
  blockClient: (mac, blocked) => request('POST', '/api/clients/block', { mac, blocked }),
  clientLimits: (mac, limit, uncapped) =>
    request('POST', '/api/clients/limits', { mac, limit, uncapped }),
  clientRates: (mac, down, up) => request('POST', '/api/clients/rates', { mac, down, up }),
};

/** Fifteen minutes at one sample per second, matching the router's own ring. */
const HISTORY_DEPTH = 900;

/** How long a hidden tab keeps its stream before letting go of it. */
const HIDDEN_GRACE_MS = 60_000;

/**
 * Expands the columnar history sent on a full sync back into the array of
 * points every chart in the console expects.
 */
function expandHistory(columns) {
  const { t0 = 0, at = [], rx = [], tx = [], sig, temp } = columns ?? {};
  return at.map((offset, i) => {
    const point = { at: t0 + offset, rx_bps: rx[i] ?? 0, tx_bps: tx[i] ?? 0 };
    if (sig) point.signal_dbm = sig[i] ?? 0;
    if (temp) point.temperature_mc = temp[i] ?? 0;
    return point;
  });
}

function expandHistoryPatch(points) {
  return points.map((point) => {
    if (!Array.isArray(point)) return point;
    const [at = 0, rx = 0, tx = 0, sig = 0, temp = 0] = point;
    const expanded = { at, rx_bps: rx, tx_bps: tx };
    if (sig) expanded.signal_dbm = sig;
    if (temp) expanded.temperature_mc = temp;
    return expanded;
  });
}

/**
 * Folds one frame into the running state and returns a fresh top-level object.
 *
 * Every section replaces what it supersedes, so merging is a copy; history is
 * the one exception, arriving as points to append. Unchanged sections keep
 * their identity, which is what stops the views deriving everything again on
 * every tick.
 */
export function mergeStreamFrame(state, frame, counters) {
  const next = { ...state, ...frame };
  delete next.seq;
  delete next.history_c;

  if (frame.rates) counters.rates = frame.rates;
  if (frame.usage) counters.usage = frame.usage;
  delete next.rates;
  delete next.usage;

  if (frame.history_c) {
    next.history = expandHistory(frame.history_c);
  } else if (frame.history) {
    next.history = [...(state.history ?? []), ...expandHistoryPatch(frame.history)].slice(
      -HISTORY_DEPTH,
    );
  }

  // Throughput is sent once, in the newest history point, rather than again in
  // the health section. Put it back where the Overview looks for it.
  const newest = next.history?.[next.history.length - 1];
  if (newest && next.health) {
    next.health = { ...next.health, rx_bps: newest.rx_bps ?? 0, tx_bps: newest.tx_bps ?? 0 };
  }

  // Rates and today's totals travel as maps keyed by MAC so that a device
  // table which has not changed does not have to travel with them.
  if ((frame.clients || frame.rates || frame.usage) && next.clients) {
    const rates = counters.rates;
    const usage = counters.usage;
    next.clients = next.clients.map((client) => {
      const [rx = 0, tx = 0] = rates[client.mac] ?? [];
      const [todayRx = 0, todayTx = 0] = usage[client.mac] ?? [];
      // The allowance verdict is re-derived here rather than carried over.
      // Today's totals arrive on this fast path and the verdict does not, so
      // keeping the old one would leave a device sitting at 15.4 of 15 GB
      // without the badge that says why it stopped working.
      const limit = client.limit_bytes ?? 0;
      return {
        ...client,
        rx_bps: rx,
        tx_bps: tx,
        today_rx: todayRx,
        today_tx: todayTx,
        over_allowance: limit > 0 && todayRx + todayTx >= limit,
      };
    });
  }

  next.generated_at = Math.floor(Date.now() / 1000);
  return next;
}

/**
 * Subscribes to the server-sent snapshot stream.
 *
 * The stream carries deltas, not snapshots: the router sends only the sections
 * that changed since this connection's cursor, and only those the current view
 * actually renders. The cursor rides in the event id, which the browser
 * replays as Last-Event-ID on its own reconnect, so resuming after a drop
 * costs whatever was missed rather than a fresh copy of everything.
 *
 * Callers still receive a complete snapshot object, exactly as when the router
 * sent one every second.
 */
export function subscribe({ onSnapshot, onStatus, onUnauthenticated, view = () => 'overview' }) {
  let source = null;
  let closed = false;
  let retry = null;
  let hiddenTimer = null;

  // Survives reconnects and view changes: it is what makes them cheap.
  let state = {};
  let cursor = null;
  let held = new Set();
  let openedFor = null;
  const counters = { rates: {}, usage: {} };

  const url = () => {
    const params = new URLSearchParams({ view: view(), v: '2' });
    if (cursor) params.set('since', cursor);
    if (held.size) params.set('have', [...held].join(','));
    return `/api/stream?${params}`;
  };

  const open = () => {
    if (closed || source) return;
    openedFor = view();
    source = new EventSource(url(), { withCredentials: true });

    source.addEventListener('open', () => onStatus?.('live'));

    const receive = (event, full) => {
      onStatus?.('live');
      let frame;
      try {
        frame = JSON.parse(event.data);
      } catch {
        // A malformed frame is not worth tearing the stream down for.
        return;
      }
      if (event.lastEventId) cursor = event.lastEventId;
      // A full sync is the router's answer to a cursor it could not honour, so
      // trust it over whatever we thought we held.
      if (full) {
        held = new Set();
        state = {};
        counters.rates = {};
        counters.usage = {};
      }
      for (const key of Object.keys(frame)) {
        if (key === 'seq') continue;
        held.add(key === 'history_c' ? 'history' : key);
      }
      state = mergeStreamFrame(state, frame, counters);
      onSnapshot?.(state);
    };

    source.addEventListener('snapshot', (event) => receive(event, true));
    source.addEventListener('patch', (event) => receive(event, false));
    source.addEventListener('unauthorized', () => {
      close();
      closed = true;
      onUnauthenticated?.();
    });

    source.addEventListener('error', () => {
      onStatus?.('stale');
      // Reopen explicitly so the URL carries the newest cursor and held set;
      // EventSource's implicit retry would reuse the URL from initial open.
      close();
      if (!closed) retry = setTimeout(open, 3000);
    });
  };

  const close = () => {
    clearTimeout(retry);
    retry = null;
    source?.close();
    source = null;
  };

  // A view change needs a different set of sections, and the set is fixed when
  // the connection opens. Reopening is cheap because the cursor and the held
  // set come along: the router sends the sections the new view needs and this
  // one has not already got.
  const refocus = () => {
    if (closed || document.hidden) return;
    if (source && view() === openedFor) return;
    // A single cursor cannot prove that sections ignored by the previous view
    // are still current. Refresh the new view's small section set explicitly.
    held = new Set();
    close();
    open();
  };

  // A dashboard left open in a background tab was the whole problem: it cost
  // as much as one being watched. A minute of grace keeps ordinary tab
  // switching from churning reconnects.
  const onVisibility = () => {
    clearTimeout(hiddenTimer);
    if (document.hidden) {
      hiddenTimer = setTimeout(close, HIDDEN_GRACE_MS);
    } else if (!closed && !source) {
      onStatus?.('stale');
      open();
    }
  };

  document.addEventListener('visibilitychange', onVisibility);
  open();

  return {
    refocus,
    stop() {
      closed = true;
      clearTimeout(hiddenTimer);
      document.removeEventListener('visibilitychange', onVisibility);
      close();
    },
  };
}
