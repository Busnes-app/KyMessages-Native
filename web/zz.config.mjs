import base from './playwright.config.mjs';
export default { ...base, webServer: base.webServer.map((w) => ({ ...w, env: { ...process.env, TMPDIR: `${process.env.HOME}/.k1` } })) };
