# Auth

## Purpose
Manages user authentication, password policies, Multi-Factor Authentication (RFC 6238 TOTP), recovery codes, session token lifecycle, and anti-abuse CAPTCHA (Proof-of-Work default).

## Ownership
Owns session issuance and verification, TOTP token generation/validation, recovery code redemption, and client-side PoW verification.

## Local Contracts
- A store that does not answer is never "signed out": `SignedOut(err)` is true only for no valid credential (`store.ErrNotFound`, which includes a revoked session, `store.ErrSessionExpired`, `store.ErrAgentTokenExpired`); `AuthenticateRequest` returns every other lookup error as it is, including a failed read of a revocation or expiry record. A failed installer-ownership lookup never revokes the session, a revocation write that fails is returned as its error (so `ErrSessionRevoked` always means a revocation is on record), and bot tokens fail with the store's error rather than `ErrNotFound` (`TestStoreOutageIsUnavailableNotSignedOut`). `RevokeSession` deletes every session the request carries (bearer token and session cookie) and returns the error when one could not be. It leaves the cookies, as a password change does: they open nothing any more, but `EndReason` still answers a page that closed before it had deleted its data. A web sign-in names the session of the cookie it came with (`Session.Before`); a live one of the same person gives way to it in `CreateSession`, and `OnReplaced` lets its connections reconnect. `EnsureCSRFCookie` gives a cookie session whose CSRF cookie is missing a new one (lasting as long as the session), so a lost cookie never traps its writes or sign-out (`TestLostCSRFCookieDoesNotTrapSignOut`).
- `IssueFreshSession` (local login / OIDC callback) grants a full hosted session lifetime while keeping `CreatedAt` pinned to `authenticatedAt`; `IssueDerivedSession` (device pairing) requires a non-zero `parentHardExpiresAt` in hosted mode (refusing with `store.ErrSessionExpired` otherwise) and caps the child session's hard deadline and cookie lifetime to the earlier of `parentHardExpiresAt` and the configured hosted maximum so pairing can never extend the 24 h ceiling. Both carry the optional verified `SSOSession` binding through the database fence check; IdP issuer/sid and token issuance/generation stay private to the server. `IssueNativeSession` issues a Bearer-only session (no cookies) through the same fence check, and `RevokeSession` / inactive-account rejection write a 100-day `session_revocations` tombstone via `RevokeSessionToken`.
- `EnableHostedCeilings` (multi-tenant mode only; single-tenant stays 7 d fixed with no bot absolute cap) clamps web sessions to 24 h absolute / 8 h sliding idle (cookie `Expires`/`MaxAge` ≤ 24 h plus `EndedCookieTTL`, `session_kind = 'web'`), clamps native `kyn_` sessions to ≤ 14 d idle / 30 d absolute (keeping the 7 d default, `session_kind = 'native'`), upgrades legacy hosted rows on first presentation via `ClampSessionCeiling` (persisting 8 h idle / 24 h hard ceilings from the migration baseline for browser cookies while preserving existing 7-day lifetimes for native `kyn_` tokens), slides idle expiry via `TouchSession` throttled to `min(5m, idleTTL/4)` (always on nil `LastActiveAt`, never past `HardExpiresAt`, never mutating `CreatedAt`), and refuses expired `kybot_` bot tokens at 90 d absolute with `store.ErrAgentTokenExpired`. `AuthenticateRequest` reads the session, its user and the request's installer and org inputs in one primary statement (`store.RequestChecks` from `GetSessionForRequest`, with the org only when `SetOrgCheck` is set; `InstallerUserAllowedWith`), falling back to `GetSessionWithUser` and a statement per check for a store without them; every answer and refusal order is the same either way (`TestSessionRequestAnswersAsItsSeparateChecks`, `TestSignedInRequestReadsItsChecksWithTheSession`). It skips the second local password-change `GetSession` recheck for non-local SSO accounts.

- An export-only session (`SSOSession.ExportOnly`) authenticates only on `ExportRoutes`, matched by the registered pattern (`r.Pattern`), else `ErrExportOnly`; it passes the org check only while the org is open for export (`orgRefusalWith`: once the org serves without it, `store.ErrSessionExpired`), and ends an hour after issuance. No session is derived from it. Look a session token up, store it and revoke it only by `SessionTokenHash`: an export-only token (`ExportTokenPrefix`) has a hash of its own form, so a server version that does not know such sessions finds none (`TestExportOnlySessionIsUnknownToAnOlderVersion`).
- Sessions for `must_change_password` users authenticate only GET `/api/auth/me` and POST `/api/auth/change-password`, `/api/auth/logout` or `/api/auth/data-deleted`; private settings and product actions fail closed. Session issuance is bound to the verified password hash and serialized with replacement.
- Passwords require at least 12 characters (`ValidatePassword`).
- Active sessions are stored with SHA-256 hashed tokens and verified against secure HttpOnly / SameSite cookies or Bearer headers.
- The session and CSRF cookies live `EndedCookieTTL` (30 days) longer than the session. Never take a cookie for a session: only the stored row decides. `EndReason` reads how the session of such a cookie ended, for `/api/auth/me`; every sign-in looks at the cookie it replaces the same way (`Session.PriorEnded`). An `Authorization` header or an app's token as the cookie gets no reason.
- `ReplaceSession` gives the browser a new session for the same sign-in (TOTP enablement: same `SignIn`, credential time and hard deadline); its `save` stores it and ends the old one in one transaction, so a failure leaves the browser signed in as it was.
- `CookieName(base, cfg)` adds the `__Host-` prefix when `CookieSecure` is on and `CookieDomain` is empty (browsers accept it only on a Secure, host-only, `Path=/` cookie); the session manager sets, reads and clears the session and CSRF cookies only under that name (`SessionManager.HasSessionCookie`, `SessionManager.ValidateCSRF`).
- `GenerateTOTPSecret`, `GenerateTOTPURL` and `GenerateRecoveryCodes` back the console's TOTP enrolment (`internal/api` `totp_handlers.go`).
- Session authentication rejects inactive accounts and deletes their presented session. A
  `store.UserPaused` person, and the bots of a paused owner, get `ErrOrgInactive` instead, in either
  mode, and keep their session or token.
- With `SetOrgCheck` (multi mode only), a session or bot token whose user's org is not active
  fails with `ErrOrgInactive`; the session is kept (it works again once the org is active; only a deleted org's sessions are revoked). A lookup error
  refuses with that error, never with `ErrOrgInactive`. The check must answer as `GetTenant`
  does (row found, effective status active, directory ready): a session request uses the
  answer its own statement read in its place (`RequestChecks.OrgServing`, a missing row never
  serving), except for an org ID with surrounding spaces, which goes to the check.
- PoW solutions must carry unexpired server-signed challenge metadata, and `PoWSpender` accepts each challenge once: in memory, or, with `Shared` set (multi mode), in the database every replica reads; a `Shared` error refuses.
- Password verification creates a five-minute opaque MFA transaction; MFA endpoints never accept a user ID and consume the transaction once.
- Single-use recovery codes are invalidated immediately upon redemption.
- `ClientIP` is the one client-address helper: rate limiting, failure audit IP hashing, and network diagnostics all use it. `X-Forwarded-For` is honoured only when the peer is in `KY_TRUSTED_PROXIES`, walking the chain from the right past trusted hops; `X-Real-IP` is ignored. Each entry may be a bare IP or `ip:port` (Azure App Service/Application Gateway append the port); anything else ends the walk and falls back to the peer.
- `IssueFreshSession`, `IssueDerivedSession`, and `IssueNativeSession` persist `""` for `sessions.ip_address` and `sessions.user_agent` (keeping the existing columns empty for zero-downtime rollout).
- `PeerIP` (transport peer, IPv4-mapped normalised) and `TrustedPeer` (peer is in the trusted list) are exported for the admin network check; `ClientIP` uses the same `PeerIP`.

- Managed KyIdentity sessions recheck retained exact issuer/subject/user/role ownership.
  Offboarding revokes cookie/Bearer sessions, MFA challenges and device pairings atomically.

## Verification
- `go test -v ./internal/auth/...`

## Child DOX Index
None.
