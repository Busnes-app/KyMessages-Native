// The account footer's words, the same in every app (README "Account footer").

const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];
const text = value => (typeof value === 'string' ? value.trim() : '');

/** The name the footer shows: the profile name, else the email, else "Account". Never a username or ID. */
export function accountName(user) {
  return text(user?.name) || text(user?.email) || 'Account';
}

/** Bytes in binary units with one decimal, as KyDrive's meter: 0 B, 1.5 KiB, 10.0 GiB. */
export function formatBytes(n) {
  let value = Number.isFinite(n) && n > 0 ? n : 0;
  let unit = 0;
  // Compare the rounded figure, so 1048575 B reads 1.0 MiB, not 1024.0 KiB.
  while (Number(value.toFixed(1)) >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit++;
  }
  return unit ? `${value.toFixed(1)} ${units[unit]}` : `${Math.floor(value)} B`;
}

/**
 * Everything the storage meter shows, or null when there is no size (no meter).
 * valuenow is clamped to valuemax, as role="meter" requires; text still says the real figure.
 */
export function storageMeter(used, size) {
  if (!(Number.isFinite(size) && size > 0)) return null;
  const valuenow = Math.min(size, Number.isFinite(used) && used > 0 ? used : 0);
  return {
    text: `${formatBytes(used)} of ${formatBytes(size)} used`,
    percent: (valuenow / size) * 100,
    valuenow,
    valuemax: size,
  };
}
