# Calls and direct messages across orgs (KyMessages-Native)

Status: **design for council and owner review; nothing here is built.** No build starts until
the council has reviewed it and the owner has answered §11.

Owner, 10 Dec 2026: "a test call should work across orgs". Binding owner rules: every room and
call is end-to-end encrypted with vodozemac Olm/Megolm and a user recovery key (now the
keyring key) (22 Nov); orgs live under one sign-in, each account in one org, and hosted data is
org-scoped (tenancy §1). Baseline: `origin/main` at `d3d7e56`. Every `file:line` below was read
there.

## 1. Where and why a cross-org call is refused today

A call has no callee: it is always a call **in a room** (`POST /api/v1/rooms/{id}/calls/join`).
Two people in different orgs can never share a room, so they can never call. Today they cannot
**message** each other either. This is deliberate: the tenancy threat model lists "Org A lists,
resolves, invites or messages org B's users" as a threat (`2026-11-23-tenancy-design.md:519`,
matrix §6), and `TestMultiTenantCrossOrgUserPaths` (`internal/api/tenancy_test.go:712`) pins it.

| Step | Refusal | Where |
|---|---|---|
| Find the person | The people list is the caller's org only | `internal/api/chat_handlers.go:199-200` (`filter.OrgID = tenantID`) |
| Open a DM | Another org's user is `404 Target user not found`, like an unknown ID | `chat_handlers.go:286` calls `activeChatUser`, which refuses `u.OrgID != tenantID` at `:75` |
| Add to a channel | Same 404 / `Unknown member user_id` | `chat_handlers.go:331`, `:523` |
| Any room route, calls included | Membership is read under the caller's org; anything else is `404 Room not found` | `requireRoomMember`, `chat_handlers.go:88-100`; calls at `call_handlers.go:26`, `:65` |
| Keys for E2EE | Devices and master keys are listed under the caller's org; another org's device reads as none; to-device mail to it is `404 Unknown recipient device` | `internal/api/e2ee_handlers.go:226-229`, `:305`, `:371`; `mayMail`/`SharesRoom` join both members on one `tenant_id` (`e2ee_handlers.go:412-416`, `internal/store/chat.go:404-413`) |
| Client | "A verified device refuses a query naming another org than its own identity's" | `2026-11-22-e2ee-design.md:165-166` |

On staging every `lt20c` fixture is a one-person org, so the round 3 two-party call could not be
made: the DM to the other fixture is the 404 above. A guest link would connect them, but a call
with a guest is not E2EE across the relay (AGENTS.md "Calls"), so it does not count.

**Scope consequence (said plainly, not widened silently):** a cross-org call needs a cross-org
room, because the call keys travel over Olm between the two people's devices and a room is what
admits them to the SFU. It does **not** need persistent text or files. Two options (Q2):

- **A. Call-only room (recommended for launch).** An encrypted two-member room of a new kind
  `call`, with empty, immutable `name` and `topic` (both members hold `RoomRoleMember` as on a
  DM, never moderator). Room-scoped operations on a `call` room use an **explicit allowlist** and
  fail closed with `403 call_only_room` for everything else:
  - **Allowed:** `GET /api/v1/rooms/{id}` (read-only summary/members), `PUT /api/v1/rooms/{id}/notifications`
    (caller's own per-member mute/ring preference; never broadcasts to the peer), member call
    routes (`GET .../calls/state`, `POST .../calls/{join,leave,escalate}`, `GET .../calls/ws`,
    gated by `LiveCrossOrgContact`), the E2EE key/to-device routes (§5, gated by
    `LiveCrossOrgContact`), and the transactional Leave/Block contact workflows (§3.4).
  - **Refused (`403 call_only_room`, and refused in the store layer too):** room-metadata writes
    (`PATCH /api/v1/rooms/{id}`, `chat_handlers.go:416`, and direct store `UpdateRoom` — never
    storing name/topic or broadcasting `room.updated`), all message, edit, delete, reaction,
    read-receipt and attachment routes (`/messages`, `/messages/{mid}`, `/reactions/{emoji}`,
    `/read`, `/attachments`), all guest/lobby/meeting-link routes (`/lobby`, `/meeting/guest-link`,
    `/calls/guest/...`), and all generic room-membership routes (add member, remove member, role
    changes — `chat_handlers.go:500`, `:581`; the store also enforces the two-member pair-key
    invariant so membership changes **only** through transactional Accept and Leave, §3.4).
  Nothing is stored but the room, two member rows and call rows. It is what "a test call should
  work across orgs" needs.
- **B. Cross-org DMs with text and files (later).** The same room kind as a normal DM (still
  refusing `PATCH /api/v1/rooms/{id}` metadata writes, guest/lobby routes and generic membership
  changes). It adds cross-org message and attachment storage, S3 prefixes and quota (§6), and is
  a separate decision.

Everything below holds for both; the rows marked **B** apply only if B is chosen. Cross-org
channels and group calls are out either way (§9).

## 2. Summary

1. A member asks for contact with someone in another org **by exact email** (§3). Nothing
   browses another org. The answer never says whether the address exists.
2. The other person accepts, declines or blocks. Only an accepted request creates the cross-org room.
3. Accept creates an E2EE two-member room from two orgs: call-only at launch (A), a full DM
   only if the owner picks B (§1). Calls in it are ordinary E2EE calls: P2P, or the SFU, keyed
   per room.
4. Each org's account holder can turn external contact off (§4). Chat stays plan-blind:
   KyIdentity sends one boolean in the directory snapshot.
5. **Rows follow the person; the room follows its owner** (§6). An org's purge removes exactly
   its people's rows and objects.
6. Both orgs must have **the same `home_region`** (§7). Anything else gets the same neutral
   answer as an unknown address.

## 3. Discovery and consent

### 3.1 Asking

`POST /api/v1/contacts/requests {"email"}` (member sessions only; bots, admins, guests and
export-only sessions refused as today).

- **Request-body and canonical email validation run first, before counters, lookup or receipt
  creation.** The handler caps the JSON body at **1 KiB** (`http.MaxBytesReader`, `413` on
  oversize body) with strict decoding (`DisallowUnknownFields`), trims and lowercases `email`,
  and validates canonical syntax and length: exact bare address (`mail.ParseAddress` with
  `addr.Address == trimmed`, no display-name wrapper, whitespace or control characters), single
  `@`, local part `<= 64` bytes, valid domain, and total length `<= 254` bytes (matching
  `users.email VARCHAR(255)`). Malformed or over-limit inputs are rejected immediately with
  `400 invalid_email` — inserting **zero** receipt rows and spending **zero** daily counters
  (purely syntactic, so it reveals nothing about any target).
- **Source-side caps run next, before any email lookup.** The server checks the requester's daily
  limit (20/day) and pending receipt cap (100 rows in `contact_request_receipts`), and the source
  org's daily limit (200/day) and pending receipt cap (1,000 rows in `contact_request_receipts`,
  with resends to an address already in the requester's pending receipts deduplicated on
  `(from_user, email_hmac)`). Because these count every accepted request identically (match or
  miss) and run before reading any target, exceeding any of them returns `429` without looking up
  the address or inserting any row — strictly bounding storage while revealing nothing about any
  target.
- The server then lowercases the address and runs `FindExternalContactByEmail` against its own
  `users` table. **`GetUserByEmail` is not usable as is**: it runs `LOWER(email) = LOWER(?)`
  (`internal/store/sqlstore.go:296-305`), and the only index is a plain one on `email`
  (`migrations/migrations.go:46`), so the lookup is a scan and nothing makes an address unique.
  The build adds a migration with an expression index on `LOWER(email)` (SQLite and PostgreSQL
  both support it) and writes `FindExternalContactByEmail` to use that exact expression in two
  ordered steps:
  1. **Duplicate detection first, before any eligibility filter:** query `LIMIT 2` across **all
     active `user`-role accounts installation-wide** matching `LOWER(email) = LOWER(?)` (without
     filtering by `home_region`, org status, directory readiness or `external_contact`). If zero
     or **two or more** active accounts match installation-wide, treat it as no match (neutral
     answer, no delivery). Thus a duplicated email can never resolve to the wrong account even
     when only one of the two accounts is eligible. A unique index is not assumed, because
     existing rows may already hold duplicates; the build PR reports whether production data
     allows one.
  2. **Eligibility check on the sole match:** only when step 1 returns exactly one active account
     does the server check same-org (normal DM path) vs another active, directory-ready org with
     the requester's `home_region` and `external_contact = true`.
- Once past the source-side caps, the answer is always `202 {"status":"sent"}`: for a match, no
  match, a duplicate address, an org with external contact off, another home region, a blocked
  pair, a cooldown, an already-pending request, or a hit per-recipient limit (`10/day`, `50`
  pending, §3.3). Every one spends the requester and
  source-org daily counters and records (or deduplicates) **one target-free receipt** in
  `contact_request_receipts` (`from_org`, `from_user`, `email_hmac`, `email_sealed`, `expires_at` —
  with **no `to_user`, `to_org` or `delivered` column**). Only when the lookup yields a unique
  eligible recipient and every target-side cap, block and cooldown check passes does the server
  also insert one row into `contact_request_deliveries` (deduplicated per `(from_user, to_user)`).
  When any check fails or any target-side cap is reached, **no** `contact_request_deliveries` row
  is inserted. The requester's outgoing list ("Sent", one line per address) reads solely from
  `contact_request_receipts`; because receipts carry no target link, dropping a target delivery on
  Decline, Block, policy-off, recipient erasure or recipient org purge leaves the requester's
  "Sent" list and pending receipt count unchanged until the 30-day receipt expiry (or requester
  cancel / Accept). The UI says:
  "If this person uses Chat in your home region and accepts requests from other organisations,
  they'll see your request." What is guaranteed is the answer, not the time: status, body,
  headers, the limit spent, the pending cap and the outgoing list are the same across every
  post-cap outcome (§12 test 2, 2d). After the source-side cap check, the request path does the
  same work for every outcome (one indexed lookup, the same fixed set of counter reads against
  dummy keys on a miss, one receipt upsert, and at most one delivery insert on a delivered match;
  no external call), so the residual timing gap is small; it is not claimed to be zero.
- There is no prefix search, no `q`, no listing, and no cross-org name or avatar before
  acceptance. KyIdentity's `/api/suite/people` stays org-scoped and is not used.

### 3.2 What the other person sees

A request shows the requester's display name, email and org display name (the org name is
what tells a member this is someone **outside** their org). There is no message field. The
display name and org name are still requester-controlled strings, so the request card shows
them as plain text only (never markup, never turned into a link), cut to 64 characters, with
control and bidirectional-override characters removed, and always beside the requester's email
and an **Outside your organisation** label. A name can still carry unwanted words or a
URL-looking string: that residual spam is what the limits below, Block and the report are for. Actions: Accept, Decline, Block. Decline and Block
tell the requester nothing; their request just stays "sent".

### 3.3 Limits and abuse

Stored in PostgreSQL like every multi-mode limit (tenancy M4):

| Limit | Value |
|---|---|
| New requests per requester | 20 a day, 100 pending receipts at once in `contact_request_receipts` (deduplicated per `(from_user, email_hmac)`). Checked before target lookup; past either, returns `429` and inserts no row. Counts matched and unmatched requests identically, so it leaks nothing about any target |
| New requests per source org | 200 a day and 1,000 pending receipts at once in `contact_request_receipts` across all its members (checked before target lookup; past either, returns `429` and inserts no row). Counts matched and unmatched requests identically. **No match-dependent shared target-org delivery quota exists**: target-side limits apply strictly per individual recipient so a hidden match to one member of an org can never alter delivery outcomes observable by a collaborating recipient in that same org |
| New requests per recipient | 10 delivered a day and 50 pending rows in `contact_request_deliveries`, over all requesters. Past either, **no** `contact_request_deliveries` row is inserted; the requester still gets the neutral `202`, spends their daily limit, and stores only their own capped receipt in `contact_request_receipts`. Coordinated accounts cannot grow the recipient's table past 50 rows or push real requests out of the recipient's view |
| Stored rows | Storage is hard-bounded in both row count and per-row bytes by construction: the request body is capped at 1 KiB and `email` at 254 canonical bytes before counters or storage (`email_sealed` constrained at the DB layer to `VARCHAR(512)` with `CHECK (length(email_sealed) <= 512)` on SQLite and PostgreSQL); `contact_request_receipts` holds at most 100 rows per requester and 1,000 per source org (`429` before insert once full; resends deduplicate); `contact_request_deliveries` holds at most 50 rows per recipient, 100 per requester and 1,000 per source org (over-limit target requests insert zero delivery rows); `contact_cooldowns` is bounded by delivered declines; daily counters prune after 24 h. The daily sweep deletes expired rows in batches |
| Pending requests per recipient (list) | Shows only unexpired (`expires_at > <db now>`) `contact_request_deliveries` rows for the recipient (hard-capped at 50) |
| Same pair after a decline | No new delivery for 30 days (`contact_cooldowns`); requester still sees neutral `202` and their receipt |
| Block | Permanent in `contact_blocks` (exempt from 30-day expiry) until the blocker unblocks (or either user is erased / either org is purged). Deletes any `contact_request_deliveries` row between the pair (leaving any requester receipt untouched), ends any active call via SFU room and epoch retirement (§6, §8), leaves membership rows (under B the DM turns read-only and each side keeps existing history; under A calls are refused), and fails `LiveCrossOrgContact` (§5) |
| Pending request lifetime | 30 days for pending/transient rows only (`contact_request_receipts`, `contact_request_deliveries`, `contact_cooldowns`), then deleted in batches by the daily sweep. **Durable consent in `cross_org_contacts` (`accepted` and `left`) and blocks in `contact_blocks` live in separate tables and are never expired by the 30-day sweep** |
| Report | Block sends `contact.reported` to the staff audit log (requester's user and org IDs, no content) |

The source-side limits (requester and source-org daily/pending caps) run before target lookup and
return `429` identically for matches and misses without adding rows. Every live read, cap count,
cooldown check and Accept on `contact_request_receipts`, `contact_request_deliveries` and
`contact_cooldowns` filters `expires_at > <db now>` on the database clock, so expiry enforcement
never waits for the daily sweep. **Serialization across caps and lifecycle revocations (no TOCTOU races or deadlocks):** cap
checks, conditional daily-counter increments, revocation re-checks and receipt/delivery insertion
run in one database transaction. On SQLite the transaction acquires the writer lock before
reading counts (`BEGIN IMMEDIATE`, matching `internal/store/AGENTS.md` quota locks). On
PostgreSQL every contact workflow acquires schema-scoped transaction-scoped advisory locks
(`pg_advisory_xact_lock`, matching `internal/store/chat.go:1326`) in a strict ascending 5-tier
order (and ascending ID order within any tier taking two locks):
(1) `contact_src_org:<org>`, (2) `contact_src_user:<user>`, (3) `contact_dst_org:<org>`,
(4) `contact_dst_user:<user>`, and (5) `contact_dst_pair:<min(u1,u2)>:<max(u1,u2)>`.

- **Request creation** acquires Tier 1 (`from_org`) and Tier 2 (`from_user`), verifies under
  those locks that `from_org` is still active, directory-ready and `external_contact = true` and
  `from_user` is still an active `user`-role account (so concurrent `from_user` erasure or
  `from_org` purge/policy-off cannot leave an orphan receipt), checks the source-side caps and
  upserts the receipt; when `FindExternalContactByEmail` returns a sole active match
  `(to_org, to_user)`, it acquires Tier 3 (`to_org`), Tier 4 (`to_user`) and Tier 5
  (`min/max(from_user, to_user)`), then **re-reads and re-checks**
  under those locks immediately before inserting into `contact_request_deliveries` that `to_org`
  and `from_org` are still active, directory-ready, same `home_region` and `external_contact =
  true`, that `to_user` is still an active `user`-role account, that no `contact_blocks` row or
  unexpired `contact_cooldowns` row exists, and that the per-recipient caps (`10/day`, `50`
  pending) still have capacity.
  If any re-check fails, zero delivery row is inserted while the requester's target-free receipt
  and neutral `202` still commit.
- **Revocation and lifecycle workflows** share the exact same canonical locks in their revoking
  transaction (strictly ascending tier order, never inverting against `attachment-quota` or
  `erased-subject` which request creation does not acquire): **Block**, **Decline** and **Leave**
  acquire Tier 5 (`contact_dst_pair`); **user erasure** (`DeactivateForErasure`/`EraseUser`) and
  **offboarding** (`DeleteDirectoryUser`) acquire Tier 2 (`user`) then Tier 4 (`user`);
  **policy-off, suspension and org purge** (`ApplyTenantDirectory`/`PurgeTenantRows`) acquire
  Tier 1 (`org`) then Tier 3 (`org`). **Accept** acquires Tier 3 (both orgs sorted), Tier 4 (both
  users sorted) and Tier 5 (`contact_dst_pair`), re-checking `expires_at > <db now>`, org/user
  eligibility and `contact_blocks` under those locks before creating `cross_org_contacts` and the
  room.

Because every workflow takes locks strictly in ascending `(tier, key)` order, no cycle is
possible, concurrent requests serialize on every 50/100/1,000-row and daily cap, and a concurrent
Block, policy-off, erasure or org purge can never leave behind a newly inserted delivery or
target-linked contact row. After source-side caps pass, the
per-recipient counters are read on every request, whatever the outcome
(for a miss, against the same keys with a dummy recipient), so the requester's `202` response,
daily spend and outgoing list are identical whether a target limit was hit or not (§12 test 2,
2a). Staff can see the counts per org in the audit log; nothing in the request is content.

### 3.4 Accepting

Accept runs in one transaction under the canonical pair/user/org locks (§3.3): it locks and
consumes the `contact_request_deliveries` row **only when `expires_at > <db now>`** (database
clock, never replica wall clock) **and** the delivery matches the pair's current consent state
(either no `cross_org_contacts` row exists yet, or `delivery.consent_epoch =
cross_org_contacts.consent_epoch` and `delivery.created_at > COALESCE(cross_org_contacts.left_at,
0)`) — if expired or pre-leave, Accept rejects the request (`404` / `410`) and deletes the stale
delivery without creating any contact, room or membership (and without touching other orgs'
receipts). When valid, the same transaction deletes `contact_request_deliveries` in **both
directions** between the pair (invalidating any reciprocal pre-accept delivery) and deletes their
matching `contact_request_receipts` row(s) (by `receipt_id`), upserts durable consent in
`cross_org_contacts` for the canonical pair `(min(a, b), max(a, b))` with `status = 'accepted'`,
and creates (or reuses) the room. Its pair key is global for a cross-org pair (`x:<lower id>:<higher id>`, unique install-wide), so a second accept can't make a second room. (DM below means
this room, whichever option §1 picks.) Generic room-membership routes (add member, remove member,
role changes — `chat_handlers.go:500`, `:581`) treat `call` rooms (and cross-org `dm` rooms under
B) as immutable and reject them; the store also enforces the two-member pair-key invariant so
membership of a cross-org room changes **only** via Accept and Leave (never via generic
`AddRoomMember` or `RemoveRoomMember`, which would bypass `left` or admit a third member). A
requester may also cancel a pending entry from their Sent list: deleting the
`contact_request_receipts` row deletes any matching `contact_request_deliveries` row by
`receipt_id` in the same transaction and answers `204` whether a delivery existed or not. Either
side can **Leave** the DM. In one transaction under the Tier 5 `contact_dst_pair` lock, Leave
removes the leaver's membership, sets `cross_org_contacts.status` to `'left'` (durable, never
expired by the 30-day request sweep), increments `cross_org_contacts.consent_epoch` and stamps
`left_at = <db now>`, deletes **all `contact_request_deliveries` in both directions** between the
pair (leaving any `contact_request_receipts` untouched), and retires any active call seat and SFU
room/epoch (§6, §8). If the leaver owned the room, ownership passes to the remaining member, and
the room re-homes to that member's org with its call rows, exactly as for an erasure (§6).
Talking again needs a **fresh post-leave request** (created after Leave, carrying the incremented
`consent_epoch`). Its accept sets `cross_org_contacts.status` back to `'accepted'` and **reuses**
the pair-key DM, re-adding the leaver as a new member: under B, like any newcomer, they get only
room keys minted after the re-join, and the history they had stays on their own devices only.
When both have left, the DM has no members and is deleted, which frees the pair key.

## 4. Org policy

- KyIdentity owns it: an org setting **External chat and calls**, changed in the customer
  portal by the account holder behind a fresh **step-up** (re-authentication), or by a
  delegated admin only under an explicit, audited delegated permission (Q5), never by an admin
  role implicitly. Every change writes an audit row (actor, old and new value), carried in the
  directory snapshot Chat already admits orgs from (`tenant_directory`, migration 62) as
  `external_contact: bool`. Chat never reads the plan (tenancy M1).
- **Off** means: no requests out (`403 external_contact_off`), requests in get the neutral answer,
  pending `contact_request_deliveries` where `to_org = X` or `from_org = X` are dropped (**other
  orgs' `contact_request_receipts` are left untouched**, so remote requesters' "Sent" lists and
  pending counts stay identical to unmatched addresses), and existing cross-org rooms become
  inactive/read-only for both sides: active calls end with SFU room and epoch retirement (§6, §8),
  new joins are `403 external_contact_off`, and under B history stays with no new messages.
  Turning it on again restores existing `cross_org_contacts` (which were not deleted).
- **Recommended default (Q1):** on for Personal, Couple and Family; off for Business, where
  the holder turns it on. KyIdentity applies the default by plan; Chat sees only the boolean.
  A snapshot without the field reads as off.

## 5. End-to-end encryption across orgs

Nothing gets weaker. The server still holds public keys and ciphertext only.

- **Statements already name the org.** Master, device, backup-key and device-list statements
  sign `(alg, tenant, user, …)` (`2026-11-22-e2ee-design.md:86-99`). A peer's statements are
  verified against **the peer's** org, never the viewer's.
- **A live contact, not shared membership, opens a cross-org path.** For two users in
  different orgs, a new check `LiveCrossOrgContact(a, b)` must hold: their durable
  `cross_org_contacts` row is `accepted` (not `left`), no `contact_blocks` row exists in either
  direction, both are still members of their pair-key DM, `external_contact` is on for both orgs,
  both orgs are active, directory-ready and have the same `home_region`, and both people are active
  members. Because `cross_org_contacts` and `contact_blocks` are separate from the 30-day pending
  request tables, accepted contacts keep working indefinitely past 30 days. `LiveCrossOrgContact`
  gates key query, one-time-key claims, to-device mail, room writes and call joins. Shared
  membership alone is not enough, because a blocked, policy-off or suspended DM keeps its member
  rows (§3.3, §4, §6). Same-org pairs keep today's `SharesRoom` check, so same-org behaviour and
  the single-tenant golden don't change.
- **Key query.** `/api/v1/keys/query` answers per user with that user's `org_id`. It answers
  for another org's user only under a live contact; otherwise that user is absent, as today. The client checks that each external
  user's `org_id` equals the org shown on the accepted request, and the rule at
  `e2ee-design.md:165-166` becomes: "the top-level tenant must be the device's own org; each
  user entry is verified under the org it names, and an external user's org must be the one
  the contact was accepted under." One account is in one org for life (tenancy §1), so a pinned
  user who shows up under another org is a key change: blocked until accepted.
- **Claims and to-device mail.** The `d.TenantID != tenantID` refusals
  (`e2ee_handlers.go:305`, `:371`) become "same org and `mayMail`, or a live contact"; without
  one, the answer is today's (no device; `404 Unknown recipient device`).
- **Trust on first use, made visible.** First sight of an external contact's master key works
  as for a colleague (pin by compare-and-swap, `e2ee-design.md:167-188`). The room header shows
  **External · <org name>** and **Not verified** until the user compares the safety number;
  the existing verified marks sync across the user's devices. The risk is the same as for a
  colleague: a hostile server could substitute keys at first sight, and only the safety number
  closes it. Whether to *require* verification before a call is Q4 (recommended: no, show the
  badge).
- **Keyring (KyIdentity #411, wave 2 row 6; #422 for native).** The keyring subkey only wraps
  a user's **own** master and backup seeds, with org- and user-bound HKDF info. No keyring
  material crosses orgs, and no keyring change is needed.
- **Calls.** Unchanged: each participant mints a per-sender call key and seals it over Olm to
  each device on the peer's final signed list (`kymessages.call_key.v3`, `e2ee-design.md:542-560`),
  in LiveKit's FrameCryptor format, P2P and SFU alike. A cross-org DM has no guests and no bots,
  so it never takes the "continue without E2EE" path.
- **No server-side plaintext.** Push previews of `e2ee_room_v1` stay stripped; the contact
  request is metadata only.

## 6. Data placement

KyMessages has one shared schema with `tenant_id` columns (tenancy §5); no database or schema
per org, and that stays. Rule: **rows follow the person; the room follows its owner.**

| Row | `tenant_id` | Today |
|---|---|---|
| `rooms` | The owner's org (at accept, the requester is the owner) | Room's org |
| `room_members` | **The member's own org** | Room's org |
| `messages` (**B** only; none in a call-only room) | The sender's org | Room's org |
| `attachments`, `retained_attachment_versions`, S3 objects (**B** only) | The uploader's org: key prefix `cells/<home_region>/orgs/<uploader org>/`, charged to the uploader's pool | Room's org |
| `call_sessions`, `call_room_owners` | The room's org | Room's org |
| `call_seats`, `pending_call_evictions` | **Unchanged: the room's org** (`tenant_id`), plus a **new `principal_tenant_id`** (the participant's own org); `pending_call_evictions` also persists `room_id` and `call_id` so call-time fencing is scoped to the affected call/room | Room's org |
| `contact_request_receipts` (new) | **The requester's org** (`from_org`, `from_user`, `email_hmac`, `email_sealed VARCHAR(512) NOT NULL CHECK (length(email_sealed) <= 512)`, `created_at`, `expires_at`; unique on `(from_user, email_hmac)`). Carries **no `to_user`, `to_org` or `delivered` column**; hard-capped at 100/requester and 1,000/source-org with canonical `email <= 254` bytes; 30-day expiry. `email_hmac` uses a derived HMAC key for dedupe; `email_sealed` uses AES-256-GCM under a separate derived key with AAD bound to `(table, column, id, from_org, from_user)` and is opened only for the requester's own "Sent" list | — |
| `contact_request_deliveries` (new) | Target-linked pending inbox rows (`receipt_id` referencing `contact_request_receipts(id) ON DELETE CASCADE`, `from_org`, `from_user`, `to_org`, `to_user`, `consent_epoch`, `created_at`, `expires_at`; unique on `(from_user, to_user)`). Captures the pair's current `consent_epoch` (0 if none) under the Tier 5 pair lock; hard-capped at 50/recipient, 100/requester and 1,000/source-org; 30-day expiry; deleted immediately in both directions on Accept, Leave and Block, and deleted on Decline, cancel, policy-off, erasure or org purge without touching other orgs' receipts | — |
| `contact_cooldowns` (new) | 30-day post-decline pair cooldown (`from_org`, `from_user`, `to_org`, `to_user`, `expires_at`); swept after 30 days and deleted on erasure/purge of either side | — |
| `cross_org_contacts` (new) | Durable consent keyed by canonical pair `(user_a, user_b)` (`org_a`, `org_b`, `status IN ('accepted', 'left')`, `consent_epoch`, `left_at`, `room_id`, `created_at`, `updated_at`). `consent_epoch` increments and `left_at` stamps `<db now>` on every Leave so pre-leave requests can never be accepted after Leave. **Exempt from the 30-day request sweep**; deleted on erasure/purge of either side | — |
| `contact_blocks` (new) | Durable per-direction blocks (`blocker_org`, `blocker_user`, `blocked_org`, `blocked_user`, `created_at`; primary key `(blocker_user, blocked_user)`). **Exempt from the 30-day request sweep**; deleted on unblock or on erasure/purge of either side | — |

**Why seats keep the room's `tenant_id`, and how SFU tokens are revoked.** Every call fence reads
`call_seats.tenant_id` as the room's org: the owner lease join `o.tenant_id = call_seats.tenant_id`,
the org-active check, the cleanup sweep (`call_routing.go:319-323`), the epoch and eviction queue
(`call_recovery.go:43`, `:61`, `:90`; `call_routing.go:274`, `:338`; `chat.go:500`;
`chat_rtc.go:585`; `erase.go:177`) and the rule that a stale owner cannot issue seats
(`internal/store/AGENTS.md`, migration 64). Writing the participant's org there would make the
external member's seat fail the lease join (so they cannot join) or, worse, leave it unmatched by
the sweep and the suspension, erasure and eviction queries, which scope by the room's org, so a
revoked person would keep a usable SFU credential. So `tenant_id` stays the room's org and
`principal_tenant_id` carries the participant's.

LiveKit join tokens (`internal/rtc/livekit.go:74-99`, `DefaultTokenTTL = 15m`) are stateless
HS256 bearer JWTs scoped to `(livekit_room, peer_id)` with `roomJoin: true` and `roomCreate: false`.
Calling `RemoveParticipant` only disconnects a live socket and **does not revoke the JWT**, so a
revoked user could replay the token to rejoin the old SFU room during revocation or migration.
Therefore, rules for `principal_tenant_id` and every principal revocation:

- Seat issue locks the principal by `(principal_tenant_id, user_id)` and requires `users.org_id
  = principal_tenant_id`, member membership under `m.tenant_id = principal_tenant_id`, an
  unexpired `sessions` row (`expires_at > <db now>`), and `LiveCrossOrgContact` when the two orgs
  differ. The owner lease and room admission stay under `tenant_id`. Every LiveKit join JWT's TTL
  (`room_calls.go:326`, `:394`) is clamped to `min(rtc.DefaultTokenTTL, session.ExpiresAt - <db
  now>)` — refusing the join with `401 session_expired` if remaining lifetime is `<= 0` or below
  `minTokenTTL` (`livekit.go:79-81`) — so an SFU credential's `exp` can never outlive its
  application session.
- Every principal revocation — logout, session expiry, suspension of either org, offboarding,
  erasure, block, policy-off, Leave, or owner eviction — matches **either** field (`tenant_id = X`
  **or** `principal_tenant_id = X` for org-wide events; `(principal_tenant_id, user_id)` and
  `session_hash` for per-user/session events). In one transaction (`queueCallSeatsTx`,
  `internal/store/call_routing.go:165-204`, plus the `sessions` delete trigger in
  `migrations/call_routing.go:37-71` updated to copy `principal_tenant_id`, `room_id` and
  `call_id`; every other `pending_call_evictions` writer — `RecoverCallSession`,
  `QueueCallRoomRemoval`, `CloseMeeting`, `PurgeTenantRows` and `InvalidateRestoredGrants` — also
  persists `room_id` and `call_id` from `call_sessions`), it deletes the revoked seat(s), writes
  `pending_call_evictions` with `tenant_id`, `principal_tenant_id`, `room_id`, `call_id` and the
  exact issued `livekit_room`, and advances `call_sessions.epoch` and `livekit_room` to a new
  epoch (`ky_<call_id>_e<epoch+1>`) — or ends the call when no authorized peer remains (as in a
  1:1 cross-org call after block, policy-off, suspension, erasure or Leave).
- **Proactive session-expiry retirement (never relying solely on a later request):** because
  expired sessions are otherwise deleted only when presented, the production reconciliation path
  (the leased `call_cleanup` / `maintenance` ticks, `internal/chat/calls.go:436`) schedules
  `CleanExpiredSessions` (`sqlstore.go:923`, database clock) and `PruneCallSeats`
  (`call_routing.go:313-330`), and `PruneCallSeats` also evicts any human seat whose `sessions`
  row is missing or has `expires_at <= <db now>`, then drains `pending_call_evictions` via
  `DrainCleanup` (`livekit.DeleteRoom`) — retiring expired SFU seats and rooms even with zero
  subsequent application traffic.
- **Per-call / per-room media-epoch fencing (never org-wide call blocking):** `PutCallSeat`
  (`call_routing.go:128-136`) fences SFU credential issuance **only for the affected call/room**
  — checking `pending_call_evictions` where `(call_id <> '' AND call_id = cs.ID) OR (room_id <> ''
  AND room_id = cs.RoomID) OR livekit_room = cs.LiveKitRoom` (independent of `tenant_id`, so the
  fence survives room re-homing) and refusing with `ErrCallCleanupPending` until that call/room's
  retired SFU room drains. Room-scoped call paths (`ownedRoom`, `endOwnedRoom`, `leaveOwned`,
  `stepDownOwned` at `internal/chat/room_calls.go:65,134,160,526,717`) likewise drain
  `pending_call_evictions` **scoped to that `room_id`**, not org-wide. Thus a failed `DeleteRoom`
  on one cross-org room blocks new SFU seats/epochs only in that room and never becomes an
  org-wide denial of service on calls in other rooms of either org. (Any revoked account, session
  or suspended org is independently refused in every room by `PutCallSeat`'s active-org,
  active-user and live-session checks; a pair-revoked user's old JWT is scoped solely to the old
  `livekit_room` and cannot join any other room.)
- **Org-wide and user-wide draining stay lifecycle-completion gates only:** before acknowledging
  the revocation (HTTP/webhook completion, erasure completion audit, or `MarkTenantPurged`),
  `DrainCleanup` (`internal/chat/call_cleanup.go:13-43`) drains its targeted `pending_call_evictions`
  scope (the affected `room_id`/`call_id` for room/pair revocations; `(tenant_id = X OR
  principal_tenant_id = X)` for org-wide revocations and org purge; `(tenant_id = U_org OR principal_tenant_id = U_org)`
  with `user_id` / `user_erasure_actors` for user erasure; bounded global batches for the leased
  `call_cleanup` sweep) by calling **`livekit.DeleteRoom(ctx, oldLiveKitRoom)`** — retiring the
  entire old media room and epoch, **never** relying on `RemoveParticipant`. If `DeleteRoom` fails,
  the revocation returns a retryable error (`503`) and leaves the eviction row durable for
  background retry. `MarkTenantPurged` (`internal/store/tenancy_sync.go:252-258`) still refuses
  with `ErrCallCleanupPending` while any `pending_call_evictions` row names the org on either
  `tenant_id` or `principal_tenant_id`, and user erasure completion (`ClearPendingBlobDeletes`,
  `internal/store/erase.go:393-394`) still waits until every eviction naming that user (on either
  `tenant_id` or `principal_tenant_id`) clears — never gating unrelated calls in other rooms.
- Only **after** `DeleteRoom` succeeds and clears the eviction row: if any surviving authorized
  seat remains (for example, a session replacement or single-session eviction), the owner creates
  the new-epoch room (`CreateRoom`) and remints surviving seats and tokens on the new epoch via
  `migrateOwnedPeers` (`internal/chat/room_calls.go:367-409`). LiveKit must run with
  `room.auto_create: false` (§8) so a replayed `roomJoin`-only JWT cannot recreate the deleted
  old-epoch room.
- The cleanup sweep (`PruneCallSeats`) checks the principal's org active, user active, session
  present and unexpired (`expires_at > <db now>`), membership under `principal_tenant_id` and
  `LiveCrossOrgContact` when the orgs differ, and the room's org and lease under `tenant_id`.
- `pending_call_evictions` keeps `tenant_id`, `principal_tenant_id`, `room_id` and `call_id`, so
  SFU cleanup survives the deletion of either org's rows and scopes call-time fencing to the
  affected call/room while org purge and user erasure still drain by org/user.
- A same-org seat has `principal_tenant_id = tenant_id`, so single-org behaviour and
  `TestSingleTenantGolden` don't change. The migration backfills it from `tenant_id`.

For a same-org room every column holds the same org, so single-org rooms and single-tenant
mode don't change (`TestSingleTenantGolden` must stay byte-identical). The work is the reads:
every room route checks membership by `(member org, room, user)`, which already matches
`GetRoomMember(tenantID, …)` and `ListUserRoomIDs`, then reads the room by its ID. Roughly 40
queries in `internal/store/chat.go`, `chat_rtc.go`, `chat_push.go`, `erase.go` and
`tenancy_sync.go` move from "the caller's org" to "the room the caller is a member of".

Lifecycle:

- **Erasure of one person** (`user.erased`): as today, plus in the same transaction delete their
  own `contact_request_receipts` (`from_user = U`) and every row referencing them on either side
  in `contact_request_deliveries`, `contact_cooldowns`, `cross_org_contacts` and `contact_blocks`.
  **Other users' `contact_request_receipts` are left untouched**: they hold no `to_user` or
  `to_org` link, carry only the requester's own submitted input until its 30-day expiry, and stay
  indistinguishable from unmatched addresses (§12 test 2d). Their messages, attachments and seats
  go; ownership of a shared room passes to the remaining member (`handoverErasureRooms`), and
  the room's `tenant_id` is re-homed to that member's org in the same transaction. Erasure drains
  SFU `DeleteRoom` cleanup before writing the completion audit, and the re-home deletes the room's
  `call_room_owners` lease and moves its `call_sessions` rows to the new org in that transaction,
  so the next join claims a fresh lease under the room's current org. Nothing of the erased
  person's org remains in it, so no object moves.
- **Org deletion and purge**: each account the org ever had in Chat (offboarded ones
  included) is handled as an erasure, so every shared room it owns re-homes first, then the
  org's rows go by `tenant_id` as today, plus `contact_request_receipts WHERE from_org = X` and
  every row where either side is org X in `contact_request_deliveries`, `contact_cooldowns`,
  `cross_org_contacts` and `contact_blocks`. **Other orgs' `contact_request_receipts` are left
  untouched** for the same outgoing-list neutrality rule (§12 test 2d). Purge drains SFU
  `DeleteRoom` cleanup before `MarkTenantPurged`. Under B, its people's messages and objects vanish
  from shared DMs, which re-home to the other org; the other side keeps its own messages.
- **Suspension**: cuts only the suspended org's people (sessions, sockets, their call seats,
  pushes). The other org's member keeps the DM, read-only while the peer is suspended, since no
  one can receive. Q6.
- **Offboarding one member** (removed from the org, not erased): as suspension for that person.

## 7. Cells

An org's cell (`home_region`) is fixed, and one install can serve several cells (`KY_CELLS`).
"Same install" is therefore not "same region": rooms, SFU placement and object prefixes are
per cell, and a call across two cells would need a residency and routing rule this spec does
not invent. **At launch two orgs can contact each other only when their `home_region` is
identical**; any other pair, including two cells of one install, gets the neutral answer of
§3.1, and the UI says "in your home region". `LiveCrossOrgContact` re-checks it on every use.
A later phase could allow two cells of one install by specifying where the room, SFU and metadata
live; it is not proposed here. Cross-install contact needs a server-to-server protocol (what
Matrix federation was, retired in 2026-10) and is out of scope. Staging has one cell
(`eu-central-1`), so the owner's test call is in scope.

## 8. SFU and routing

- A cross-org DM's calls use the same room-addressed routes, `/api/v1/rooms/{id}/calls/…`. The
  edge hashes the room ID to one replica (`docs/Reverse_Proxy_Networking.md:181-223`); woad is
  adding that to the staging render (kyw-kyhosted-n27). Without it a non-owner pod answers
  `503 call_owner_unavailable` for every call, cross-org or not.
- Ownership: one lease per room in `call_room_owners`, under the room's org. Seats carry both
  the room's org (`tenant_id`) and the participant's (`principal_tenant_id`, §6), so a
  suspension or erasure evicts exactly that org's or person's seats.
- LiveKit: the room and the SFU are in the orgs' shared home region (§7). Each call epoch gets
  its own room (`ky_<call id>_e<epoch>`), created explicitly by the server (`CreateRoom`,
  `room_calls.go:294`, `:380`), and each stateless join JWT (`internal/rtc/livekit.go:74-99`, TTL
  clamped to `min(15 min, session.ExpiresAt - <db now>)`) is scoped to that one room and one peer
  identity with `roomJoin: true` and `roomCreate: false`. LiveKit **must** run with
  `room.auto_create: false` so a replayed join JWT cannot recreate a deleted room, and every
  principal revocation — including database-clock-driven session expiry in production
  reconciliation — retires the old media room via `DeleteRoom` and advances the epoch before
  acknowledging or reminting surviving seats (§6). Identities are peer IDs, never an org or email.
- Ringing: the call push goes to the external member's own subscriptions under their org
  (`ListPushRecipients` joins on the member row's org).

## 9. Out of scope at launch

- **Group calls and cross-org channels.** They need room admins across orgs, a policy across N
  orgs and invitation of several people; recommended as a later phase (Q3). A cross-org room is
  1:1, so its calls are too.
- **Cross-org text and files (B)**, unless the owner picks them for launch (Q2).
- Contact between two cells, even of one install (§7).
- Bots and guests in cross-org rooms (refused).
- Contacts across installs (§7).
- A request message, a contact directory, or cross-org presence.
- Android: after the new client core (cordgrass) lands; the server contract is the same.

## 10. Build plan and estimate

| # | PR | Size |
|---|---|---|
| 1 | **KyIdentity-server**: org setting, plan default, portal toggle, `external_contact` in the org snapshot and `/api/suite/orgs` | S, ~1 day |
| 2 | **KyMessages-Native server**: migration (`contact_request_receipts`, `contact_request_deliveries`, `contact_cooldowns`, `cross_org_contacts`, `contact_blocks`, `tenant_directory.external_contact`, global cross-org room key, `call_seats` and `pending_call_evictions` `principal_tenant_id` backfilled from `tenant_id`, plus `pending_call_evictions` `room_id`/`call_id` (backfilled from `call_sessions`) and session-delete trigger update, the `LOWER(email)` expression index, no other column changes to existing rows); contact routes and bounded limits; membership-based room reads; the `call` room kind (A); E2EE query, claim and mail across orgs; SFU `DeleteRoom`/epoch retirement on every principal revocation; lifecycle (erasure re-home, purge, suspension, policy off); push. Tests: the cross-org matrix rewritten so every refusal in §1 still holds **without** an accepted contact and opens **only** with one, each with a revert proof; policy off, block, cooldown, recipient and source-org bounded limits, outgoing-list neutrality, 30-day expiry regression, and neutral-answer timing; the §12 revocation, SFU replay, erasure and purge tests; SQLite and PostgreSQL; golden unchanged | L, ~3-4 days (A); about a day more for B |
| 3 | **KyMessages-Native web**: add contact by email, requests list, External badge and org name, per-user org verification in the crypto client, read-only state; web/dist rebuilt | M, ~2 days |
| — | Staging: two one-person `.test` orgs in `eu-central-1`, request, accept, verify message/attachment routes answer `403 call_only_room` (A) — or send a message if B is chosen — and call in Chrome and Safari; verify LiveKit runs with `room.auto_create: false` | 0.5 day |

About 7 worker-days for A (8 with B), three PRs, before Android. Startup in multi mode stays refused until the
tenancy spec's last gate; this work rides the same gate.

## 11. Owner questions

1. **Default:** external contact on for Personal, Couple and Family, off for Business (holder
   turns it on)? Recommended yes. This holds only with §3.3's recipient and source-org limits,
   the neutral answers and Block in place; without them, recommend off everywhere.
2. **Scope:** launch with **A**, a call-only encrypted two-member room (no cross-org text or
   files), which is all the owner's "a test call should work across orgs" needs? Or also
   **B**, cross-org DMs and files? Recommended A; B is a separate, later decision. Neither is
   assumed mandatory.
3. **Group calls and shared channels:** a later phase, not launch? Recommended later.
4. **Verification:** show "Not verified" on an external contact but allow the call, or require
   a safety-number comparison before the first call? Recommended allow with the badge.
5. **Who sets the policy:** the account holder, behind a fresh step-up, only? Or also delegated
   admins, under an explicit audited delegated permission (never implied by an admin role)?
   Recommended holder with step-up; delegation only as that explicit permission.
6. **Suspension:** a suspended org's member drops out and the other side's room turns
   read-only, rather than the whole room freezing or vanishing? Recommended yes.
7. **Regions:** contact only between orgs with the same home region at launch (an install may
   serve several, which stay apart)? Recommended yes.

## 12. Tests that prove the boundary (for the build PRs)

Each fails with its guard reverted:

1. Without an accepted request, every row of §1 answers as today (404 like unknown), for DMs,
   room routes, key query, claim and to-device mail.
1a. `TestCrossOrgE2EEClosedAfterRevocation`: accept a contact, then in turn block, turn the
   policy off, suspend either org and offboard either person. After each, key claim returns no
   keys, key query leaves the peer out, and to-device mail gets the unknown-device refusal, for
   both directions; each case fails with `LiveCrossOrgContact` reverted to `SharesRoom`. The
   same holds after **Leave** by either side (fails with the `left` status change reverted).
1b. Leave by the owner re-homes the room and its call rows to the remaining member's org, and a
   later org purge of the leaver's org keeps the room and the other member's rows. Reciprocal
   pre-leave requests: A and B send reciprocal requests (A→B and B→A); B accepts A→B (asserting
   the reciprocal delivery B→A is invalidated) and then either side Leaves (also asserting Leave
   deletes any pending deliveries in both directions and advances `consent_epoch`/`left_at`);
   attempting to accept any pre-leave delivery after Leave is refused without restoring
   `accepted` or re-adding the leaver, while a fresh request created after Leave succeeds and
   reuses the DM (under B, the re-joined member gets no room key minted before the re-join; fails
   if bidirectional delivery deletion or the `consent_epoch`/`left_at` check is reverted). When
   both leave, the DM is deleted and a fresh accept makes a new one.
2. Neutrality: within source-side caps, a request's answer is identical (`202`, body, headers,
   daily spend) for a match, a miss, a duplicated address, policy off, another home region, a
   block, a cooldown, and a hit per-recipient limit (`10/day`, `50` pending). One requester sending
   100 matching addresses and
   another sending 100 non-matching ones across 5 days (20/day, advancing the clock each day
   while keeping receipts unexpired) both receive `202` for each in-budget request, hit `429` at
   the 21st request on day 1 (daily cap) and at request 101 on day 6 (100-pending cap) — in both
   cases before target lookup with zero rows inserted — and see identical outgoing "Sent" lists.
   `TestContactRequestOrgPairQuotaDoesNotRevealMatch`: a source org sends requests to a hidden
   candidate address (comparing an eligible member of target org B vs a non-existent or other-org
   address) and then sends control requests from multiple source accounts to a collaborating
   recipient C in org B; C receives the exact same count of control deliveries in both cases
   (bounded only by C's own `10/day` and `50` pending limits and the source org's lookup-independent
   caps), proving no hidden match affects delivery outcomes observable by another recipient (fails
   if any match-dependent shared target-org delivery quota is added).
2a. Bounded storage and aggregate limits: 20 accounts of one org (and 20 accounts across different
   orgs) request one recipient across 6 days (advancing the clock while keeping deliveries
   unexpired): `contact_request_deliveries` for that recipient stays at most 10 new/day overall
   and 50 rows total; over-limit target requests insert zero delivery rows and
   still return neutral `202`. Across a source org, requests past 200/day on one day — and past
   1,000 pending rows in `contact_request_receipts` across 5 days at 200/day (advancing the clock
   with receipts unexpired) — return `429` before target lookup and insert zero rows in either
   table; resends to an already-pending address deduplicate on `(from_user, email_hmac)`. Submitting
   an oversized request body (`> 1 KiB` → `413`) or an over-limit/malformed email (`> 254` bytes,
   `> 64`-byte local part, or non-canonical syntax → `400 invalid_email`) is rejected before
   counters or lookup with zero `contact_request_receipts` rows inserted and zero daily-counter
   increment, and the DB `CHECK (length(email_sealed) <= 512)` constraint rejects oversized sealed
   values on both SQLite and PostgreSQL (fails if the body limit, email length/syntax validation or
   DB constraint is reverted). Total stored rows and byte sizes in `contact_request_receipts`,
   `contact_request_deliveries`, `contact_cooldowns` and daily counters stay strictly within every
   cap (fails with each cap or dedupe guard reverted). `TestConcurrentContactRequestCaps` (`-count=20`, separate PostgreSQL connections)
   fires concurrent requests from distinct accounts against the 50-recipient, 100-requester and
   1,000-source-org caps plus mutual simultaneous requests (A→B and B→A), asserting no cap is ever
   exceeded and no deadlock occurs (fails if the transaction-scoped advisory locks are removed).
   `TestConcurrentContactRequestRevocation` (separate PostgreSQL connections with barriers) races
   request creation and Accept against concurrent Block, policy-off, `user.erased` and org purge,
   asserting zero `contact_request_deliveries` or target-linked contact rows remain for the
   revoked target/org (while the requester's target-free `contact_request_receipts` row stays
   neutral) and no deadlock occurs (fails if any revocation workflow omits its shared canonical
   lock or if request creation/Accept omits the post-lock re-check).
2b. Email lookup: with two active `user`-role accounts sharing an email (differing case) —
   including when **only one** is eligible (the other is in another `home_region`, has
   `external_contact` off, or is in a suspended/unready org) — duplicate detection runs before
   eligibility filtering, so no `contact_request_deliveries` row is inserted, neither is notified
   and only the requester receipt is kept; the query plan uses the `LOWER(email)` index on both
   backends (fails if eligibility filters are applied before the `LIMIT 2` check).
2c. Regions: two orgs of one install with different `home_region` get the neutral answer; a
   live contact is refused if either org's region differs at use time.
2d. **Outgoing-list neutrality across policy-off, erasure and purge**: requester U1 (org A) sends
   pending requests to an eligible user in org B, an eligible user in org C, an eligible user in
   org D, and a non-existent address. Then org B turns `external_contact` off, the user in org C
   is erased (`user.erased`), and org D is deleted and purged. Afterward, org B, the erased user
   in org C and purged org D have zero `contact_request_deliveries` rows (and zero rows naming
   them in any contact table), while U1's outgoing "Sent" list still shows all 4 addresses
   identically and U1's pending receipt count remains 4 (fails if policy-off, erasure or purge
   deletes or alters another org's `contact_request_receipts`).
2e. **30-day expiry regression**: (i) advance the database clock past 30 days **without running
   the daily sweep** and attempt Accept on an expired `contact_request_deliveries` row: Accept is
   refused (`404`/`410`) and creates no `cross_org_contacts` row, room or membership (fails if
   Accept omits the `expires_at > <db now>` check); (ii) then run the daily sweep: expired rows
   in `contact_request_receipts`, `contact_request_deliveries` and `contact_cooldowns` are
   deleted, while an accepted `cross_org_contacts` row (still passing `LiveCrossOrgContact`, key
   query and call join), a `left` row and a `contact_blocks` row all survive intact (fails if the
   sweep deletes durable contacts or blocks, or if `LiveCrossOrgContact` depends on a 30-day
   request row).
3a. **Option A (call-only room, launch)**: after accept, the two can exchange keys, send to-device
   mail and complete an E2EE call; every non-allowlisted room route — including `PATCH /api/v1/rooms/{id}`
   (and direct store `UpdateRoom`), messages, edits, deletes, reactions, read receipts, attachments
   and guest/lobby/meeting-link routes — answers `403 call_only_room`, creates no message or
   attachment row, leaves `name` and `topic` unchanged and emits no `room.updated` event (fails if
   the `call`-room allowlist or store `UpdateRoom` guard is reverted); a third user in either org
   sees nothing. `TestCrossOrgCallRoomRejectsGenericMembership`: generic add-member, remove-member
   and member-role routes (and direct store `AddRoomMember`/`RemoveRoomMember`) are refused on a
   `call` room (and on a cross-org `dm` under B), leaving membership and `cross_org_contacts`
   unchanged (fails if the `call`-kind handler guard or store two-member pair-key invariant is
   reverted).
3b. **Option B only (if chosen)**: after accept, the two can also send encrypted messages and
   attachments in the DM (charged to the sender's/uploader's org); a third user in either org sees
   nothing.
4. Key query lists the external user under their own org; a client given the same keys under
   another org refuses them.
5. Policy off, block, suspension and erasure each end the call (and, under B, the room's message
   writability) for the affected side, and leave the other side's rows.
5a. **Call-seat fences**, on SQLite and PostgreSQL, each failing with its guard reverted, with
   an external member A (org X) in a room owned by org Y: A joins (seat has `tenant_id` Y,
   `principal_tenant_id` X); then, in turn, A's logout, A's session expiry, suspension of X,
   suspension of Y, offboarding or erasure of A, block, policy off, Leave, and eviction by the
   owner. After each, A's seat is gone, `pending_call_evictions` holds the cleanup with
   `tenant_id`, `principal_tenant_id`, `room_id` and `call_id`, `PutCallSeat` refuses new SFU
   credentials with `ErrCallCleanupPending` for that affected call/room until cleanup drains
   (while a new SFU call in a **different room** of either active org succeeds unblocked),
   `MarkTenantPurged` still refuses with `ErrCallCleanupPending` for either org (and user erasure
   stays incomplete) until its pending evictions drain, a new seat for A is refused, and where
   `LiveCrossOrgContact` still holds (A's single-session logout/expiry or owner eviction) the
   other party's seat survives by reminting on the new epoch after `DeleteRoom` (while cases that
   end `LiveCrossOrgContact` — block, policy off, Leave, suspension, offboarding/erasure — end
   the 1:1 cross-org call and keep the unaffected party's room rows).
5b. **SFU room/epoch retirement and JWT replay (implementable against a fake SFU)**: run against
   an `httptest` fake LiveKit SFU enforcing `room.auto_create: false` (tracks live rooms created
   by `CreateRoom`, removes them on `DeleteRoom`, verifies HS256 JWT signature, `exp`, `sub` and
   `video.room`, and rejects joins to deleted/nonexistent rooms or mismatched claims). After each
   revocation case in 5a: (i) the server calls `DeleteRoom` (not merely `RemoveParticipant`) on
   A's issued `livekit_room` (`ky_<call_id>_e<old>`) and advances `call_sessions.epoch` and
   `livekit_room` (or ends the call) before acknowledging; if `DeleteRoom` returns 503, the
   revocation does not acknowledge, `PutCallSeat` refuses new SFU seats on the affected
   call/room's media epoch with `ErrCallCleanupPending` (and `MarkTenantPurged` refuses org purge
   for either org until cleanup drains), **while a failed cleanup of that cross-org room does not
   block starting or joining a new SFU call in a different room of either org X or org Y**; (ii)
   replaying A's previously minted JWT against the fake SFU after `DeleteRoom` fails because the
   old room no longer exists (`auto_create: false`), and replaying it against the new-epoch room
   fails because `video.room` names the old epoch; (iii) where a surviving authorized seat remains
   (e.g. session replacement), it is reminted only on the new epoch after `DeleteRoom` succeeds;
   (iv) on the KyMessages server, presenting A's peer ID or call signals from a different session
   (`session_hash` mismatch) or copying a seat/token to another session or peer ID is refused
   (`joinOwned`, `PutCallSeat`, `handleOwnedFrame`). Fails if `DeleteRoom` is replaced by
   `RemoveParticipant`, epoch advance is reverted, call/room cleanup fencing is reverted,
   `PutCallSeat` or room-call draining gates org-wide instead of by call/room, or `MarkTenantPurged`
   omits `principal_tenant_id` cleanup gating.
5c. **Stale-owner, epoch and passive session-expiry fences**: a seat cannot be issued under an
   expired lease or an old epoch, and the cleanup sweep neither drops a live cross-org seat nor
   keeps a revoked one. For session expiry specifically: join through a near-expiry session
   (asserting the minted LiveKit JWT `exp <= session.ExpiresAt`, and refusing a join when
   remaining lifetime is `<= 0` or below `minTokenTTL`), advance the database clock past
   `session.ExpiresAt` **without** sending another application request, run normal production
   reconciliation (`CleanExpiredSessions` + `PruneCallSeats` + `DrainCleanup`), and assert the
   seat is removed, `livekit.DeleteRoom` retires the old SFU room (and advances the epoch or ends
   the call), and the credential is rejected by the fake SFU (fails if `PruneCallSeats` omits
   session validity/expiry, if production reconciliation omits session-expiry cleanup +
   `DrainCleanup`, or if LiveKit JWT TTL is not clamped to `session.ExpiresAt`).
6. Org purge removes the org's seats (and, under B, messages and objects) from shared rooms and
   re-homes the room with its call rows (no lease or call session left under the purged org);
   under B the other org's objects stay under its own prefix, and a call join afterwards works.
6a. **Contact-table erasure and purge**: after `user.erased` for U, zero rows reference U in
   `contact_request_receipts.from_user` or on either side of `contact_request_deliveries`,
   `contact_cooldowns`, `cross_org_contacts` and `contact_blocks` (while other users' target-free
   `contact_request_receipts` stay intact per 2d). After org purge for X, zero rows reference X in
   `contact_request_receipts.from_org` or on either side of the other four tables, and
   `TestOrgPurgeClearsEveryErasureWorkflowTable` lists all five tables. Both fail with any
   second-column delete reverted.
7. `TestSingleTenantGolden` byte-identical; same-org rooms unchanged.
