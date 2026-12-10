# Calls and direct messages across orgs (KyMessages-Native)

Status: **design for council and owner review; nothing here is built.** No build starts until
the council has reviewed it and the owner has answered §11.

Owner, 10 Dec 2026: "a test call should work across orgs". Binding owner rules: every room and
call is end-to-end encrypted with vodozemac Olm/Megolm and a user recovery key (now the
keyring key) (22 Nov); orgs live under one sign-in, each account in one org, and hosted data is
org-scoped (tenancy §1). Baseline: `origin/main` at `23ea404a`. Every `file:line` below was read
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
  `call`: key exchange, to-device mail and calls work; message and attachment routes answer
  `403 call_only_room`, and nothing is stored but the room, two member rows and call rows. It
  is what "a test call should work across orgs" needs.
- **B. Cross-org DMs with text and files (later).** The same room kind as a normal DM. It adds
  cross-org message and attachment storage, S3 prefixes and quota (§6), and is a separate
  decision.

Everything below holds for both; the rows marked **B** apply only if B is chosen. Cross-org
channels and group calls are out either way (§9).

## 2. Summary

1. A member asks for contact with someone in another org **by exact email** (§3). Nothing
   browses another org. The answer never says whether the address exists.
2. The other person accepts, declines or blocks. Only an accepted request makes a DM.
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

- The server lowercases the address and looks it up **only by exact match** in its own `users`
  table: an active `user`-role account whose org is active, directory-ready, has the
  requester's `home_region` and has external contact on. Same-org addresses take the normal DM
  path. **`GetUserByEmail` is not usable as is**: it runs `LOWER(email) = LOWER(?)`
  (`internal/store/sqlstore.go:281-287`), and the only index is a plain one on `email`
  (`migrations/migrations.go:46`), so the lookup is a scan and nothing makes an address unique.
  The build adds a new lookup, `FindExternalContactByEmail`, backed by a migration with an
  expression index on `LOWER(email)` (SQLite and PostgreSQL both support it) and the query
  written to use that exact expression. It reads `LIMIT 2` and **fails closed**: two or more
  active matches count as no match (the neutral answer), so a duplicated address can never be
  delivered to the wrong person. A unique index is not assumed, because existing rows may
  already hold duplicates; the build PR reports whether production data allows one.
- The answer is always `202 {"status":"sent"}`: for a match, no match, a duplicate address, an
  org with external contact off, another home region, a blocked pair, a cooldown, a pending
  request, or a recipient or source-org limit (§3.3), and every one spends the requester's
  daily limit. **Every request stores a row**, with a `delivered` flag the requester never
  sees, and the pending cap (§3.3) counts all of them, so neither the cap nor the requester's
  outgoing list ("Sent", one line per address, the same for every row) shows which addresses
  matched. A row that is not delivered (no match, or suppressed by a limit) is a dummy: never
  shown to anyone, and it expires like any other. The UI says:
  "If this person uses Chat in your home region and accepts requests from other organisations,
  they'll see your request." What is guaranteed is the answer, not the time: status, body,
  headers, the limit spent, the pending cap and the outgoing list are the same (§12 test 2).
  The request path does the same work for every outcome (one lookup, the same fixed set of
  limit reads and writes, one insert, no external call, no recipient-side write), so the
  residual timing gap is one indexed read; it is not claimed to be zero.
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
| New requests per requester | 20 a day, 100 pending at once; both count delivered and dummy rows alike |
| New requests per recipient | 10 delivered a day and 50 pending, over all requesters. Past either, the new row is stored as a dummy (not delivered) and the requester still gets the neutral `202` and spends their limit. So coordinated accounts cannot push real requests out of the recipient's newest-50 view or grow what the recipient sees |
| New requests per source org | 200 a day and 1,000 pending, over all its members, and 5 a day to any one recipient org. Past a limit the row is a dummy, as above |
| Stored rows | The per-requester, per-source-org and per-recipient limits count dummy rows too, so storage is bounded by them and by the 30-day lifetime; the daily sweep deletes expired rows in batches |
| Pending requests per recipient (list) | The list shows the newest 50 delivered rows; older ones stay hidden until they expire |
| Same pair after a decline | No new request for 30 days |
| Block | Permanent until the blocker unblocks. It ends the contact: the membership rows stay (each side keeps the history it already has), the DM turns read-only for both, a call in it ends, and every path that needs a live contact (§5) is refused |
| Request lifetime | 30 days, then dropped |
| Report | Block sends `contact.reported` to the staff audit log (requester's user and org IDs, no content) |

The recipient and source-org counters are read on every request, whatever the outcome (for a
miss, against the same keys with a dummy recipient), so the requester's response, limit and
list are identical whether a limit was hit or not (§12 test 2). Staff can see the counts per org
in the audit log; nothing in the request is content.

### 3.4 Accepting

Accept creates the room in one transaction with the request's status change. Its pair key is
global for a cross-org pair (`x:<lower id>:<higher id>`, unique install-wide), so a second
accept can't make a second room. (DM below means this room, whichever option §1 picks.) Either
side can **Leave** the DM. In one transaction, Leave
removes the leaver's membership and sets the request row to the terminal status `left`. If the
leaver owned the room, ownership passes to the remaining member, and the room re-homes to that
member's org with its call rows, exactly as for an erasure (§6). Talking again needs a new
request. Its accept sets the row back to `accepted` and **reuses** the pair-key DM, re-adding
the leaver as a new member: like any newcomer, they get only room keys minted after the
re-join, and the history they had stays on their own devices only. When both have left, the
DM has no members and is deleted, which frees the pair key.

## 4. Org policy

- KyIdentity owns it: an org setting **External chat and calls**, changed in the customer
  portal by the account holder behind a fresh **step-up** (re-authentication), or by a
  delegated admin only under an explicit, audited delegated permission (Q5), never by an admin
  role implicitly. Every change writes an audit row (actor, old and new value), carried in the
  directory snapshot Chat already admits orgs from (`tenant_directory`, migration 62) as
  `external_contact: bool`. Chat never reads the plan (tenancy M1).
- **Off** means: no requests out, requests in get the neutral answer, pending requests are
  dropped, and existing cross-org DMs become **read-only** for both sides (history stays; no
  new messages; calls in them end and new joins are `403 external_contact_off`). Turning it on
  again makes them writable.
- **Recommended default (Q1):** on for Personal, Couple and Family; off for Business, where
  the holder turns it on. KyIdentity applies the default by plan; Chat sees only the boolean.
  A snapshot without the field reads as off.

## 5. End-to-end encryption across orgs

Nothing gets weaker. The server still holds public keys and ciphertext only.

- **Statements already name the org.** Master, device, backup-key and device-list statements
  sign `(alg, tenant, user, …)` (`2026-11-22-e2ee-design.md:86-99`). A peer's statements are
  verified against **the peer's** org, never the viewer's.
- **A live contact, not shared membership, opens a cross-org path.** For two users in
  different orgs, a new check `LiveCrossOrgContact(a, b)` must hold: their `contact_requests`
  row is `accepted` (not `left`) and not blocked, both are still members of their pair-key DM,
  `external_contact` is on for both orgs, both orgs are active and have the same `home_region`,
  and both people are active members. It gates key query, one-time-key claims,
  to-device mail, room writes and call joins. Shared membership alone is not enough, because
  a blocked, policy-off or suspended DM keeps its member rows (§3.3, §4, §6). Same-org pairs
  keep today's `SharesRoom` check, so same-org behaviour and the single-tenant golden don't
  change.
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
| `call_seats`, `pending_call_evictions` | **Unchanged: the room's org** (`tenant_id`), plus a **new `principal_tenant_id`**: the participant's own org | Room's org |
| `contact_requests` (new) | Both users and both orgs (`from_user`, `from_org`, `to_user`, `to_org`; the `to_*` pair is empty on a dummy row). The address is kept as a keyed hash (HMAC under a server secret) for the pending-pair and cooldown lookups, plus a copy sealed (AEAD under a separate server secret) for the requester's own "Sent" list; no plaintext address is stored, and a dummy row has `from_*` only. The sealed copy is opened only for the requester's own list and is purged with the row | — |

**Why seats keep the room's `tenant_id`.** Every call fence reads `call_seats.tenant_id` as
the room's org: the owner lease join `o.tenant_id = call_seats.tenant_id`, the org-active check,
the cleanup sweep (`call_routing.go:319-323`), the epoch and eviction queue (`call_recovery.go:43`,
`:61`, `:90`; `call_routing.go:274`, `:338`; `chat.go:500`; `chat_rtc.go:585`; `erase.go:177`)
and the rule that a stale owner cannot issue seats (`internal/store/AGENTS.md`, migration 64).
Writing the participant's org there would make the external member's seat fail the lease join
(so they cannot join) or, worse, leave it unmatched by the sweep and the suspension,
erasure and eviction queries, which scope by the room's org, so a revoked person would keep a
usable SFU credential. So `tenant_id` stays the room's org and `principal_tenant_id` carries
the participant's. Rules for the new field:

- Seat issue locks the principal by `(principal_tenant_id, user_id)` and requires `users.org_id
  = principal_tenant_id`, member membership under `m.tenant_id = principal_tenant_id`, and
  `LiveCrossOrgContact` when the two orgs differ. The owner lease and room admission stay under
  `tenant_id`.
- Every revocation, per principal, matches **either** field: suspension, purge and policy-off
  of org X evict the seats where `tenant_id = X` **or** `principal_tenant_id = X`; erasure,
  offboarding, logout, session expiry and block evict by `(principal_tenant_id, user_id)` and
  `session_hash`. The cleanup sweep checks the principal's org active, user active and
  membership under `principal_tenant_id`, and the room's org and lease under `tenant_id`.
- `pending_call_evictions` keeps both fields, so the SFU cleanup survives the deletion of
  either org's rows.
- A same-org seat has `principal_tenant_id = tenant_id`, so single-org behaviour and
  `TestSingleTenantGolden` don't change. The migration backfills it from `tenant_id`.

For a same-org room every column holds the same org, so single-org rooms and single-tenant
mode don't change (`TestSingleTenantGolden` must stay byte-identical). The work is the reads:
every room route checks membership by `(member org, room, user)`, which already matches
`GetRoomMember(tenantID, …)` and `ListUserRoomIDs`, then reads the room by its ID. Roughly 40
queries in `internal/store/chat.go`, `chat_rtc.go`, `chat_push.go`, `erase.go` and
`tenancy_sync.go` move from "the caller's org" to "the room the caller is a member of".

Lifecycle:

- **Erasure of one person** (`user.erased`): as today, plus **every `contact_requests` row
  where `from_user` or `to_user` is them**, whichever side they were on, with its hashed and
  sealed address, in the same transaction. Their messages, attachments and seats
  go; ownership of a shared room passes to the remaining member (`handoverErasureRooms`), and
  the room's `tenant_id` is re-homed to that member's org in the same transaction. A call in
  the room has already ended (erasure ends the person's calls before the purge), and the
  re-home deletes the room's `call_room_owners` lease and moves its `call_sessions` rows to the
  new org in that transaction, so the next join claims a fresh lease under the room's current
  org. Nothing of the erased person's org remains in it, so no object moves.
- **Org deletion and purge**: each account the org ever had in Chat (offboarded ones
  included) is handled as an erasure, so every shared room it owns re-homes first, then the
  org's rows go by `tenant_id` as today, and every `contact_requests` row where `from_org` **or**
  `to_org` is the org (the other org's requests to it, and dummy rows it sent, included). Its
  people's messages and objects vanish from shared
  DMs, which re-home to the other org; the other side keeps its own messages.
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
  its own room (`ky_<call id>_e<epoch>`), and each token is scoped to that one room and one peer identity (`internal/rtc/livekit.go:74-97`). Identities
  are peer IDs, never an org or email. Nothing new.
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
| 2 | **KyMessages-Native server**: migration (`contact_requests`, `tenant_directory.external_contact`, global cross-org room key, `call_seats` and `pending_call_evictions` `principal_tenant_id` backfilled from `tenant_id`, the `LOWER(email)` expression index, no other column changes to existing rows); contact routes and limits; membership-based room reads; the `call` room kind (A); E2EE query, claim and mail across orgs; lifecycle (erasure re-home, purge, suspension, policy off); push. Tests: the cross-org matrix rewritten so every refusal in §1 still holds **without** an accepted contact and opens **only** with one, each with a revert proof; policy off, block, cooldown, recipient and source-org limits, and neutral-answer timing; the §12 revocation, erasure and purge tests; SQLite and PostgreSQL; golden unchanged | L, ~3-4 days (A); about a day more for B |
| 3 | **KyMessages-Native web**: add contact by email, requests list, External badge and org name, per-user org verification in the crypto client, read-only state; web/dist rebuilt | M, ~2 days |
| — | Staging: two one-person `.test` orgs in `eu-central-1`, request, accept, message, call in Chrome and Safari | 0.5 day |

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
   later org purge of the leaver's org keeps the room and the other member's rows. A new request
   after Leave reuses the DM, and the re-joined member gets no room key minted before the
   re-join. When both leave, the DM is deleted and a fresh accept makes a new one.
2. A request's answer is identical (status, body, headers, limit spent) for a match, a miss,
   a duplicated address, policy off, another home region, a block, a cooldown and a hit
   recipient or source-org limit. One requester sending 100 matching addresses and another
   sending 100 non-matching ones reach the pending cap at the same request with the same
   answer, and see identical outgoing lists.
2a. Limits: 20 accounts of one org (and 20 of different orgs) all request one recipient: the
   recipient sees at most 10 new and 50 pending, never more than the newest 50; each requester
   still sees the neutral `202`; stored rows stay within the caps (fails with each aggregate
   check reverted).
2b. Email lookup: with two active accounts on one address (differing case) the request is a
   dummy and neither is notified; the query plan uses the `LOWER(email)` index on both backends.
2c. Regions: two orgs of one install with different `home_region` get the neutral answer; a
   live contact is refused if either org's region differs at use time.
3. After accept, the two can message and call; a third user in either org sees nothing.
4. Key query lists the external user under their own org; a client given the same keys under
   another org refuses them.
5. Policy off, block, suspension and erasure each end the call and the room's writability for
   the affected side, and leave the other side's rows.
5a. **Call-seat fences**, on SQLite and PostgreSQL, each failing with its guard reverted, with
   an external member A (org X) in a room owned by org Y: A joins (seat has `tenant_id` Y,
   `principal_tenant_id` X); then, in turn, A's logout, A's session expiry, suspension of X,
   suspension of Y, offboarding or erasure of A, block, policy off, and eviction by the owner.
   After each, A's seat is gone, `pending_call_evictions` holds the cleanup, a new seat is
   refused, and the other party's seat survives where the case is not about them.
5b. **JWT replay**: after each case in 5a, the SFU token minted for A's seat is no longer
   usable (the participant is removed and a reconnect with the same token fails), and a token
   copied to another session or peer ID is refused.
5c. The stale-owner and epoch fences still hold with a cross-org seat: a seat cannot be issued
   under an expired lease or an old epoch, and the cleanup sweep neither drops a live
   cross-org seat nor keeps a revoked one.
6. Org purge removes the org's messages, seats and objects from shared rooms and re-homes the
   room with its call rows (no lease or call session left under the purged org); the other
   org's objects stay under its own prefix, and a call join afterwards works.
6a. **`contact_requests` erasure and purge**: after `user.erased` for either side, no row has
   that user in `from_user` or `to_user`, hashed and sealed address included. After org purge, no
   row has the org in `from_org` or `to_org`, dummy rows and rows other orgs sent to it
   included, and `TestOrgPurgeClearsEveryErasureWorkflowTable` lists the table. Both fail with
   the second column's delete reverted.
6b. In a call-only room (A) every message or attachment route answers `403 call_only_room`
   and no message or object row exists.
7. `TestSingleTenantGolden` byte-identical; same-org rooms unchanged.
