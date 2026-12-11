# Changelog

## Unreleased

- **Hosted multi-tenant session and bot token ceilings.** In hosted multi-tenant mode only (single-tenant installs keep 7-day fixed sessions and idle-only bot expiry), browser `__Host-ky_session` sessions now expire after 8 hours idle (sliding on authenticated HTTP requests, not WebSocket pings) or 24 hours absolute (cookie `Expires`/`MaxAge` ≤ 24 h), native `kyn_` Bearer sessions stay capped at ≤ 14 days idle / 30 days absolute (keeping the 7-day default), and `kybot_` bot tokens are capped at 90 days absolute with expiry and a Renew action in Bots & Agents. Migration 77 adds `sessions.{hard_expires_at,idle_ttl_secs,last_active_at,session_kind}` and `agents.expires_at` (backfilling existing active bots to `created_at + 90 d`, or `now + 90 d` if already older).
- **Native push registration for call ringing (server, part 1).** `PUT /api/v1/push/native` stores the calling device session's FCM token or UnifiedPush endpoint (with `ring.v1`), and `DELETE` removes it. Tokens and UnifiedPush auth secrets are sealed at rest under `KY_ENCRYPTION_KEY` and never stored without it; a user keeps at most 10 targets; a target goes with its session (sign-out, revocation, expiry, device removal, any 401). Migration 76 adds `native_push_targets` (SQLite and PostgreSQL). Nothing rings yet: rings and senders follow in part 2.
- **Hosted Chat opens with the Krotri Account key, with no recovery key to save (keyring wave 2, row 6).** A hosted sign-in now starts by `POST /api/sso/kyidentity/login` carrying the browser's X-Wing `keyring_pk` (a GET with `keyring_pk` is refused, so the key never reaches an access log), and the callback records a single-use, 60-second binding that the browser claims at `POST /api/auth/sso/keyring-binding`. The key KyIdentity hands over (`#kh=`) replaces the 56-character recovery key as the secret that wraps the master and backup seeds, with distinct HKDF info labels (`messages/keyring-wrap/v1`, `master` and `backup`); the server's wrap fields, lengths and checks are unchanged, so one Emergency Kit restores Chat. The "Set up encryption" banner, the save-your-recovery-key modal and the "I saved my recovery key" checkbox no longer appear for hosted members. Migration 74 adds `sessions.keyring_expected` and `session_keyring_bindings` (SQLite and PostgreSQL). Single-tenant and generic-OIDC sign-in, setup and unlock are unchanged.

- The Krotri (hosted) footer now reads "Krotri, built on Ky Technologies." in place of "Krotri is operated by busnes.app LLC. Built on Ky Technologies." (ky-ui 0.19.1). The Ky build and the legal pages are unchanged.
- **Self-hosted builds are KyMessages again; the hosted build stays Krotri Chat (ky-launch#11).** ky-ui 0.19.0 is vendored and the web app is built twice: Ky (`web/dist`: KyMessages, KyIdentity, Busnes) for every public binary, and Krotri (`web/hosted/dist`: Krotri Chat, Krotri Account, Heather) embedded only by the `kyhosted` binary, which also takes its default workspace name from the Krotri profile. The Busnes "B" logo is replaced by the KyMessages icon from Busnes.app-site. Saved themes and storage keys are unchanged. Krotri web icons are not included yet.
- Pairing a device (`POST /api/devices/pair/verify`) now asks KyIdentity whether the member may still open KyMessages and refuses a removed or disabled member (403), or answers 503 when KyIdentity cannot be reached, so an old session can no longer be renewed indefinitely by pairing (audit F-2-05). Local accounts are unchanged.
- The private hosted build (`-tags kyhosted`) now accepts only the Krotri identity provider, `https://id.krotri.app` and the qualification cell `https://id.staging.krotri.app`, matching KyIdentity. The old Zentri issuers are refused. Public and end-to-end test builds are unchanged.
- `POST /api/v1/keys/claim` hands out at most one key per device per request: naming a device many times no longer drains its one-time keys in one call (audit U8-1).
- Calls between members are end-to-end encrypted through the relay (LiveKit SFU) too, so a member-only call no longer asks "Continue without end-to-end encryption?" when it moves there. Direct and relayed calls use one frame format, LiveKit's FrameCryptor (call keys `kymessages.call_key.v3`), which native clients can share. A browser tab from before this release cannot hear or see one from after it, and is told to update or reload. With a guest in the call, the relay still carries the media without end-to-end encryption, and only after the question. Hosted member-only calls may now move to the relay when they outgrow a direct call.
- Refresh curve25519-dalek to 5.1.0 for RUSTSEC-2026-0620 and prepare application version 0.4.3. The browser crypto core remains WebAssembly; no key, ciphertext or database migration is required.

- Installer-managed sign-in reuses the identity provider's discovery metadata for redirects instead of contacting the provider for every start. The protected credential is still checked on every start and re-read for the code exchange.
- The web app shows as **Krotri Chat** (ky-ui 0.15.0 brand config): the page title, install name ("Chat" under the phone icon), header, sign-in, Overview and the web copy. Single sign-on is named Krotri Account in place of KyIdentity. With no workspace name set, `/api/settings` `app_name` and the branding panel's default are now the brand name, not `KY_APP_NAME`: an install that set `KY_APP_NAME` for its display name should set the workspace name in Settings → Branding. `KY_APP_NAME` stays the backup capsule identity, so pairing and restores are unchanged. The page title and install names are set at build from ky-ui's generated `brand-build.json`. Server error text, env vars, the image, the TOTP issuer and storage keys stay Ky. CI runs ky-ui's `check-brand.mjs` on `web/`.
- The container image is distroless (`gcr.io/distroless/static-debian12`) instead of Alpine:
  no shell, `apk` or `wget`, so `docker exec … sh` no longer works; run
  `/app/kymessages <command>` directly. The image has a `HEALTHCHECK`,
  `/app/kymessages healthcheck`, which asks `/api/settings` where the server listens. Use the same command in
  any Compose or orchestrator health check that called `wget` or `curl` inside the container,
  and change it together with the image, never before: an older image does not know the
  subcommand. The uid (10001), paths, volumes, ports and environment are unchanged, and existing
  data opens as before. arm64 images now cross-compile instead of building under emulation.
- Refresh the vendored browser assets to ky-ui `0.13.0`. The shipped browser bundle is unchanged.
- Introduce the native KyMessages server with direct messages, channels, threaded
  replies, attachments, Web Push, voice and video calls, and guest meetings.
- Add KyIdentity sign-in and directory sync, SCIM provisioning, and an operator
  console for workspace settings, agents, audit logs, and backups.
- Support single-instance SQLite deployments with sealed KyRecovery backup
  capsules and an encrypted attachment mirror. See the [restore guide](docs/RESTORE.md).
- Publish native container images to `ghcr.io/busnes-app/kymessages` after the
  first release. Follow the [setup guide](README.md#container-image-and-docker-compose)
  for local previews and the [product definition](docs/PRODUCT.md) for encryption
  and hosted tenancy release gates.
