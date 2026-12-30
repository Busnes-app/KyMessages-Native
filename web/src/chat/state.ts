import { OLDER, versionAfter } from '../crypto/records';
import type { ChatMessage, ChatReactionSummary, ChatRoomSummary } from './types';

// Messages known deleted, newest few thousand: a deletion that arrives before its message, or
// before a history page or response still on its way, still wins when they land.
const deleted = new Map<string, number>();
const MAX_DELETED = 10_000;

/** Remembers that a message was deleted, so no later copy of it shows its content again. */
export function rememberDeleted(id: string, at: number): void {
  deleted.delete(id);
  deleted.set(id, at);
  for (const old of deleted.keys()) {
    if (deleted.size <= MAX_DELETED) break;
    deleted.delete(old);
  }
}

/** Forgets every remembered deletion (sign-out). */
export function forgetDeleted(): void {
  deleted.clear();
}

/** A message as a tombstone: no text, files or keys of any kind. */
export function tombstone(m: ChatMessage, at: number): ChatMessage {
  return { ...m, body: '', attachments: [], files: undefined, filesState: undefined, plainIds: undefined, original: undefined, envelope: undefined, deleted_at: at };
}

const settle = (m: ChatMessage): ChatMessage => {
  if (m.deleted_at !== undefined) rememberDeleted(m.id, m.deleted_at);
  const at = deleted.get(m.id);
  return at === undefined ? m : tombstone(m, at);
};

/** A copy of a message as versions are compared; proven: its sender checked, or this user's own backup. */
export interface CopyVersion { n: number; h: string; proven: boolean; edited_at: number }
export const copyVersion = (m: Pick<ChatMessage, 'revision' | 'revisionHash' | 'e2ee' | 'edited_at'>): CopyVersion => ({
  n: m.revision ?? 0, h: m.revisionHash ?? '', proven: !(m.e2ee?.kind === 'decrypted' && (m.e2ee.trust === 'unverified' || m.e2ee.trust === 'backup-unproven')), edited_at: m.edited_at ?? 0,
});

/** Whether an opened copy takes the place of another: proven before unproven, else by version, and by edited_at within one. */
export function replaces(incoming: CopyVersion, held: CopyVersion): boolean {
  if (incoming.proven !== held.proven) return incoming.proven;
  if (incoming.n !== held.n || incoming.h !== held.h) return versionAfter(held, incoming, true).show;
  return incoming.edited_at >= held.edited_at;
}

/** What the on-device search index holds of a message: a change means it is indexed again. */
export function searchSignature(m: ChatMessage): string {
  const names = (m.files ?? []).map((f) => f.name).join('\u0001');
  const v = copyVersion(m);
  return [m.body, v.edited_at, v.n, v.h, v.proven, m.deleted_at ?? '', m.delivery.kind, m.e2ee?.kind ?? '', names].join('\u0000');
}

/**
 * Which of two copies of one message to keep: a deletion always wins, and a copy older than the
 * one held (an earlier edit, a stale page or response) never replaces it. The server orders a
 * message's edits strictly (edited_at), so equal times are the same version. What the versions say
 * of themselves goes first (replaces); a refused one never replaces what is shown. Nor does a copy under another sender, or one that is no longer encrypted.
 */
function keep(held: ChatMessage, incoming: ChatMessage): ChatMessage {
  if (held.deleted_at && !incoming.deleted_at) return held;
  if (incoming.sender_id !== held.sender_id) return incoming.deleted_at ? tombstone(held, incoming.deleted_at) : held;
  if (!incoming.deleted_at && held.e2ee?.kind === 'decrypted') {
    if (incoming.encoding !== held.encoding || (incoming.e2ee?.kind === 'failed' && incoming.e2ee.reason === OLDER)) return held;
    if (incoming.e2ee?.kind === 'decrypted') return replaces(copyVersion(incoming), copyVersion(held)) ? incoming : held;
    // A copy that can't be opened here is no news of a version that could be; only its reactions are.
    if ((incoming.edited_at ?? 0) === (held.edited_at ?? 0)) return { ...held, reactions: incoming.reactions };
  }
  if (!incoming.deleted_at && (held.edited_at ?? 0) > (incoming.edited_at ?? 0)) return held;
  return incoming;
}

/**
 * The one rule for confirming a send, whichever path its message arrives by (socket, REST, a page,
 * a late key): an unsent copy (sending or failed) is resolved only by a synced message from the
 * same sender that seals that send's idempotency key as its `ref`. A reply without it resolves nothing.
 */
export function resolvePending(list: ChatMessage[]): ChatMessage[] {
  const confirmed = new Set(list.flatMap((m) => {
    const key = confirmedSendKey(m);
    return key === undefined ? [] : [key];
  }));
  if (confirmed.size === 0) return list;
  const next = list.filter((m) => {
    const key = pendingSendKey(m);
    return key === undefined || !confirmed.has(key);
  });
  return next.length === list.length ? list : next;
}

const sendKey = (m: ChatMessage, ref: string) => `${m.room_id}\u0000${m.sender_id}\u0000${ref}`;
const confirmedSendKey = (m: ChatMessage) => m.delivery.kind === 'synced' && m.ref ? sendKey(m, m.ref) : undefined;
const pendingSendKey = (m: ChatMessage) => m.delivery.kind !== 'synced' ? sendKey(m, m.delivery.idempotencyKey) : undefined;

export function confirmsSend(pending: ChatMessage, incoming: ChatMessage): boolean {
  const key = pendingSendKey(pending);
  return key !== undefined && key === confirmedSendKey(incoming);
}

/** Insert or replace a message, keeping deletions and newer edits, and confirming its send. */
export function upsertMessage(list: ChatMessage[], incoming: ChatMessage): ChatMessage[] {
  const arrived = settle(incoming);
  const idx = list.findIndex((m) => m.id === arrived.id);
  let next: ChatMessage[];
  if (idx >= 0) {
    const held = list[idx];
    next = [...list];
    const kept = keep(held, arrived);
    next[idx] = kept === held ? held : { ...kept, reactions: kept.reactions.length > 0 || kept.refused ? kept.reactions : held.reactions };
  } else {
    next = [...list, arrived];
  }
  return resolvePending(sortMessages(next));
}

/** Merge a batch of historical or catch-up messages without duplicates. */
export function mergeMessageBatch(existing: ChatMessage[], incoming: ChatMessage[]): ChatMessage[] {
  if (incoming.length === 0) return existing;
  const byId = new Map<string, ChatMessage>();
  for (const m of existing) {
    byId.set(m.id, m);
  }
  for (const raw of incoming) {
    const m = settle(raw);
    const held = byId.get(m.id);
    byId.set(m.id, held ? keep(held, m) : m);
  }
  return resolvePending(sortMessages(Array.from(byId.values())));
}

/** Replaces a history slice while preserving the local copies needed to retry or dismiss sends. */
export function replaceMessageHistory(existing: ChatMessage[], incoming: ChatMessage[]): ChatMessage[] {
  return mergeMessageBatch(existing.filter((m) => m.delivery.kind !== 'synced'), incoming);
}

function sortMessages(list: ChatMessage[]): ChatMessage[] {
  return [...list].sort((a, b) => {
    const aPending = a.delivery.kind !== 'synced';
    const bPending = b.delivery.kind !== 'synced';
    if (aPending !== bPending) return aPending ? 1 : -1;
    if (a.seq !== b.seq) return a.seq - b.seq;
    return a.created_at - b.created_at;
  });
}

/** Apply a reaction delta (add or remove) immutably to a message list. */
export function applyReactionDelta(
  list: ChatMessage[],
  messageId: string,
  userId: string,
  emoji: string,
  added: boolean,
): ChatMessage[] {
  return list.map((msg) => {
    if (msg.id !== messageId || msg.refused) return msg;
    const reactions = applyReactionToSummaries(msg.reactions, userId, emoji, added);
    return { ...msg, reactions };
  });
}

function applyReactionToSummaries(
  reactions: ChatReactionSummary[],
  userId: string,
  emoji: string,
  added: boolean,
): ChatReactionSummary[] {
  const existing = reactions.find((r) => r.emoji === emoji);
  if (added) {
    if (!existing) {
      return [...reactions, { emoji, user_ids: [userId], count: 1 }];
    }
    if (existing.user_ids.includes(userId)) {
      return reactions;
    }
    return reactions.map((r) =>
      r.emoji === emoji ? { ...r, user_ids: [...r.user_ids, userId], count: r.user_ids.length + 1 } : r,
    );
  }
  if (!existing) return reactions;
  const nextUsers = existing.user_ids.filter((id) => id !== userId);
  if (nextUsers.length === 0) {
    return reactions.filter((r) => r.emoji !== emoji);
  }
  return reactions.map((r) => (r.emoji === emoji ? { ...r, user_ids: nextUsers, count: nextUsers.length } : r));
}

/** After a restore of the server a room goes on numbering at the time in Unix ms, far above any count of messages. */
export const isRestoreNumber = (seq: number): boolean => seq >= 1e12;

/** A restore raises a room's number by at least this much (internal/store/restore.go restoreGap). */
export const RESTORE_GAP = 1_000;

/** Sort rooms cleanly: active rooms first, then by recent activity (`last_seq` / `created_at`) and name. */
export function sortRooms(rooms: ChatRoomSummary[]): ChatRoomSummary[] {
  return [...rooms].sort((a, b) => {
    const aClosed = Boolean(a.closed_at);
    const bClosed = Boolean(b.closed_at);
    if (aClosed !== bClosed) return aClosed ? 1 : -1;
    if (b.unread_count !== a.unread_count) return b.unread_count - a.unread_count;
    return a.name.localeCompare(b.name, undefined, { sensitivity: 'base' });
  });
}

/** Decide whether two consecutive messages belong to the same visual sender cluster (within 5 minutes). */
export function isGroupedWithPrevious(prev: ChatMessage | undefined, curr: ChatMessage): boolean {
  if (!prev) return false;
  if (prev.sender_id !== curr.sender_id) return false;
  if (prev.refused !== curr.refused) return false; // it is not that sender's
  if (curr.reply_to_id) return false;
  if (prev.deleted_at || curr.deleted_at) return false;
  return Math.abs(curr.created_at - prev.created_at) < 5 * 60 * 1000 && sameCalendarDay(prev.created_at, curr.created_at);
}

export function sameCalendarDay(aMs: number, bMs: number): boolean {
  const a = new Date(aMs);
  const b = new Date(bMs);
  return a.getFullYear() === b.getFullYear() && a.getMonth() === b.getMonth() && a.getDate() === b.getDate();
}

export function formatTime(ms: number): string {
  return new Date(ms).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });
}

export function formatDayDivider(ms: number): string {
  const d = new Date(ms);
  const now = new Date();
  if (sameCalendarDay(ms, now.getTime())) return 'Today';
  const yesterday = new Date(now);
  yesterday.setDate(now.getDate() - 1);
  if (sameCalendarDay(ms, yesterday.getTime())) return 'Yesterday';
  return d.toLocaleDateString([], { weekday: 'short', month: 'short', day: 'numeric' });
}

export function initialsFor(name: string): string {
  const trimmed = name.trim();
  if (!trimmed) return '?';
  const parts = trimmed.split(/\s+/).filter(Boolean);
  if (parts.length === 1) return parts[0].slice(0, 2).toUpperCase();
  return `${parts[0][0]}${parts[parts.length - 1][0]}`.toUpperCase();
}

/** Webhook posts choose their own sender_name, so they must never pass for a member. */
export function isWebhookSender(senderId: string): boolean {
  return senderId.startsWith('webhook:');
}

/** Meeting guests post as guest_ IDs; they have no encryption keys. */
export function isGuestSender(senderId: string): boolean {
  return senderId.startsWith('guest_');
}

/** Native bot accounts have bot_ user IDs; mark their posts and member rows distinctly. */
export function isBotSender(senderId: string): boolean {
  return senderId.startsWith('bot_');
}
