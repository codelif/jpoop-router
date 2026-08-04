/**
 * Display formatting.
 *
 * Network quantities use decimal units throughout: link rates, ISP quotas, and
 * captive-portal allowances are all quoted in decimal, so showing MiB here
 * would disagree with every other number the operator compares against.
 */

const BYTE_UNITS = ['B', 'kB', 'MB', 'GB', 'TB', 'PB'];
const BIT_UNITS = ['bps', 'kbps', 'Mbps', 'Gbps'];

export function bytes(value) {
  const amount = Number(value) || 0;
  if (amount < 1000) return `${Math.round(amount)} B`;

  let scaled = amount;
  let unit = 0;
  while (scaled >= 1000 && unit < BYTE_UNITS.length - 1) {
    scaled /= 1000;
    unit += 1;
  }
  return `${scaled.toFixed(scaled < 10 ? 1 : 0)} ${BYTE_UNITS[unit]}`;
}

export function bitrate(value) {
  const amount = Number(value) || 0;
  if (amount < 1000) return `${Math.round(amount)} bps`;

  let scaled = amount;
  let unit = 0;
  while (scaled >= 1000 && unit < BIT_UNITS.length - 1) {
    scaled /= 1000;
    unit += 1;
  }
  return `${scaled.toFixed(scaled < 10 ? 1 : 0)} ${BIT_UNITS[unit]}`;
}

/**
 * Renders a rate, or a dash when a device is effectively idle.
 *
 * A table of "0 bps" rows is visual noise that hides the devices actually
 * moving traffic, which is the only reason to look at the column.
 */
export function bitrateShort(value) {
  const amount = Number(value) || 0;
  return amount < 1000 ? '—' : bitrate(amount);
}

/** Splits a rate into value and unit, for tiles that style them separately. */
export function bitrateParts(value) {
  const formatted = bitrate(value);
  const index = formatted.lastIndexOf(' ');
  return { value: formatted.slice(0, index), unit: formatted.slice(index + 1) };
}

export function duration(seconds) {
  const total = Math.max(0, Math.floor(Number(seconds) || 0));
  const days = Math.floor(total / 86400);
  const hours = Math.floor((total % 86400) / 3600);
  const minutes = Math.floor((total % 3600) / 60);

  if (days > 0) return `${days}d ${hours}h`;
  if (hours > 0) return `${hours}h ${minutes}m`;
  if (minutes > 0) return `${minutes}m`;
  return `${total}s`;
}

/** Renders how long ago a unix timestamp was. */
export function since(timestamp) {
  if (!timestamp) return 'never';
  // Floor the difference rather than the clock: callers derive timestamps from
  // Date.parse()/1000, which is fractional, and the seconds branch below
  // interpolates the number directly.
  const seconds = Math.floor(Date.now() / 1000 - Number(timestamp));
  if (seconds < 0) return 'just now';
  if (seconds < 10) return 'just now';
  if (seconds < 90) return `${seconds}s ago`;
  return `${duration(seconds)} ago`;
}

export function clockTime(timestamp) {
  if (!timestamp) return '—';
  return new Date(Number(timestamp) * 1000).toLocaleTimeString([], {
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  });
}

export function dateTime(timestamp) {
  if (!timestamp) return 'never';
  const date = new Date(Number(timestamp) * 1000);
  const options = {
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  };
  if (date.getFullYear() !== new Date().getFullYear()) options.year = 'numeric';
  return date.toLocaleString([], options);
}

export function temperature(milliCelsius) {
  if (!milliCelsius) return '—';
  return `${(Number(milliCelsius) / 1000).toFixed(1)}°`;
}

export function percent(part, whole) {
  if (!whole) return 0;
  return Math.min(100, Math.max(0, (Number(part) / Number(whole)) * 100));
}

/**
 * Classifies wireless signal strength.
 *
 * The thresholds are the practical ones for 802.11: above -60 dBm a link runs
 * at full rate, by -70 dBm throughput is visibly degraded, and past -80 dBm the
 * association is barely usable.
 */
export function signalQuality(dbm) {
  const value = Number(dbm);
  if (!value) return { label: 'unknown', status: 'muted' };
  if (value >= -60) return { label: 'strong', status: 'good' };
  if (value >= -70) return { label: 'fair', status: 'warning' };
  if (value >= -80) return { label: 'weak', status: 'serious' };
  return { label: 'very weak', status: 'critical' };
}

/** Maps a credential's last portal verdict to a display label and status. */
export function credentialStatus(status) {
  switch (status) {
    case 'working':
      return { label: 'working', status: 'good' };
    case 'quota_exceeded':
      return { label: 'quota spent', status: 'warning' };
    case 'rejected':
      return { label: 'rejected', status: 'critical' };
    case 'network_error':
      return { label: 'unreachable', status: 'serious' };
    case 'portal_error':
      return { label: 'portal error', status: 'serious' };
    default:
      return { label: 'untried', status: 'muted' };
  }
}
