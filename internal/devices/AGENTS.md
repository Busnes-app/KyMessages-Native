# Devices

## Purpose
Manages 90-second ephemeral QR-code device pairing protocols and push notification client registration.

## Ownership
Owns ephemeral PIN code generation, QR payload creation, device verification, and push token linking.

## Local Contracts
- KyIdentity pairings retain the initiating session's IdP issuer/sid, token iat and shared revocation
  generation; the paired session inherits all three. A logout fence refuses stale issuance.

- Verification rejects inactive or password-restricted accounts and returns the pre-consumption user snapshot; session issuance checks that snapshot against concurrent password replacement.
- Pairings are carried only by a 24-byte QR secret with a strict 90-second TTL (`InitPairing`). The secret redeems a session, so callers send it only in request bodies, never in URLs. Never add a short typed code: the anonymous verify route issues a full session, so anything guessable inside the window is an account takeover. Unknown, expired and consumed secrets return the same `ErrPairingNotFound`.
- A pairing records the initiating session's credential time (`authenticated_at`); the paired session inherits it and is never fresher than its parent.
- `InitPairing` / `InitPairingWithCeiling` takes the initiating user's snapshot and parent hard expiry ceiling; creation is refused once the snapshot is revoked, and paired sessions inherit the parent's hard deadline.
- Pairing requires an authenticated initiating account; successful verification atomically consumes the pending pairing and cannot be replayed.

## Verification
- `go test -v ./internal/devices/...`

## Child DOX Index
None.
