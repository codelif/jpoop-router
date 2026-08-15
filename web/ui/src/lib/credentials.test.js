import test from 'node:test';
import assert from 'node:assert/strict';

import {
  credentialStatus,
  countdown,
  credentialState,
  nextCredential,
  parseAccountList,
} from './credentials.js';

const NOW = 1_700_000_000;

const account = (overrides = {}) => ({
  id: 1,
  username: 'account',
  enabled: true,
  last_status: 'unknown',
  cooldown_until: 0,
  ...overrides,
});

test('every gateway verdict has a label of its own', () => {
  // The whole point of classifying the portal's messages is that the console
  // stops saying "portal error" about a diagnosable account.
  const generic = credentialStatus('portal_error').label;
  for (const status of [
    'working',
    'quota_exceeded',
    'time_expired',
    'session_limit',
    'account_locked',
    'rejected',
    'network_error',
  ]) {
    assert.notEqual(credentialStatus(status).label, generic, status);
  }
  assert.equal(credentialStatus('nonsense').label, 'not tried yet');
});

test('a failure an operator can act on comes with a hint', () => {
  for (const status of ['quota_exceeded', 'session_limit', 'rejected', 'account_locked']) {
    assert.ok(credentialStatus(status).hint.length > 0, status);
  }
  assert.equal(credentialStatus('working').hint, '');
});

test('countdown counts down and then stops', () => {
  assert.equal(countdown(NOW + 40, NOW), '40s');
  assert.equal(countdown(NOW + 220, NOW), '3m 40s');
  assert.equal(countdown(NOW - 1, NOW), '');
  assert.equal(countdown(0, NOW), '');
});

test('the active credential reads as holding the session', () => {
  const state = credentialState(account({ id: 7 }), { activeId: 7 }, NOW);
  assert.equal(state.headline, 'holding the session');
  assert.equal(state.tone, 'active');
  assert.equal(state.status, 'good');
});

test('a cooling credential says what it is waiting for and how long', () => {
  // This is the state the console could not see at all: the router skipped
  // these silently, so a perfectly good account looked ignored.
  const state = credentialState(
    account({ last_status: 'quota_exceeded', cooldown_until: NOW + 220 }),
    {},
    NOW,
  );
  assert.equal(state.headline, 'out of data');
  assert.equal(state.detail, 'retry in 3m 40s');
  assert.equal(state.tone, 'cooling');
});

test('a disabled credential says it is signed out, whatever the gateway last said', () => {
  const state = credentialState(
    account({ enabled: false, last_status: 'working', cooldown_until: NOW + 60 }),
    {},
    NOW,
  );
  assert.equal(state.headline, 'off');
  assert.equal(state.tone, 'off');
});

test('the next credential skips the active one and anything cooling', () => {
  const credentials = [
    account({ id: 1, username: 'holding' }),
    account({ id: 2, username: 'cooling', cooldown_until: NOW + 300 }),
    account({ id: 3, username: 'off', enabled: false }),
    account({ id: 4, username: 'ready' }),
  ];
  const next = nextCredential(credentials, { activeId: 1, preferredId: 1 }, NOW);
  assert.equal(next.username, 'ready');
});

test('the rotation starts at the preferred credential and wraps', () => {
  const credentials = [
    account({ id: 1, username: 'first' }),
    account({ id: 2, username: 'second' }),
    account({ id: 3, username: 'third' }),
  ];
  assert.equal(nextCredential(credentials, { preferredId: 3 }, NOW).username, 'third');
  assert.equal(
    nextCredential(credentials, { activeId: 3, preferredId: 3 }, NOW).username,
    'first',
    'wraps past the end rather than running out',
  );
});

test('nothing is next when every account is switched off', () => {
  assert.equal(nextCredential([account({ enabled: false })], {}, NOW), null);
  assert.equal(nextCredential([], {}, NOW), null);
});

test('a pasted list is parsed whatever separator it arrived with', () => {
  const parsed = parseAccountList(
    [
      '# accounts from campus',
      '2401030232:hunter2',
      '2401030223, hunter3',
      '992401030309\thunter4',
      '2401180017 hunter5',
      '',
      'nopassword',
    ].join('\n'),
  );

  assert.deepEqual(parsed, [
    { username: '2401030232', password: 'hunter2' },
    { username: '2401030223', password: 'hunter3' },
    { username: '992401030309', password: 'hunter4' },
    { username: '2401180017', password: 'hunter5' },
  ]);
});

test('an empty paste yields nothing rather than a blank credential', () => {
  assert.deepEqual(parseAccountList(''), []);
  assert.deepEqual(parseAccountList(undefined), []);
});

test('an account that has spent its allowance says so rather than looking idle', () => {
  const state = credentialState(account({ allowance_spent: true }), {}, NOW);
  assert.equal(state.headline, 'allowance spent');
  assert.equal(state.detail, 'resets at midnight');
  assert.notEqual(state.hint, '');

  // The router's own allowance and the gateway's quota are different things,
  // and an operator needs to be able to tell which one stopped the account.
  const refused = credentialState(account({ last_status: 'quota_exceeded' }), {}, NOW);
  assert.notEqual(refused.headline, 'allowance spent');
});

test('a low-usage day is named, not silently reordered', () => {
  const window = { start: '08:00', end: '17:00' };

  // Before the window: usable, but kept for its owner and tried last.
  const early = credentialState(account({ low_usage: 'restrained' }), { window }, NOW);
  assert.equal(early.headline, 'low-usage day');
  assert.equal(early.detail, 'signed out at 08:00');

  // Inside it: not a cap at all. The router holds no session, and the console
  // has to say that rather than implying the account merely has little left.
  const lab = credentialState(account({ low_usage: 'blackout' }), { window }, NOW);
  assert.equal(lab.headline, 'signed out for the day');
  assert.equal(lab.detail, 'until 17:00');
  assert.equal(lab.tone, 'off');
  assert.match(lab.hint, /08:00/);

  // Blackout outranks a spent allowance and a cooldown: it is the reason the
  // account is idle, and the more useful thing to read.
  const both = credentialState(
    account({ low_usage: 'blackout', allowance_spent: true, cooldown_until: NOW + 60 }),
    { window },
    NOW,
  );
  assert.equal(both.headline, 'signed out for the day');
});

test('the next account mirrors the router: restrained last, blackout never', () => {
  const credentials = [
    account({ id: 1, username: 'lab', low_usage: 'restrained' }),
    account({ id: 2, username: 'spent', allowance_spent: true }),
    account({ id: 3, username: 'ready' }),
  ];

  // "ready" is third by position but first by policy: the lab account is
  // deferred and the spent one is not eligible at all.
  assert.equal(nextCredential(credentials, {}, NOW).username, 'ready');

  // Preferring the lab account must not drag it back to the front — that is
  // the day the router is meant to leave it alone.
  assert.equal(nextCredential(credentials, { preferredId: 1 }, NOW).username, 'ready');

  // A restrained account is still better than nothing: using it sparingly is
  // the point, so the router would reach for it rather than sit offline.
  assert.equal(nextCredential(credentials.slice(0, 2), {}, NOW).username, 'lab');

  // A blacked-out one never is. The router will not sign in with it, so naming
  // it as next would be a lie the operator then has to debug.
  const shuttered = [
    account({ id: 1, username: 'lab', low_usage: 'blackout' }),
    account({ id: 2, username: 'spent', allowance_spent: true }),
  ];
  assert.equal(nextCredential(shuttered, {}, NOW).username, 'spent');
  assert.equal(nextCredential([shuttered[0]], {}, NOW), null);
});

test('a cooldown still wins over an ordinary ready account', () => {
  const credentials = [
    account({ id: 1, username: 'cooling', cooldown_until: NOW + 5 }),
    account({ id: 2, username: 'ready' }),
  ];
  assert.equal(nextCredential(credentials, {}, NOW).username, 'ready');
});
