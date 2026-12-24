import { describe, expect, it, vi } from 'vitest';
import { KeyFanout, type KeySink } from './callE2EE';
import { KeyProviderEvent } from 'livekit-client';
import { SfuKeys } from './sfuE2EE';

const raw = (n: number) => new Uint8Array(32).fill(n);

// What LiveKit's worker is told, newest last: identity, index, and whether it is the burnt key.
async function provider() {
  const keys = await SfuKeys.create('p_self');
  const junk = (keys as unknown as { junk: CryptoKey }).junk;
  const set: Array<[string | undefined, number | undefined, boolean]> = [];
  keys.on(KeyProviderEvent.SetKey, (info: { key: CryptoKey; participantIdentity?: string; keyIndex?: number }) => set.push([info.participantIdentity, info.keyIndex, info.key === junk]));
  return { keys, set };
}

describe('SFU keys (LiveKit key provider)', () => {
  it('sets each key under its participant at generation mod 16, and replays nothing LiveKit stored', async () => {
    const { keys, set } = await provider();
    await keys.setSendKey(17, raw(1));
    await keys.setPeerKey('p_bob', 3, raw(2));
    expect(set).toEqual([['p_self', 1, false], ['p_bob', 3, false]]);
    expect(keys.getKeys()).toEqual([]);
    expect(keys.getOptions()).toMatchObject({ sharedKey: false, ratchetSalt: 'LKFrameEncryptionKey', ratchetWindowSize: 0, failureTolerance: -1, keyringSize: 16, keySize: 256 });
  });

  it('suspends sending at once with a key nobody holds, at the index in use', async () => {
    const { keys, set } = await provider();
    await keys.setSendKey(5, raw(1));
    keys.suspendSend();
    expect(set.at(-1)).toEqual(['p_self', 5, true]);
  });

  it('drops a peer by burning every slot, and never installs a key still importing across the cut', async () => {
    const { keys, set } = await provider();
    const pending = keys.setPeerKey('p_bob', 2, raw(2));
    keys.dropPeer('p_bob');
    await pending;
    const bob = set.filter(([id]) => id === 'p_bob');
    expect(bob).toHaveLength(16);
    expect(bob.every(([, , junk]) => junk)).toBe(true);
    expect(new Set(bob.map(([, i]) => i)).size).toBe(16);
    // A send key importing across a suspend is not installed either.
    const send = keys.setSendKey(6, raw(3));
    keys.suspendSend();
    await send;
    expect(set.filter(([id, , junk]) => id === 'p_self' && !junk)).toEqual([]);
  });

  it('asks the video senders of the moment for a key frame', async () => {
    const { keys } = await provider();
    expect(() => keys.askSenders()).not.toThrow(); // nothing published yet
    const asked: string[] = [];
    const sender = (name: string) => ({
      getParameters: () => ({ encodings: [{}, {}] }),
      setParameters: async (_: unknown, o: { encodingOptions: { keyFrame: boolean }[] }) => { asked.push(`${name} ${o.encodingOptions.map((e) => e.keyFrame).join()}`); },
    }) as unknown as RTCRtpSender;
    keys.videoSenders = () => [sender('camera'), sender('screen')];
    keys.askSenders();
    expect(asked).toEqual(['camera true,true', 'screen true,true']);
  });
});

describe('KeyFanout', () => {
  const sink = (): KeySink & { log: string[] } => {
    const log: string[] = [];
    return {
      log,
      setSendKey: vi.fn(async (i: number) => { log.push(`send ${i}`); }),
      suspendSend: vi.fn(() => { log.push('suspend'); }),
      setPeerKey: vi.fn(async (p: string, i: number) => { log.push(`peer ${p} ${i}`); }),
      dropPeer: vi.fn((p: string) => { log.push(`drop ${p}`); }),
    };
  };

  it('gives a sink attached later only the keys in force: our send key and each peer\'s newest', async () => {
    const first = sink();
    const fan = new KeyFanout(first);
    await fan.setSendKey(1, raw(1));
    await fan.setPeerKey('p_bob', 1, raw(2));
    await fan.setPeerKey('p_bob', 2, raw(3));
    await fan.setPeerKey('p_carol', 1, raw(4));
    fan.dropPeer('p_carol');
    fan.suspendSend();
    const late = sink();
    await fan.attach(late);
    expect(late.log).toEqual(['peer p_bob 2']);
    await fan.setSendKey(2, raw(5));
    expect(late.log.at(-1)).toBe('send 2');
    expect(first.log.at(-1)).toBe('send 2');
    fan.detach(late);
    fan.dropPeer('p_bob');
    expect(late.log.at(-1)).toBe('send 2');
  });
});

describe('rotation v2 on the SFU (§1.1, §5.2 test 4)', () => {
  it('every send key of ours lands in slot 1, and a cut writes the junk key there', async () => {
    const { keys, set } = await provider();
    for (const g of [1, 17, 33, 1 + 16 * 1000]) await keys.setSendKey(g, raw(g & 0xff));
    keys.suspendSend();
    const self = set.filter(([id]) => id === 'p_self');
    expect(self.map(([, i]) => i)).toEqual([1, 1, 1, 1, 1]);
    expect(self.at(-1)![2]).toBe(true);
  });

  it('a reconnect between the cut and the switch gives the new sink no send key', async () => {
    const first = await provider();
    const fan = new KeyFanout(first.keys);
    await fan.setSendKey(17, raw(1));
    fan.suspendSend();
    const fresh = await provider();
    await fan.attach(fresh.keys);
    expect(fresh.set.filter(([id]) => id === 'p_self')).toEqual([]);
    await fan.setSendKey(33, raw(2));
    expect(fresh.set.filter(([id]) => id === 'p_self')).toEqual([['p_self', 1, false]]);
  });

  it('a reconnect during the switch\'s import gets the new key once and never the old one', async () => {
    const first = await provider();
    const fan = new KeyFanout(first.keys);
    await fan.setSendKey(17, raw(1));
    fan.suspendSend();
    const fresh = await provider();
    const switching = fan.setSendKey(33, raw(2));
    const attaching = fan.attach(fresh.keys);
    await Promise.all([switching, attaching]);
    const sent = fresh.set.filter(([id]) => id === 'p_self');
    expect(sent).toEqual([['p_self', 1, false]]);
  });
});
