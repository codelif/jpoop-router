import assert from 'node:assert/strict';
import test from 'node:test';

import { mergeStreamFrame, subscribe } from './api.js';

test('client identity patches preserve separately streamed counters', () => {
  const counters = { rates: {}, usage: {} };
  let state = mergeStreamFrame(
    {},
    {
      clients: [{ mac: 'aa', label: '' }],
      rates: { aa: [10, 20] },
      usage: { aa: [30, 40] },
    },
    counters,
  );

  state = mergeStreamFrame(state, { clients: [{ mac: 'aa', label: 'laptop' }] }, counters);

  assert.deepEqual(state.clients, [
    {
      mac: 'aa',
      label: 'laptop',
      rx_bps: 10,
      tx_bps: 20,
      today_rx: 30,
      today_tx: 40,
      over_allowance: false,
    },
  ]);
  assert.equal('rates' in state, false);
  assert.equal('usage' in state, false);
});

test('the allowance verdict is re-derived as today"s totals stream in', () => {
  const counters = { rates: {}, usage: {} };

  // Under the allowance: the device is fine and the badge stays off.
  let state = mergeStreamFrame(
    {},
    {
      clients: [{ mac: 'aa', limit_bytes: 100, over_allowance: false }],
      rates: { aa: [0, 0] },
      usage: { aa: [40, 40] },
    },
    counters,
  );
  assert.equal(state.clients[0].over_allowance, false);

  // Over it. The totals arrive on the stream and the verdict does not, so a
  // carried-over false here would leave a cut-off device looking healthy.
  state = mergeStreamFrame(state, { usage: { aa: [60, 60] } }, counters);
  assert.equal(state.clients[0].over_allowance, true);

  // A device with no cap is never over it, however much it moves.
  state = mergeStreamFrame(
    {},
    { clients: [{ mac: 'bb', limit_bytes: 0 }], usage: { bb: [9e9, 9e9] } },
    { rates: {}, usage: {} },
  );
  assert.equal(state.clients[0].over_allowance, false);
});

test('history patches append and remain bounded', () => {
  const counters = { rates: {}, usage: {} };
  const history = Array.from({ length: 900 }, (_, at) => ({ at }));
  const state = mergeStreamFrame({ history }, { history: [{ at: 900 }] }, counters);

  assert.equal(state.history.length, 900);
  assert.equal(state.history[0].at, 1);
  assert.equal(state.history[899].at, 900);
});

test('v2 tuple history patches expand into chart points', () => {
  const counters = { rates: {}, usage: {} };
  const state = mergeStreamFrame(
    { history: [{ at: 99 }] },
    { history: [[100, 1200, 450, -56, 47_000]] },
    counters,
  );

  assert.deepEqual(state.history, [
    { at: 99 },
    { at: 100, rx_bps: 1200, tx_bps: 450, signal_dbm: -56, temperature_mc: 47_000 },
  ]);
  assert.equal(state.health, undefined);
});

test('stream subscriptions request protocol v2', () => {
  const originalDocument = globalThis.document;
  const originalEventSource = globalThis.EventSource;
  let openedURL;

  globalThis.document = {
    hidden: false,
    addEventListener() {},
    removeEventListener() {},
  };
  globalThis.EventSource = class {
    constructor(url) {
      openedURL = url;
    }
    addEventListener() {}
    close() {}
  };

  try {
    const subscription = subscribe({ view: () => 'overview' });
    assert.equal(new URL(openedURL, 'https://router.test').searchParams.get('v'), '2');
    subscription.stop();
  } finally {
    globalThis.document = originalDocument;
    globalThis.EventSource = originalEventSource;
  }
});
