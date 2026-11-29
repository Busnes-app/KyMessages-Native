// KM-2 H2: once a room has an encrypted message, a later member message the relay calls
// plaintext was inserted by the server, not sent by that member. The room's lowest encrypted
// seq seen here is pinned, so paging or a refetch cannot move the cutover later.

const key = (roomId: string) => `kym.e2ee-cutover:${roomId}`;

function storage(): Storage | undefined {
  try {
    return typeof localStorage === 'undefined' ? undefined : localStorage;
  } catch {
    return undefined;
  }
}

/** The room's first encrypted message seq seen on this device, if any. */
export function cutover(roomId: string): number | undefined {
  const v = Number(storage()?.getItem(key(roomId)));
  return Number.isSafeInteger(v) && v > 0 ? v : undefined;
}

/** Pins seq as the room's cutover if it is earlier than the one pinned. */
export function noteEncrypted(roomId: string, seq: number): void {
  if (!roomId || !Number.isSafeInteger(seq) || seq <= 0) return;
  const at = cutover(roomId);
  if (at !== undefined && at <= seq) return;
  try {
    storage()?.setItem(key(roomId), String(seq));
  } catch {
    // A full or blocked storage keeps the earlier pin: never weaker than before.
  }
}
