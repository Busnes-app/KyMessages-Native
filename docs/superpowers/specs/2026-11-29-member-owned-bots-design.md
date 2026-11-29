# Member-owned bots, paired as devices (owner decision D16)

Status: approved by the owner on 29 Nov 2026; implementation pending. Hosted KyMessages
must not offer bots until this is built. The implementation addresses hostile-review M6
and L8, and the bot half of M2.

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
   The member is the bot's owner. The verified customer account holder can list, revoke and
   delete bots for their own org through the customer portal. This does not let the holder
   sign a device list on behalf of its owner.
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
   - The bot owner or their org's verified account holder can revoke the credential. A room
     moderator can remove the bot from that room, not revoke its org-wide credential.
   - The owner leaving the org, losing their account, or the org being suspended revokes every bot
     the owner has. That path runs through the fail-closed revocation of Daybreak DB-M6: a failed
     bot revocation keeps the org's revocation pending.
7. **Hosted.** Multi mode admits bots only by device credential. The cell checks (`home_region`,
   tenant serving) apply to the bot's org as to any credential. The cross-org matrix
   (`TestMultiTenantCrossOrgUserPaths`) gains the bot device credential.

## Customer portal boundary

Org-wide bot actions require a verified KyIdentity sign-in to the portal and confirmation
that the subject is the current account holder of that active customer org. A billing-only
sign-in link or an ordinary KyMessages session does not confer that authority. Staff are
not part of this flow, and no KyIdentity bot-admin grant is added.

The portal-to-KyMessages authorization contract is not built. Before enabling hosted bots,
prove that requests are bound to the current holder, the target org and the portal, and
that missing or invalid proof is refused. KyIdentity's existing holder-token check for
member writes does not itself authorize actions in KyMessages.

## Tests that gate it

- A member creates a bot in their own org. Creating one in another org, or one named like a bot in
  another org, reveals nothing about that org.
- A pairing code works once and only before it expires. A device that claimed it is not trusted
  until the owner approves the matching code.
- Vouching at epoch > 0 with a list that does not verify signs nothing (M2). A changed X-Wing key
  is shown as a change.
- Expiry, credential revocation by the owner or verified account holder, owner removal and org
  suspension each end the bot's access at once, on every replica.
- A bot reaches only rooms it is a member of. A moderator's removal ends access to that room.
- The cross-org matrix includes the bot device credential.
- Multi mode enforces both caps. The verified holder can manage bots and raise caps in their own
  org only. Refuse a former holder, another org's holder, ordinary members, staff and billing-only
  sessions on these org-wide operations.
- Multi mode rejects bot sends that are not `e2ee_room_v1`. Single mode keeps admin-created bots
  and their existing posting behavior unchanged.

## Owner decisions (29 Nov 2026)

1. **Bot caps:** 5 per member and 50 per org by default. Both are org settings; only the
   verified customer account holder can raise them, for their own org through the customer portal.
2. **Hosted message encoding:** In multi mode, bots must send `e2ee_room_v1`.
3. **Self-hosted:** Single mode keeps admin-created bots indefinitely, with no deprecation.
   Pairing is required only in multi mode.
