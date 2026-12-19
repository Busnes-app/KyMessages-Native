# Push

## Purpose
Sends Web Push notifications (RFC 8030/8291/8292) for new messages and incoming calls, and native ring wakes (UnifiedPush and FCM), without a third-party SDK.

## Ownership
Owns VAPID key handling (`vapid.go`), payload encryption (`crypto.go`, aes128gcm), endpoint validation and the bounded delivery pool (`sender.go`), and the direct FCM HTTP v1 sender (`fcm.go`). Subscriptions are stored by `internal/store` (`push_subscriptions`); who gets a push is decided in `internal/api/push_handlers.go`.

## Local Contracts
- `LoadOrCreateVAPIDKey` reads `<KY_DATA_DIR>/vapid.key` or creates it once: a synced temp file hard-linked into place, so a crash or a concurrent first start never leaves a partial key. `KY_VAPID_PRIVATE_KEY` overrides the file. The key is in the backup capsule, so restored subscriptions keep working (restore still deletes them; browsers register again).
- `ValidateEndpoint` takes HTTPS on port 443 only and refuses loopback, private, link-local and other non-public addresses, at validation and again at dial time; redirects are never followed.
- `Dispatcher` runs 32 workers over a 4096-job queue (`MaxIdleConns=128`, `MaxIdleConnsPerHost=32`). `Enqueue` never blocks and returns false when full (callers log drops). `Close` stops intake, lets queued jobs deliver for up to `sendTimeout` (10s), then cancels. A 404/410 calls `onGone`, which deletes the subscription.
- `FCMSender` (`fcm.go`, a port of KyPost's `push_fcm.go`; spec `2026-12-11-android-call-ringing-design.md` §4.4, §4.7) is built from `config.Push.FCMServiceAccount`. `Send(ctx, token, wake, ttl, high)` posts exactly `{"message":{"token","data":{"w"},"android":{"ttl":"<s>s","priority":"HIGH"|"NORMAL"}}}`: no `collapse_key`, no `notification`, no other data key (`TestFCMSenderBodyGolden`). The RS256 service-account assertion goes to the file's `token_uri`; the access token is cached until 5 minutes before expiry and re-minted at most once per send, on a 401. A 404 with the structured `UNREGISTERED` detail is `ErrFCMUnregistered` (delete the target); 429/5xx get 3 attempts with `Retry-After` capped at 10s; errors carry only the status and FCM's error enum, and transport errors drop the URL. Its transport ignores proxy env, follows no redirects and keeps Go's PQ TLS defaults (`TestOutboundPQTLS/fcm`). The ring worker (`internal/api/ring_handlers.go`) sends wakes with it.
- `Sender.SendBytes` is `Send` with the plaintext given as is: the ring worker sends a UnifiedPush wake's exact `{"w":...}` through it (same endpoint checks, VAPID, RFC 8291 and dial-time private-range refusal), urgency `high` for a ring and `normal` for an end, TTL the ring's time left (`TestUnifiedPushRevocationDeliversRingEnd`).
- Payloads carry the room, sender and a short preview; encrypted messages are never previewed. Calls use urgency `high` and a 60s TTL.

## Verification
- `go test ./internal/push/ ./internal/api/ -run 'Push|VAPID|Dispatcher|Mention|Logout|PQTLS|FCM|Ring'`

## Child DOX Index
None.
