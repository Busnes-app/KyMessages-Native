/** The name the footer shows: the profile name, else the email, else "Account". Never a username or ID. */
export function accountName(user?: { name?: string | null; email?: string | null } | null): string;
/** Bytes in binary units with one decimal, as KyDrive's meter: 0 B, 1.5 KiB, 10.0 GiB. */
export function formatBytes(n: number): string;
/** Everything the storage meter shows, or null when there is no size (no meter). */
export function storageMeter(
  used: number,
  size: number | null | undefined,
): { text: string; percent: number; valuenow: number; valuemax: number } | null;
