# SCIM

## Purpose
Adapts the `elimity-com/scim` RFC 7643/7644 server to the local user and group stores for enterprise provisioning from Okta, Azure AD / Microsoft Entra ID, OneLogin, and KyIdentity.

## Ownership
Owns local persistence adapters and bearer authentication; the library owns `/scim/v2/Users`, `/scim/v2/Groups`, discovery endpoints, schema validation, filter/PATCH parsing, pagination, and SCIM error serialization.

## Local Contracts
- Content-Type for all SCIM endpoints must be `application/scim+json`.
- Requests must be authenticated with the configured bearer token.
- User de-provisioning via `PATCH` with `active: false` updates user status to `inactive`. A replace or patch that changes role or status (up, down, or `active`) writes the profile and ends the user's sessions in one transaction (`UpdateProfileRevokingGrants`, which compares with the locked stored row; somebody who stays active hears `session_expired` and only signs in again); `onUserRevoked` runs after the commit. DELETE is one transaction (`DeleteUser`) and leaves `session_revoked` on record for every session, also one that had only expired. Groups carry no role. A store error answers 503 with `Retry-After: 5` and nothing written: the library allows no 503 on writes, so `scimStoreError(r, err, id)` returns a 500 and sets a flag that `unavailableAs503` (around the routes) put in the request context; only a flagged 500 becomes the 503, any other 500 stays a 500 whatever its body (`TestUnavailableAs503AnswersOnlyMarkedStoreErrors`). It logs the opaque ID, a fixed category and `store.ErrorCode` (SQLSTATE or SQLite code), never the raw error, which can quote a submitted value. Test through the full server: `TestSCIMPrivilegeChangeRetryEndsTheOldSession` (internal/api: PATCH and PUT role up, role down, disable; the old session's admin rights are unchanged after the failure and it gets 401 after the retry).
- `GET /Users?filter=` accepts exactly one `eq` on `userName` or `emails[.value]` (case-insensitive) or `externalId` (exact `sso_subject`) and rejects anything else with `invalidFilter`. Clients link to what a lookup returns, so never widen this to substring or partial matches.
- Replace and Patch write through `UserStore.UpdateProfile`, never the whole row.
- Get, list, Replace, Patch and Delete act only on `sso_provider = 'scim'` rows (`UserFilter.Provider`); any other row answers 404 or is absent from the list. A SCIM write to a KyIdentity row would alter that account behind KyIdentity's back; a read leaks another directory.
- Roles are exactly `admin` or `user`; any other value on create, replace or patch is 400 `invalidValue` and nothing is written. A PATCH `remove` of `roles` leaves `user`, of `active` leaves `inactive`: removing a grant never keeps it.
- Group create, replace and patch write the group and exactly its members in one transaction (`GroupStore.WriteGroup`, member checks inside): a member that is not a SCIM-provisioned user is 400 `invalidValue` (`roles_test.go`), a failed member write is 503 with nothing written, and the retry succeeds (`TestSCIMGroupWriteIsAllOrNothing` in internal/api, first and last member failing).
- SCIM protocol models and parsing must come from `github.com/elimity-com/scim`; do not add parallel local request/response implementations.
- `scim.user.create` audits the opaque `user.ID` in `Resource` (never the username) with an empty `IPAddress`.

## Verification
- `go test -v ./internal/scim/...`

## Child DOX Index
None.
