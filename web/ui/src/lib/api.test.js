import assert from 'node:assert/strict';
import test from 'node:test';

import { mergeStreamFrame } from './api.js';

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
    { mac: 'aa', label: 'laptop', rx_bps: 10, tx_bps: 20, today_rx: 30, today_tx: 40 },
  ]);
  assert.equal('rates' in state, false);
  assert.equal('usage' in state, false);
});

test('history patches append and remain bounded', () => {
  const counters = { rates: {}, usage: {} };
  const history = Array.from({ length: 900 }, (_, at) => ({ at }));
  const state = mergeStreamFrame({ history }, { history: [{ at: 900 }] }, counters);

  assert.equal(state.history.length, 900);
  assert.equal(state.history[0].at, 1);
  assert.equal(state.history[899].at, 900);
});
