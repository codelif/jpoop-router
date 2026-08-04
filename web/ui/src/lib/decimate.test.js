import assert from 'node:assert/strict';
import test from 'node:test';

import { decimate, bucketsFor } from './decimate.js';

const magnitude = (s) => s.v;

test('a series small enough to draw is left alone', () => {
  const samples = Array.from({ length: 40 }, (_, v) => ({ v }));
  assert.equal(decimate(samples, 120, magnitude), samples);
});

test('thinning keeps the peak', () => {
  // The reason this is not a stride: a spike is the one thing a throughput
  // chart exists to show, and every nth sample is exactly the rule most likely
  // to step over it.
  const samples = Array.from({ length: 2000 }, (_, i) => ({ v: 0 }));
  samples[977] = { v: 9_000_000 };

  const thinned = decimate(samples, 120, magnitude);
  assert.ok(thinned.length < samples.length);
  assert.ok(
    thinned.some((sample) => sample.v === 9_000_000),
    'the only spike in the series was thinned away',
  );
});

test('thinning keeps the trough', () => {
  // The other half of the envelope. Keeping maxima alone draws a link that was
  // never idle, which reads as a busier fortnight than actually happened.
  const samples = Array.from({ length: 2000 }, () => ({ v: 5_000_000 }));
  samples[1301] = { v: 0 };

  const thinned = decimate(samples, 120, magnitude);
  assert.ok(
    thinned.some((sample) => sample.v === 0),
    'the only quiet moment in the series was thinned away',
  );
});

test('order is preserved, so the trace still reads left to right', () => {
  const samples = Array.from({ length: 5000 }, (_, i) => ({
    v: Math.sin(i / 40) * 1000 + 1000,
    at: i,
  }));
  const thinned = decimate(samples, 200, magnitude);

  for (let i = 1; i < thinned.length; i += 1) {
    assert.ok(thinned[i].at >= thinned[i - 1].at, `sample ${i} went backwards in time`);
  }
  // Two per bucket at most, and never more than it was handed.
  assert.ok(thinned.length <= 400);
  assert.ok(thinned.length < samples.length);
});

test('samples come back untouched rather than averaged', () => {
  // Averaging would put values on the chart that were never measured, and the
  // tooltip reads its numbers straight off these.
  const samples = Array.from({ length: 1000 }, (_, i) => ({ v: i, at: i * 60, tag: 'real' }));
  for (const sample of decimate(samples, 100, magnitude)) {
    assert.equal(sample.tag, 'real');
    assert.equal(sample.at, sample.v * 60);
  }
});

test('a chart with no measured width still gets a sensible budget', () => {
  // Charts render once before layout settles; thinning to a triangle in that
  // frame would be a visible flicker on every load.
  assert.equal(bucketsFor(0), 450);
  assert.equal(bucketsFor(undefined), 450);
  assert.equal(bucketsFor(120), 120);
  assert.equal(bucketsFor(900), 450);
});
