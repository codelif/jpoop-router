/**
 * The login rotation, as the console understands it.
 *
 * The router decides which campus account to use; this module answers the
 * questions an operator has about that decision — which account is signed in,
 * which one is next, and why a healthy-looking one is being skipped. The
 * selection rules mirror the daemon's LoginOrder and store.Cooldown
 * deliberately: a page that guesses differently from the router is worse than
 * one that says nothing.
 */

import { duration, since } from './format.js';

/**
 * Maps a credential's last portal verdict to a display label and status.
 *
 * `hint` is what an operator can actually do about it, which is the part the
 * gateway's own wording never says. Every one of these used to render as
 * "portal error", because the driver recognised none of the gateway's real
 * messages.
 */
export function credentialStatus(status) {
  switch (status) {
    case 'working':
      return { label: 'working', status: 'good', hint: '' };
    case 'quota_exceeded':
      return {
        label: 'out of data',
        status: 'warning',
        hint: 'This account has spent its data allowance. It is retried in case the allowance resets.',
      };
    case 'time_expired':
      return {
        label: 'out of time',
        status: 'warning',
        hint: 'This account has spent its time allowance for the period.',
      };
    case 'session_limit':
      return {
        label: 'in use elsewhere',
        status: 'warning',
        hint: 'Another device is signed in with this account. The gateway ties a session to the device that opened it, so only that device can end it — the router cannot take it over.',
      };
    case 'account_locked':
      return {
        label: 'locked',
        status: 'critical',
        hint: 'The gateway has disabled or expired this account. Only campus IT can undo that.',
      };
    case 'rejected':
      return {
        label: 'wrong password',
        status: 'critical',
        hint: 'The gateway refused these credentials. Saving a new password clears the cooldown and tries again straight away.',
      };
    case 'network_error':
      return {
        label: 'gateway unreachable',
        status: 'serious',
        hint: 'The campus gateway could not be reached at all. This is about the uplink, not the account.',
      };
    case 'portal_error':
      return {
        label: 'portal error',
        status: 'serious',
        hint: 'The gateway answered with something the router does not recognise. Its own wording is on the row.',
      };
    default:
      return { label: 'not tried yet', status: 'muted', hint: '' };
  }
}

/** Renders a countdown to a unix timestamp, or an empty string once it passes. */
export function countdown(until, now = Date.now() / 1000) {
  const remaining = Math.ceil(Number(until) - now);
  if (!until || remaining <= 0) return '';
  if (remaining < 60) return `${remaining}s`;
  const minutes = Math.floor(remaining / 60);
  const seconds = remaining % 60;
  if (minutes < 60) return `${minutes}m ${String(seconds).padStart(2, '0')}s`;
  return duration(remaining);
}

/**
 * Describes what a credential is doing right now, in one line.
 *
 * The old page showed a status word and a "last worked" date, which left the
 * two questions an operator actually has unanswered: which account is holding
 * the session, and why is a healthy-looking one not being used. The answer to
 * the second is nearly always "it is cooling down" — a state the console could
 * not see at all, because the router skipped those credentials silently.
 *
 * `now` is a parameter rather than a reading, so a ticking countdown
 * re-derives cleanly and the whole thing stays testable.
 */
export function credentialState(
  credential,
  { activeId = 0, nextId = 0, window: windowLabel = null } = {},
  now = Date.now() / 1000,
) {
  const verdict = credentialStatus(credential.last_status);

  if (credential.id === activeId) {
    return { ...verdict, status: 'good', headline: 'holding the session', detail: '', tone: 'active' };
  }

  if (!credential.enabled) {
    return {
      ...verdict,
      status: 'muted',
      headline: 'off',
      detail: 'signed out and skipped',
      tone: 'off',
    };
  }

  // The hours somebody needs this account themselves. Not a cap — the router
  // signs out of it entirely, because the gateway grants one session per
  // account and a session this router holds is one its owner cannot open.
  if (credential.low_usage === 'blackout') {
    return {
      ...verdict,
      status: 'muted',
      headline: 'signed out for the day',
      detail: windowLabel && `until ${windowLabel.end}`,
      tone: 'off',
      hint: `This is one of its low-usage days. Between ${windowLabel?.start ?? 'the window hours'} and ${windowLabel?.end ?? ''} the router stays signed out of it so its owner can use it, and it is not offered for login at all.`,
    };
  }

  // The router's own allowance, not the portal's. Distinct from
  // "quota_exceeded" on purpose: that one is the gateway refusing, this one is
  // this router declining to spend more of the account than it said it would.
  if (credential.allowance_spent) {
    return {
      ...verdict,
      status: 'warning',
      headline: 'allowance spent',
      detail: 'resets at midnight',
      tone: 'cooling',
      hint: 'This account has spent the allowance this router gives it. It comes back at midnight; raise its allowance if you need it sooner.',
    };
  }

  const waiting = countdown(credential.cooldown_until, now);
  if (waiting) {
    return { ...verdict, headline: verdict.label, detail: `retry in ${waiting}`, tone: 'cooling' };
  }

  if (credential.low_usage === 'restrained') {
    return {
      ...verdict,
      status: 'muted',
      headline: 'low-usage day',
      detail: windowLabel ? `signed out at ${windowLabel.start}` : 'tried last',
      tone: 'next',
      hint: 'Its owner needs it later today, so the router keeps to a small allowance, reaches for every other account first, and signs out of it when the window opens.',
    };
  }

  if (credential.id === nextId) {
    return { ...verdict, status: 'muted', headline: 'next in line', detail: '', tone: 'next' };
  }

  if (!credential.last_status || credential.last_status === 'unknown') {
    return { ...verdict, headline: 'not tried yet', detail: '', tone: 'ready' };
  }

  return {
    ...verdict,
    headline: verdict.label,
    detail:
      credential.last_status === 'working'
        ? `last worked ${since(credential.last_success_at)}`
        : 'ready to retry',
    tone: 'ready',
  };
}

/**
 * Resolves which credential the router will reach for next.
 *
 * LoginOrder defers restrained accounts, puts blacked-out ones at the very
 * back, rotates the ordinary ones to start at the preferred entry, and skips
 * whatever is cooling or out of allowance. Mirroring that here is what lets the
 * page say "next in line" rather than leaving the operator to work it out from
 * a position column and a set of timestamps — and mirroring it *exactly* is why
 * the partition happens before the rotation here too. A page that guesses
 * differently from the router is worse than one that says nothing.
 */
export function nextCredential(
  credentials,
  { activeId = 0, preferredId = 0 } = {},
  now = Date.now() / 1000,
) {
  const eligible = credentials.filter((credential) => credential.enabled);
  if (eligible.length === 0) return null;

  const rotate = (group) => {
    const start = group.findIndex((c) => c.id === (preferredId || activeId));
    return start <= 0 ? group : [...group.slice(start), ...group.slice(0, start)];
  };

  const ordered = [
    ...rotate(eligible.filter((c) => !c.low_usage)),
    ...rotate(eligible.filter((c) => c.low_usage === 'restrained')),
    ...eligible.filter((c) => c.low_usage === 'blackout'),
  ];

  // A blacked-out account is never the answer, not even as a last resort: the
  // router will not sign in with it, so naming it as "next" would be a lie.
  const usable = (c) => c.id !== activeId && c.low_usage !== 'blackout';
  const available = (c) => usable(c) && !c.allowance_spent && !countdown(c.cooldown_until, now);

  return ordered.find(available) ?? ordered.find(usable) ?? null;
}

/**
 * Parses a pasted list of accounts, one per line.
 *
 * Accounts arrive from campus as a text file or a chat message with whatever
 * separator the sender felt like — a colon, a comma, a tab, a run of spaces.
 * A line that does not yield both a username and a password is dropped rather
 * than guessed at, so a malformed one cannot quietly become a credential with
 * half a password in it.
 */
export function parseAccountList(text) {
  return String(text ?? '')
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line && !line.startsWith('#'))
    .map((line) => {
      const [username, ...rest] = line.split(/[:,\t|]+|\s+/).filter(Boolean);
      return { username: username ?? '', password: rest.join(' ') };
    })
    .filter((entry) => entry.username && entry.password);
}
