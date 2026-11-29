# Member-owned bots, paired as devices (owner decision D16)

Status: approved by the owner on 29 Nov 2026. Hosted KyMessages offers no bots until this
is built. It closes hostile-review M6 and L8, and the bot half of M2.

## Why

Today only the staff org's admins create bots (`POST /api/admin/agents`, `requireFreshAdmin`).
In multi mode no customer org can have one. A bot signs in with a long-lived bearer token that
an admin copies out of the console. Bot usernames are unique across the whole install, so one
org can find out, or squat, another org's bot name. Owner D16 asks for member-owned bots and MCP,
paired as devices, before hosted launch. KyNotes takes the same approach for its MCP bridge
(KyNotes `docs/superpowers/specs/2026-11-29-mcp-paired-device-design.md`).

## What stays

The E2EE model for bots does not change (e2ee-design §3, E4):

- A bot is a `bot_*` user.
- Its devices are on a list its **owner** signs (`PUT /api/v1/keys/bots/{id}/devices`).
- Members trust a bot device only through that owner-signed list.
- kybot (`agent-skill/kymessages/scripts/kybot.py`) keeps its Olm/Megolm and X-Wing code.

## The shape

1. **Who may create one.** Any active member of an org, for that org only, from Settings → Bots.
   The member is the owner. An org admin can list, revoke and delete every bot in the org.
   Self-hosted single mode keeps the existing admin-created bot flow at `/api/admin/agents`.
   Pairing is required only in multi mode, for staff and customer orgs alike.
2. **Names.** A bot's username is unique per org (`UNIQUE (org_id, username)`), shown as
   `name (bot of <owner>)`. The migration adds the per-org index and removes the install-wide
   one for bots. People's usernames follow T13 / D15 (keyed on issuer and subject) separately.
3. **Pairing, not a copied token.** The owner chooses "Add a bot" and the browser shows a one-time
   pairing code (10 minutes, single use, stored hashed). `kybot.py pair <code>` runs on the bot's
   machine:
   - it makes the device's Curve25519, Ed25519 and X-Wing keys;
   - it claims the code with their public halves;
   - it receives a device credential: random, stored hashed, never a password, and opening no
     browser session.

   The owner's browser shows the claimed device's code (`kymessages.bot-device-code.v2`, which
   covers the X-Wing key) beside the code kybot prints. The owner compares them and approves, under
   fresh sign-in. Approval is the existing vouch: the owner signs the next device list.
4. **Vouching fails closed (M2).** When the expected epoch is above 0 and the current list or
   master key does not verify, the owner's client refuses to sign. It never treats that as an
   empty list. The comparison and the device code both cover `xwing_key`. A device whose X-Wing
   key changed reads as a new device to approve.
5. **Scope.** A bot reads and writes only rooms it is a member of. The owner adds it to rooms where
   the owner may add members. A room moderator can remove it. Room keys reach it as they reach any
   member device: only through the owner-signed list, as `room_key.v2`.
6. **Expiry and revocation.**
   - A device credential expires: 90 days by default, renewed by the owner in one click.
   - Expiry is checked on every request.
   - The owner, an org admin or a room moderator (for that room) can revoke.
   - The owner leaving the org, losing their account, or the org being suspended revokes every bot
     the owner has. That path runs through the fail-closed revocation of Daybreak DB-M6: a failed
     bot revocation keeps the org's revocation pending.
7. **Hosted.** Multi mode admits bots only by device credential. The cell checks (`home_region`,
   tenant serving) apply to the bot's org as to any credential. The cross-org matrix
   (`TestMultiTenantCrossOrgUserPaths`) gains the bot device credential.

## Tests that gate it

- A member creates a bot in their own org. Creating one in another org, or one named like a bot in
  another org, reveals nothing about that org.
- A pairing code works once and only before it expires. A device that claimed it is not trusted
  until the owner approves the matching code.
- Vouching at epoch > 0 with a list that does not verify signs nothing (M2). A changed X-Wing key
  is shown as a change.
- Expiry, revocation by owner, admin or moderator, owner removal and org suspension each end the
  bot's access at once, on every replica.
- A bot reaches only rooms it is a member of.
- The cross-org matrix with the bot device credential.

- Multi mode enforces both bot caps, and only an org admin can raise them for their own org.
- Multi mode rejects bot sends that are not `e2ee_room_v1`. Single mode keeps admin-created bots
  and their existing posting behavior unchanged.

## Owner decisions (29 Nov 2026)

1. **Bot caps:** 5 per member and 50 per org by default. Both are org settings; only an org admin
   can raise them.
2. **Hosted message encoding:** In multi mode, bots must send `e2ee_room_v1`.
3. **Self-hosted:** Single mode keeps admin-created bots indefinitely, with no deprecation.
   Pairing is required only in multi mode.
