import { afterEach, describe, expect, it, vi } from 'vitest';
import { GuestChatOff, sendGuestMessage } from './client';

afterEach(() => vi.unstubAllGlobals());

const reply = (status: number, body: unknown) => vi.fn(async () => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } }));

describe('guest chat (owner D6)', () => {
  it('reads a hosted refusal as guest chat off, so the composer goes', async () => {
    vi.stubGlobal('fetch', reply(403, { error: "Meeting chat is end-to-end encrypted, so guests can't send messages yet", code: 'e2ee_required' }));
    await expect(sendGuestMessage('tok', 'hi')).rejects.toBeInstanceOf(GuestChatOff);
  });

  it('keeps any other refusal an ordinary error', async () => {
    vi.stubGlobal('fetch', reply(403, { error: 'Guest session expired' }));
    const e = await sendGuestMessage('tok', 'hi').catch((x: unknown) => x);
    expect(e).toBeInstanceOf(Error);
    expect(e).not.toBeInstanceOf(GuestChatOff);
  });
});
