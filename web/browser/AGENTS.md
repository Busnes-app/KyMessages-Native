# Browser regressions

## Purpose

Exercise the built embedded frontend through Chromium and Firefox with the real Go server and CSP.

## Ownership

This directory owns test setup, disposable server launch and UI assertions. The parent owns Playwright configuration and CI wiring.

## Local Contracts

- Never reuse a development or production server. Launch the compiled `.browser/server` with a minimal environment and an owned temporary data directory; remove that directory on exit. `server.mjs [port] [captcha]` serves 5391 with captcha `none` for the main projects and 5392 with `pow` for the `captcha-pow` project (`captcha.spec.mjs`, Chromium), which `globalSetup` never touches. Set `KY_BROWSER_PORT` (1024–65532) to reserve a separate four-port range. PoW uses base + 1; the SSO project uses base + 2 with a loopback IdP on base + 3.
- `captcha.spec.mjs` signs in through the real proof-of-work: one challenge fetch while idle, exactly one more after a wrong password, then the bootstrap password reaches "Change your password".
- `sso.spec.mjs` uses the embedded app and a loopback IdP. It covers the login hint, password routing, local fallback and manual SSO with empty or unavailable domain lists under the shipped CSP. The fixture's domain mode is reset after each test that changes it. Signed callbacks and multi-mode coverage are in the Go API suite.
- Find sign-in fields by label (`getByLabel('Username')`, `getByLabel('Password')`), not placeholder. Sign-in lands in chat; `openSettings` waits for the Conversation region, opens the room list when a narrow screen hides the rail, then uses the rail's Settings gear. A reload returns to chat.
- Use loopback only, with `KY_APP_URL` matching the test origin. `server.mjs` sets `KY_PUSH_ENABLED=false`, `PUSH_RELAY_URL` and `APNS_RELAY_URL` empty, so a throwaway server reaches no push relay. Bootstrap credentials are disposable test values, not deployment defaults.
- Test light/dark at 390px and 1280px on Chromium, plus Firefox at light/1280 and dark/390, using real authentication and API state. Do not disable service workers, relax CSP/CSRF, or substitute mocked responses.
- The backup flow pins the repository's synthetic public-key fixture and makes
  local sealed copies through the real API; no private recovery key or shares are
  present. Check the persisted result and layout at both widths/themes.
- Specs that sign in through `/api/auth/login` wait out a 429 (`retry-after`) rather than fail.
- Login allows 10 failed attempts per account and client per 15 minutes (successes do not count); only `dark-390` and `firefox-light-1280` try a wrong password. Do not relax the limiter; budget failures before adding projects.
- The suite also covers the Create channel modal (focus on its name field, fits, closes), Health, the Audit kind filter, Directory & SCIM reached from Audit by keyboard, and the Overview, at every project.
- `chat-pickers.spec.mjs` at every project: the chat modals keep Tab inside, lock the page behind (a test spacer makes it scrollable), close on Escape (also from a picker's box) with focus back on the opener and add no `<style>`; Create channel's teammates, New direct message and Search messages are driven by arrows and Enter from their box. Its teammates come from SCIM with the server's disposable `KY_SCIM_TOKEN` (409 means already there). It signs in once per project and reuses the session saved in `test-results/`: the server allows 20 sign-ins a minute per client, success or not. Its search messages are written through the composer, so the browser's WebAssembly core encrypts them under the production CSP; it checks the server stores only `e2ee_room_v1` envelopes and refuses a member's `plain_v1` with `e2ee_required`, and search finds the decrypted text.
- Settings Branding at every project: reset to defaults first (a failed project must not break the next on the shared server), a 64-character name typed by keyboard (the header wraps it), a PNG upload previewed by digest with `/app-icon.png` served `no-cache`, then both resets.
- `identity.mjs` holds the shared E3 steps: `newIdentity` (set up, or reset an earlier test's, reading the recovery key off the screen) and `ensureEncryption` (verify this browser's device before an encrypted send: an unverified device's sends are refused). Specs that send through the composer call it first.
- `e2ee-device-reset.spec.mjs` exercises real shared devices in Chromium and Firefox: the server retires a device but refuses logout after its CSRF header is stripped. Another tab recovers without reload, including a stalled query aborted by the reset and a missed BroadcastChannel notification. The first browser sets up a fresh E3 identity through the real screens (or resets an earlier test's) and reads the recovery key off the screen; the separate peer verifies itself with it, then encrypts history and reads new messages; retained inbound keys, pins and replay records are checked, and a fresh engine decrypts the old ciphertext. Responses remain real server answers.
- `e2ee-store-signout.spec.mjs`: a started device asks for persistent storage (counted around the browser's own `persist()`); sign-out deletes the encryption store even while another tab holds it, and reports one it cannot delete.
- `unsent.spec.mjs` (Chromium `light-1280` and `firefox-light-1280` only): a message whose request or answer is held up when its page reloads arrives once, also when two tabs start together. Name it as `unsent\.spec`: Playwright filters match the whole path.
- A spec that sends does so in a channel with only its sender, or first gives another member keys: a message nobody else could read is not sent, and `callee` and `third` have no keys until a spec signs them in.
- `ui.spec.mjs` attachments are end-to-end encrypted: uploads go to `?encrypted=1` as `encrypted.bin` (Firefox shows Playwright the multipart body, so the name, type and bytes are checked there; Chromium leaves a Blob-backed body empty), the stored rows and the HTTP download are opaque ciphertext, and the button's real download decrypts to the original file. Exactly three uploads (image, its thumbnail, text file). A caption edit seals only an envelope (the server returns the first one as `original_body`), and after a reload the caption, thumbnail, preview and real download still work.
- `server.mjs` makes three local accounts with `init-admin` before starting (the rows the empty-database bootstrap makes): `admin`, `callee` and `third`; `globalSetup` replaces their bootstrap passwords on the main server only.
- `calls.spec.mjs` (Chromium `light-1280` and `firefox-light-1280` only): two browser processes with fake media, `admin` and `callee`, each with its own E3 identity, join a P2P video call; the call screen says "End-to-end encrypted", each side's remote video decodes, and so does a screen the admin then shares (a canvas stands in for `getDisplayMedia`; its transceiver arrives in a renegotiation offer). An audio-only callee (it answers: peer IDs are time-ordered) sees the admin's camera, painted one solid colour by an init script, at its true colour: ciphertext decoded as noise would not match (VP8's clear header lets a decoder show frames either way). The no-key leg drops every `e2ee_key` frame and holds the callee's real join response until the callee has seen the actual offer. It waits for inbound RTP on both cameras and the shared screen, then checks that none decode. Its resilience test (Chromium `light-1280` only, once per frame path: the worker, and encoded streams forced by hiding `RTCRtpScriptTransform`) takes a three-person call through mute, camera off and on, an ICE restart (`restartIce()` riding the screen share's renegotiation, checked by a new ICE ufrag), screen share on and off, `third` joining and leaving, the caller's page slowed 10x (`Emulation.setCPUThrottlingRate`) for `KY_CALL_BACKGROUND_MS` (default 60 s) while `third` joins and leaves again, the callee reloading mid-call and rejoining, and a hang-up from each side; then the callee's `crypto.subtle.encrypt` is broken (in the frame worker, or on the page) and only the callee's call ends, with exactly one "Encrypted call media stopped: the call encryption failed" banner. Each step resets and logs per page the `window.callProbe` probes: the longest time any remote camera showed no new frame (sampled every 200 ms; over 4.5 s, the key-recovery target, fails the step, except during the slowed interval, where the caller's and callee's numbers are logged but not held to it), frame pipes that broke (worker `{pipe}` posts, or page `pipeTo` rejections), frames that did not open (worker `{failed}` posts) and recovery hellos sent; no step may end a call or show an error. Headless Chromium cannot hide or freeze a page (it stays `visible`, and `Page.setWebLifecycleState` has no effect on a visible page), so a suspended tab is covered by `callE2EE.test.ts`'s simulated sleep, not here.
- Screenshots and failure traces live in ignored `test-results/` and CI artifacts, not production assets.

## Work Guidance

Prefer browser-native behavior and assertions over screenshot-only checks. A passing suite covers these workflows, not every page or a complete accessibility audit.

## Verification

Run `npm run test:browser` from `web/` after rebuilding the embedded frontend and server as documented in the parent.

## Child DOX Index

None.
