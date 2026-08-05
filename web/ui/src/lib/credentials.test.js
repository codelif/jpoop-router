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
