import { describe, expect, it } from 'vitest';
import { names, profile } from './brand';
import { DEFAULT_THEME, THEME_OPTIONS } from './theme';

// Each flavour as ky-launch#11 tables it. `npm test` runs this file under both profiles.
const FLAVOURS = {
  ky: { chat: 'KyMessages', account: 'KyIdentity', start: 'system', own: 'Busnes', other: 'Heather' },
  krotri: { chat: 'Krotri Chat', account: 'Krotri Account', start: 'heather-pair', own: 'Heather', other: 'Busnes' },
};

describe(`the ${profile} build`, () => {
  const want = FLAVOURS[profile];
  it('names its products from its own profile', () => {
    expect([names.chat, names.account]).toEqual([want.chat, want.account]);
  });
  it('offers its own brand theme first, starts on it and never offers the other brand', () => {
    expect(DEFAULT_THEME).toBe(want.start);
    expect(THEME_OPTIONS[0].id).toBe(want.start);
    const labels = THEME_OPTIONS.map(t => t.label).join(' ');
    expect(labels).toContain(want.own);
    expect(labels).not.toContain(want.other);
  });
});
