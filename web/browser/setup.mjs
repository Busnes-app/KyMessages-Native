import { request, expect } from '@playwright/test';

export default async function setup(config) {
  // server.mjs makes the accounts; each replaces its bootstrap password once.
  for (const [username, initial, updated] of [['admin', 'BrowserInitial123!', 'BrowserUpdated456!'], ['callee', 'CalleeInitial123!', 'CalleeUpdated456!'], ['third', 'ThirdInitial123!', 'ThirdUpdated456!'], ['exporter', 'ExporterInitial123!', 'ExporterUpdated456!'], ['twofactor', 'TwofactorInitial123!', 'TwofactorUpdated456!']]) {
    await replacePassword(config.projects[0].use.baseURL, username, initial, updated);
  }
}

async function replacePassword(baseURL, username, initial, updated) {
  const api = await request.newContext({ baseURL });
  try {
    await api.get('/');
    const login = await api.post('/api/auth/login', { data: { username, password: initial } });
    expect(login.ok()).toBe(true);
    const state = await login.json();
    const cookies = (await api.storageState()).cookies;
    const csrf = cookies.find(cookie => cookie.name === 'ky_csrf')?.value;
    expect(csrf).toBeTruthy();
    expect(state.must_change_password ?? state.user?.must_change_password).toBe(true);
    const changed = await api.post('/api/auth/change-password', {
      headers: { 'X-CSRF-Token': csrf },
      data: { current_password: initial, new_password: updated },
    });
    expect(changed.ok(), JSON.stringify(state)).toBe(true);
    expect(changed.headers()['content-type']).toContain('application/json');
  } finally { await api.dispose(); }
}
