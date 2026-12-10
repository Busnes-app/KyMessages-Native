import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { describe, expect, it } from 'vitest';
import { names, profile, workspaceTitle } from './brand';
import { UserBlock, userDisplayName, userRoleLabel } from './components/LicenseFooter';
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
  it('never uses a UUID, raw tenant ID, or default as the workspace title', () => {
    const uuid = '90c158cc-4789-4227-a4cf-3f87eda5c879';
    expect(workspaceTitle(uuid, uuid, '')).toBe(want.chat);
    expect(workspaceTitle(uuid.toUpperCase(), uuid, '')).toBe(want.chat);
    expect(workspaceTitle('tnt_abc123', 'tnt_abc123', '')).toBe(want.chat);
    expect(workspaceTitle('Default', 'default', '')).toBe(want.chat);
    expect(workspaceTitle('', uuid, '')).toBe(want.chat);
    expect(workspaceTitle(uuid, uuid, 'Custom Workspace')).toBe('Custom Workspace');
    expect(workspaceTitle('Acme Studio', uuid, '')).toBe('Acme Studio');
  });
  it('shows Everyday account only on Ky while keeping Administrator on every profile', () => {
    const everyday = renderToStaticMarkup(
      createElement(UserBlock, {
        name: userDisplayName({ username: 'alice', display_name: 'Alice Vance', role: 'user' }),
        role: userRoleLabel('user'),
        actions: null,
      }),
    );
    expect(everyday).toContain('<p class="ky-user-name">Alice Vance</p>');
    if (profile === 'krotri') {
      expect(everyday).not.toContain('Everyday account');
      expect(everyday).not.toContain('ky-user-role');
    } else {
      expect(everyday).toContain('<p class="ky-user-role">Everyday account</p>');
    }

    const admin = renderToStaticMarkup(
      createElement(UserBlock, {
        name: userDisplayName({ username: 'root', display_name: 'Administrator', role: 'admin' }),
        role: userRoleLabel('admin'),
        actions: null,
      }),
    );
    expect(admin).toContain('<p class="ky-user-name">root</p>');
    expect(admin).toContain('<p class="ky-user-role">Administrator</p>');
  });
});
