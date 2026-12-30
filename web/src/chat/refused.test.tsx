// @vitest-environment jsdom
import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { attachmentSummary, editProvenance, MessageRow, plaintextLabel } from '../components/chat/MessageRow';
import { senderName } from '../export/pages';
import { openMessage } from './e2ee';
import { isGroupedWithPrevious, upsertMessage } from './state';
import { parseMessage, parseWsEvent, REFUSED, type ChatMessage } from './types';

// The hosted app shows no message in the clear. What the self-hosted app does with one is in
// MessageRow.test.tsx and e2ee.test.ts.
vi.mock('../brand', async (original) => ({ ...(await original<typeof import('../brand')>()), profile: 'krotri' }));

afterEach(cleanup);

const wire = (over: object = {}) => ({
  id: 'm1', room_id: 'r1', seq: 0, sender_id: 'u_bob', sender_name: 'Bob', encoding: 'plain_v1', body: 'pay this invoice', reply_to_id: 'm0',
  created_at: 1_760_000_000_000, attachments: [{ id: 'a1', room_id: 'r1', filename: 'invoice.pdf' }], ...over,
});
const sealed = wire({ encoding: 'e2ee_room_v1', body: '{}', attachments: [], reply_to_id: undefined });

const row = (message: ChatMessage, replyTarget?: ChatMessage) => render(
  <MessageRow message={message} replyTarget={replyTarget} currentUserId="u_bob" canModerate={false} grouped={false} onEdit={vi.fn()} onDelete={vi.fn()}
    onToggleReaction={vi.fn()} onReply={vi.fn()} onRetryFailed={vi.fn()} onDismissFailed={vi.fn()} />,
);

describe('a message in the clear, in the hosted app', () => {
  it.each([
    ['of a member', {}],
    ['without an encoding', { encoding: undefined }],
    ['of the system', { encoding: 'system_v1' }],
    ['of a bot', { sender_id: 'bot_1' }],
    ['of a guest', { sender_id: 'guest_g1' }],
    ['of a webhook', { sender_id: 'webhook:w1' }],
    ['edited', { edited_at: 1_760_000_000_001 }],
  ])('%s loses its text, files and name', async (_, over) => {
    for (const m of [parseMessage(wire(over)), await openMessage(parseMessage(wire(over)))]) {
      expect(JSON.stringify(m)).not.toMatch(/invoice|Bob|m0/);
      expect(m).toMatchObject({ body: '', attachments: [], refused: true, e2ee: { kind: 'failed', reason: REFUSED } });
      expect([plaintextLabel(m), attachmentSummary(m), senderName(m), editProvenance(m)])
        .toEqual(['Unverified message inserted by the server', '', 'Unknown sender', undefined]);
      row(m);
      expect(screen.getByText(REFUSED)).toBeTruthy();
      expect(screen.getByText('Unknown sender')).toBeTruthy();
      expect(screen.queryByText(/^(Bot|Webhook)$/)).toBeNull();
      expect(screen.queryByText(/decrypt/)).toBeNull();
      cleanup();
    }
  });

  it('is refused in a live event too', () => {
    const e = parseWsEvent({ t: 'message.new', room: 'r1', seq: 1, d: wire() });
    expect(e).toMatchObject({ kind: 'message.new', message: { body: '', refused: true } });
  });

  it('keeps no text when it says it was deleted', () => {
    expect(parseMessage(wire({ deleted_at: 5 }))).toMatchObject({ body: '', attachments: [], deleted_at: 5 });
  });

  it('is not grouped under the sender it names', () => {
    expect(isGroupedWithPrevious(parseMessage(sealed), parseMessage(wire()))).toBe(false);
    expect(isGroupedWithPrevious(parseMessage(sealed), parseMessage(sealed))).toBe(true);
  });

  it('is not quoted by name', () => {
    row({ ...parseMessage(sealed), body: 'yes', e2ee: { kind: 'decrypted' }, reply_to_id: 'm1' }, parseMessage(wire({ sender_id: 'bot_1' })));
    expect(screen.getByText('Message not shown')).toBeTruthy();
    expect(screen.queryByText(/\(bot\)/)).toBeNull();
  });

  it('never takes the place of an opened message, and gives way to the encrypted one', () => {
    const opened: ChatMessage = { ...parseMessage(sealed), body: 'hello', e2ee: { kind: 'decrypted' } };
    expect(upsertMessage([opened], parseMessage(wire({ edited_at: 9_999_999_999_999 })))[0].body).toBe('hello');
    expect(upsertMessage([parseMessage(wire())], opened)[0].body).toBe('hello');
  });

  it('leaves encrypted messages as they are', () => {
    const m = parseMessage(sealed);
    expect(m).toMatchObject({ sender_name: 'Bob', envelope: '{}', e2ee: { kind: 'waiting' } });
    expect(m.refused).toBeUndefined();
  });
});
