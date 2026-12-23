# Agent skill

## Purpose
Ships the `kymessages` skill that chat agents (OpenClaw, Hermes Agent) load to connect to
KyMessages and behave in its rooms, and fills each runtime's config block for the console.

## Ownership
Owns `kymessages/` (the skill: `SKILL.md`, `references/<runtime>.md`, and the bot's encrypted
device `scripts/kybot.py` with `scripts/requirements.txt`), `skill.go` (`go:embed`, `Config`,
`Zip`) and `tests/` (kept out of the zip). The agent routes in `internal/api` serve both.

## Local Contracts
- One folder, the agentskills `SKILL.md` format both runtimes load. Frontmatter `name` stays
  `kymessages`, equal to the folder name: Hermes skips a skill whose name differs.
- The skill holds no secret and no install-specific value; it advises the agent, and nothing
  security-relevant depends on the agent following it (scope, lock, revoke and expiry are
  server-side).
- Each `references/<runtime>.md`'s first fenced block is that runtime's config block with the
  placeholders `<SERVER_URL>`, `<ACCESS_TOKEN>`, `<OWNER>`. `Config` fills them and is the only
  source of the console's config blocks; it refuses values holding quotes, whitespace, `#`,
  `\`, `` ` `` or `$`. `Runtimes` lists the runtimes with a reference file.
- Blocks authenticate with a `kybot_` bearer token and restrict instructions to the owner
  (`dm.allowFrom` and `groupAllowFrom` in OpenClaw; `KYMESSAGES_ALLOWED_USERS` in Hermes).

- `scripts/kybot.py` (E4) is the bot's end-to-end encrypted device: its keys live only in its
  0600 state file. It re-implements no format of its own: the identity statements, fingerprint
  and `hash` follow `internal/e2eeid` (checked against `internal/e2eeid/testdata/vectors.json`),
  files follow A256GCM-STREAM v1 (`web/src/crypto/attachments.test.ts` vectors), and the device
  code follows `engine.ts` `botDeviceCode` (one vector pinned on both sides). Its trust rules are
  the browser's, decided in one stage-then-commit step per lookup (`trusted_devices`, spec §8
  invariants): TOFU-pinned self-bound master keys, only cross-signed devices on the newest
  signed list (a bot only through its owner's `kymessages.bot-devices.v1`/`.v2` list, v2 over
  each device's X-Wing key; a person's
  device cross-signed `kymessages.device.v3` over its listed X-Wing key when it lists one, and,
  once seen with a key, never trusted without exactly it, `pq_keys`, E7; room keys to a device
  with a key go only sealed, `room_key.v2`, by pyca HPKE `MLKEM768_X25519`), lists only move
  forward, a changed identity waits for `accept` (even if the server goes back to the old key),
  two keys for a first-seen user in one lookup refuse it. Room keys come only from such devices,
  or from mail a device sent while listed (its send-time cross-signature under the final key,
  owner decision 28 Nov 2026). `tests/trust_scenarios.json` is run by both `test_kybot.py` and
  `web/src/crypto/trustScenarios.test.ts`. It shows no version of a message older than one it has shown
  (`version_after`, state key `revisions` by room, sender and message, stored after every other check together with the replay claim `seen`; a missing first envelope costs only the files; `tests/edit_versions.json`, also run by `web/src/crypto/edits.test.ts`). It also pins its org and each bot's owner on first sight;
  room-key mail counts as shared only once delivered. Only `trusted_devices` pins a device's keys; the keys
  a mail carries never become a pin (`test_mail_decides_no_device_keys`). It keeps the browser's server limits (100
  per claim, query, send and mailbox page; 16 KiB text, 32 KiB sealed JSON) and its order: keys
  are saved before they are published, and mail is acknowledged only after what it delivered is
  saved. Like a browser it keeps a fallback key on the server, and `send` fails (exit 1, nothing
  posted) when no device of anyone else in the room has the room key. A message that fails any check is that
  message's error alone; an E5 edit's files come from the first envelope it names (`ref`, count).
  One command runs at a time per state file (`<state>.lock`). Change both
  sides together.

## Verification
- `go test ./agent-skill/`
- `python3 -B -m unittest discover -s agent-skill/tests` with `scripts/requirements.txt` installed
  (CI step "Bot bundle (Python)", which also runs Olm/Megolm against `web/src/crypto/pkg` via
  `tests/interop.mjs`; `KYBOT_REQUIRE_INTEROP=1` fails rather than skips without it).
- `tests/live_e2e.py` against a throwaway server (`KYBOT_LIVE_URL`, `KYBOT_LIVE_ADMIN_PASSWORD`).

## Child DOX Index
None.
