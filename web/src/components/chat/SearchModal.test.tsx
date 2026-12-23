import 'fake-indexeddb/auto';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import type { ChatMessage, ChatRoomSummary } from '../../chat/types';
import { OLDER } from '../../crypto/records';
import { deleteCryptoStores, openCryptoStore } from '../../crypto/store';
import { forgetSearchIndex, searchIndexFor } from '../../chat/searchIndex';

const fetchMessage = vi.fn();
vi.mock('../../chat/client', async (original) => ({ ...(await original<object>()), fetchMessage: (room: string, id: string) => fetchMessage(room, id) }));
const { ChatRequestError } = await import('../../chat/client');
const { SearchModal } = await import('./ChatModals');

// Search with the real index and the real record of what this device has shown.

const rooms = [{ id: 'r1', name: 'general', kind: 'channel', is_private: false }] as ChatRoomSummary[];
const version = (id: string, n: number, body: string, extra: Partial<ChatMessage> = {}): ChatMessage => ({
  id, tenant_id: 't', room_id: 'r1', seq: 1, sender_id: 'u1', sender_name: 'Ana', encoding: 'e2ee_room_v1', body, created_at: 1795334400000,
  reactions: [], attachments: [], delivery: { kind: 'synced' }, e2ee: { kind: 'decrypted' }, ...(n ? { revision: n, revisionHash: `h${n}` } : {}), ...extra,
});
const show = async (id: string, n: number) => {
  const store = await openCryptoStore('me');
  await store.write([[`rev:r1:u1:${id}`, { n, h: `h${n}` }]]);
  store.close();
};
const search = async (text: string) => fireEvent.change(await screen.findByRole('combobox', { name: 'Search messages' }), { target: { value: text } });
const open = () => render(<SearchModal userId="me" rooms={rooms} activeRoomId="r1" onClose={() => undefined} onSelectHit={() => undefined} />);
const reading = /reading them again/;
const unread = /could not be read again/;

beforeEach(() => { fetchMessage.mockReset(); });
afterEach(async () => {
  cleanup();
  await forgetSearchIndex();
  await deleteCryptoStores();
});

it('never shows a text older than one this device has shown, and reads it again', async () => {
  const index = await searchIndexFor('me');
  await index.put([version('m1', 1, 'budget draft'), version('m2', 0, 'budget of the team')]);
  await show('m1', 2); // shown here, but it never reached the index
  let answer: (m: ChatMessage) => void = () => undefined;
  fetchMessage.mockImplementation(() => new Promise<ChatMessage>((resolve) => { answer = resolve; }));
  open();
  expect(await screen.findByText(reading)).toBeTruthy();
  await search('budget');
  expect((await screen.findAllByRole('option')).map((o) => o.textContent)).toEqual([expect.stringContaining('budget of the team')]);
  expect(fetchMessage.mock.calls).toEqual([['r1', 'm1']]); // whatever is typed
  answer(version('m1', 2, 'budget final'));
  expect(await screen.findByText('final', { exact: false })).toBeTruthy();
  expect(screen.queryByText('draft', { exact: false })).toBeNull();
  expect(screen.queryByText(reading)).toBeNull();
  expect(screen.queryByText(unread)).toBeNull();
});

it('says so when such a text could not be read again', async () => {
  await (await searchIndexFor('me')).put([version('m1', 1, 'budget draft')]);
  await show('m1', 2);
  fetchMessage.mockResolvedValue(version('m1', 0, '', { e2ee: { kind: 'failed', reason: OLDER } }));
  open();
  expect(await screen.findByText(unread)).toBeTruthy();
  await search('budget');
  expect(await screen.findByText('No matching messages found.')).toBeTruthy();
  cleanup();
  fetchMessage.mockRejectedValue(new ChatRequestError(404, 'gone')); // deleted meanwhile
  open();
  await waitFor(() => expect(fetchMessage).toHaveBeenCalledTimes(2));
  await search('budget');
  expect(await screen.findByText('No matching messages found.')).toBeTruthy();
  expect(screen.queryByText(unread)).toBeNull();
});

it('compares with what was shown since the search was opened, and marks an unverified text', async () => {
  await (await searchIndexFor('me')).put([version('m1', 1, 'budget draft'), version('m3', 1, 'budget from elsewhere', { e2ee: { kind: 'decrypted', trust: 'unverified' } })]);
  open();
  await search('budget');
  expect(await screen.findAllByRole('option')).toHaveLength(2);
  expect(screen.getAllByText('Sent from a device its owner has not verified')).toHaveLength(1);
  expect(screen.queryByText(unread)).toBeNull();
  await show('m1', 2);
  await search('budget ');
  await search('budge');
  await waitFor(() => expect(screen.getAllByRole('option')).toHaveLength(1));
  expect(await screen.findByText(unread)).toBeTruthy();
  expect(fetchMessage).not.toHaveBeenCalled();
});
