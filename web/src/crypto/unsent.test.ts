import 'fake-indexeddb/auto';
import { afterEach, describe, expect, it } from 'vitest';
import { deleteCryptoStores, openCryptoStore, type CryptoStore } from './store';
import { AddedSince, MAX_UNSENT, UnsentMessages, type UnsentMessage } from './unsent';

afterEach(() => deleteCryptoStores());

const message = (key: string, sent_at = 1): UnsentMessage => ({ key, room_id: 'r1', room_name: 'general', body: `secret ${key}`, files: [], sent_at });
const open = async (user: string): Promise<[CryptoStore, UnsentMessages]> => {
  const store = await openCryptoStore(user);
  return [store, new UnsentMessages(store, await store.pickleKey(), user)];
};

describe('messages kept until their send is confirmed', () => {
  it('come back whole after a reload, oldest first, and only their reason is readable at rest', async () => {
    const [store, unsent] = await open('u-a');
    const file = { v: 1 as const, attachment_id: 'att_1', key: 'filekey', iv: 'iv', chunk: 65536, size: 3, ct_size: 19, name: 'private-name.txt', mime: 'text/plain' };
    await unsent.save({ ...message('k2', 20), reply_to_id: 'msg_1', files: [file as never] });
    await unsent.save(message('k1', 10));
    await unsent.refuse('k1', 'Refused');
    await unsent.refuse('gone', 'Refused');
    const raw = JSON.stringify((await store.list<{ ct: ArrayBuffer }>('')).map(([k, v]) => [k, v, v.ct instanceof ArrayBuffer ? new TextDecoder().decode(v.ct) : '']));
    store.close();
    for (const word of ['secret', 'general', 'private-name', 'filekey', 'msg_1']) expect(raw).not.toContain(word);

    const [again, reopened] = await open('u-a');
    expect(await reopened.list()).toEqual([{ ...message('k1', 10), error: 'Refused' }, { ...message('k2', 20), reply_to_id: 'msg_1', files: [file] }]);
    await reopened.save(message('k1', 30)); // Retry: a new press of Send, no reason any more
    expect(await reopened.get('k1')).toEqual(message('k1', 30));
    await reopened.drop('k1');
    expect(await reopened.get('k1')).toBeUndefined();
    again.close();
  });

  it('remember who they were first encrypted for, and go to no one else', async () => {
    const [store, unsent] = await open('u-a');
    await unsent.save(message('k1'));
    await unsent.meantFor(message('k1'), ['u-a', 'u-b']);
    const kept = (await unsent.get('k1'))!;
    expect(kept).toEqual({ ...message('k1'), members: ['u-a', 'u-b'] });
    expect(JSON.stringify(Object.keys((await store.get<object>('unsent:k1'))!))).toBe('["iv","ct"]'); // sealed too
    await unsent.meantFor(kept, ['u-a', 'u-b']);
    await unsent.meantFor(kept, ['u-a']); // someone left
    await expect(unsent.meantFor(kept, ['u-a', 'u-b', 'u-c'])).rejects.toEqual(new AddedSince('u-c'));
    expect((await unsent.get('k1'))!.members).toEqual(['u-a', 'u-b']);
    await unsent.meantFor(message('gone'), ['u-a']); // dismissed meanwhile: not kept again
    expect(await unsent.get('gone')).toBeUndefined();
    store.close();
    await unsent.meantFor(message('k1'), ['u-a']); // the attempt goes on when it can't be recorded
  });

  it('belong to one account and one send', async () => {
    const [a, unsent] = await open('u-a');
    await unsent.save(message('k1'));
    const record = await a.get('unsent:k1');
    const [b, others] = await open('u-b');
    expect(await others.list()).toEqual([]);
    // Even with the same key, a record copied to another account or send does not open.
    await b.write([['unsent:k1', record]]);
    expect(await new UnsentMessages(b, await a.pickleKey(), 'u-b').list()).toEqual([]);
    await a.write([['unsent:k9', record]]);
    expect((await unsent.list()).map((m) => m.key)).toEqual(['k1']);
    a.close();
    b.close();
  });

  it('are few: one more is refused and none is dropped for it', async () => {
    const [store, unsent] = await open('u-a');
    for (let i = 0; i < MAX_UNSENT; i++) await unsent.save(message(`k${i}`, i));
    await expect(unsent.save(message('extra'))).rejects.toThrow('Too many');
    await unsent.save(message('k0', 99));
    expect(await unsent.list()).toHaveLength(MAX_UNSENT);
    store.close();
  });
});
