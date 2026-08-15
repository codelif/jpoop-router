/**
 * Daily allowances, as the console edits them.
 *
 * Three states, and one text field has to express all of them: empty means
 * "take the site default", zero means "never cap this one", and anything else
 * is an override. That is why these pass null around instead of falling back
 * to a number — collapsing the first two would leave no way to say "never cap
 * my own laptop", which is the first thing the router's owner wants.
 *
 * Gigabytes are decimal here, as everywhere else in this console and in the
 * configuration file, so "4 GB" means the same thing in all three places.
 */

const BYTES_PER_GB = 1e9;

/** Renders a stored allowance for the input, empty when it is inherited. */
export function toField(limit) {
  if (limit === null || limit === undefined) return '';
  const gb = Number(limit) / BYTES_PER_GB;
  // Trailing zeroes read as false precision on a field somebody typed "4" into.
  return String(Number(gb.toFixed(3)));
}

/**
 * Reads what was typed, in bytes.
 *
 * Returns `{ ok: false }` rather than guessing at anything that is not a
 * number: a mistyped allowance that silently became 0 would take a device off
 * the network, which is a poor thing to do quietly.
 */
export function fromField(text) {
  const raw = String(text ?? '').trim();
  if (raw === '') return { ok: true, limit: null };

  const gb = Number(raw);
  if (!Number.isFinite(gb) || gb < 0) return { ok: false, limit: null };
  return { ok: true, limit: Math.round(gb * BYTES_PER_GB) };
}

/** Whether a resolved allowance means "no cap". */
export function unlimited(limit) {
  return !limit || Number(limit) <= 0;
}

/** How far into its allowance something is, as a percentage for a bar. */
export function share(spent, limit) {
  if (unlimited(limit)) return 0;
  return Math.min(100, (Number(spent) / Number(limit)) * 100);
}

/** Renders minutes since local midnight as "08:00". */
export function clock(minutes) {
  const total = Math.max(0, Math.round(Number(minutes) || 0));
  return `${String(Math.floor(total / 60)).padStart(2, '0')}:${String(total % 60).padStart(2, '0')}`;
}

/**
 * The hours a low-usage window covers, for naming them in the console.
 *
 * The console quotes these back rather than making an operator open the
 * configuration file to find out what "signed out for the day" means in hours.
 */
export function windowHours(limits) {
  if (!limits) return null;
  return {
    start: clock(limits.low_usage_window_start),
    end: clock(limits.low_usage_window_end),
  };
}

/** The weekdays a low-usage day selector offers, in the order a week runs. */
export const WEEKDAYS = [
  { value: 'mon', label: 'M', name: 'Monday' },
  { value: 'tue', label: 'T', name: 'Tuesday' },
  { value: 'wed', label: 'W', name: 'Wednesday' },
  { value: 'thu', label: 'T', name: 'Thursday' },
  { value: 'fri', label: 'F', name: 'Friday' },
  { value: 'sat', label: 'S', name: 'Saturday' },
  { value: 'sun', label: 'S', name: 'Sunday' },
];

/** Splits the stored "mon,wed" form into a list the selector can bind to. */
export function parseDays(stored) {
  return String(stored ?? '')
    .split(',')
    .map((day) => day.trim().toLowerCase())
    .filter((day) => WEEKDAYS.some((weekday) => weekday.value === day));
}
