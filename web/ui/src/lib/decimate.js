/**
 * Thinning a series to the width it will actually be drawn at.
 *
 * The history chart plots one-minute rollups over a fortnight — twenty thousand
 * samples — into a panel that is 900 CSS pixels on a desktop and 330 on a
 * phone. Every one of those samples becomes a coordinate pair in a path string
 * the browser has to parse, and sixty of them land on each pixel column, where
 * fifty-nine are painted over by the last one. The picture is identical with a
 * fraction of the work.
 *
 * The thinning has to be honest about it, though. Taking every nth sample drops
 * spikes, and on a throughput chart the spike is the whole point — a stride
 * that happens to miss the evening's transfer draws a quiet fortnight that did
 * not happen. So each bucket contributes both its lowest and its highest
 * sample, in the order they occurred: the envelope survives exactly, and only
 * the wiggle inside a single pixel column is lost.
 */

/**
 * Reduces `samples` to at most `2 × buckets` points, preserving the extremes.
 *
 * `magnitude` extracts the number to compare by; the samples themselves are
 * returned untouched, so timestamps and any other fields stay real rather than
 * being averaged into values that were never measured.
 */
export function decimate(samples, buckets, magnitude) {
  if (!Array.isArray(samples) || samples.length <= buckets * 2) return samples ?? [];

  const size = samples.length / buckets;
  const out = [];

  for (let bucket = 0; bucket < buckets; bucket += 1) {
    const start = Math.floor(bucket * size);
    const end = Math.min(samples.length, Math.floor((bucket + 1) * size));
    if (end <= start) continue;

    let low = start;
    let high = start;
    for (let index = start + 1; index < end; index += 1) {
      const value = magnitude(samples[index]);
      if (value < magnitude(samples[low])) low = index;
      if (value > magnitude(samples[high])) high = index;
    }

    // In the order they happened, so the trace still reads left to right.
    const [first, second] = low <= high ? [low, high] : [high, low];
    out.push(samples[first]);
    if (second !== first) out.push(samples[second]);
  }

  return out;
}

/**
 * How many buckets a chart of this width deserves.
 *
 * One bucket per two CSS pixels: each contributes two points, so the result is
 * about one point per pixel, which is the most a line can show. Clamped at the
 * bottom so a chart rendered before layout has settled is not thinned to a
 * triangle.
 */
export function bucketsFor(width) {
  return Math.max(120, Math.round((width || 900) / 2));
}
