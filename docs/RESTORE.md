# KyMessages server restore

These instructions cover offline disaster recovery for the native KyMessages server using sealed
KyRecovery capsules (SQLite deployments) and the encrypted chat attachment mirror. Restore with
the published container image or a matching/newer build of this repository. Do not substitute the
upstream `ky-server-base` image: it does not include KyMessages' restore policy.

## What recovery can restore

The `ky-primitives/recoveryclient` adapter seals the server capsule:

| File | Contents |
|---|---|
| `data/ky_server.db` | SQLite snapshot: users, tenants/orgs, rooms, messages, meetings, agents, MFA state, settings, audit logs, and sealed recovery token |
| `data/encryption.key` | Deployment key needed to open stored MFA secrets and the recovery token |
| `data/attachments.key` | AES-256-GCM key that opens the encrypted attachment mirror |
| `data/vapid.key` | Web Push VAPID private key (preserved so browser push subscriptions survive key continuity checks after users re-subscribe) |
| `data/recovery.pub` | Pinned suite recovery public key, when configured |
| `config/settings.json` | App name, URL, port, and database driver for operator reference; not automatically loaded |
| `installer/*` | Sealed installer OIDC/directory credential files and path map, when installer-managed |

Attachment files are not stored inside the capsule. They live in `KY_BACKUP_DIR/attachments` as
an encrypted mirror. Copy `KY_BACKUP_DIR/attachments` off the host alongside the capsules; only
the capsule's `data/attachments.key` can decrypt them.

Custodians together can open the capsule, including its operational secrets and database snapshot.
KyRecovery cannot. The expanded capsule limit is 256 MiB (counted with tar framing; the product
reserves 1 MiB). A larger payload fails the run with its size, and the console warns from 75%.
Allow roughly 2 GiB of memory near the limit, plus scratch disk space equal to the live SQLite
database during snapshot creation.

Only SQLite capsule backup/restore is supported by `kymessages restore`. For PostgreSQL
deployments (`KY_DB_DRIVER=postgres`), use standard PostgreSQL backup/PITR tooling (`pg_dump` /
WAL archiving) alongside off-host copies of `data/encryption.key`, `data/attachments.key`,
`data/vapid.key`, and the attachment directory. Multi-tenant installs follow [Multi-tenant](#multi-tenant-ky_tenancy_modemulti).

## Restore offline

1. Obtain the intended capsule from KyRecovery using an operator session, or from the configured
   local backup directory. Product deposit tokens cannot download capsules. Record the trusted
   receipt's capsule ID, creation time, and SHA-256 digest, and verify `sha256sum backup.kycap`
   against it before restoring. Know the exact service name (`KY_APP_NAME`) used when sealed.
   After any refused attempt, restore into a fresh empty directory.
2. Obtain the ceremony's threshold number of custodian cards. Use a private terminal; do not paste
   shares into chat, argv, environment variables, or shell history. The command reads shares from
   stdin. Never regenerate the suite recovery key to make a capsule open.
3. Run `restore` into a new or empty directory:

   ```sh
   go build -o kymessages ./cmd/server
   ./kymessages restore -capsule ./backup.kycap -to ./restored -service 'KyMessages'
   ```

   Replace `KyMessages` with the capsule's exact service name (`KY_APP_NAME` at backup time).
   Paste one `ky2-...` share per line, then Ctrl-D. The command verifies the capsule, service name,
   key binding, and strict ownership/permissions on every ancestor directory up to `/` before
   extracting. A nonempty target directory is refused untouched.
4. Compare the printed authenticated manifest's capsule ID, service, creation time, recovery key ID,
   and payload hash against your trusted records. Preserve the receipt.

After extraction, `kymessages restore` verifies a nonempty SQLite file and a valid 32-byte hex
deployment key, runs migrations (refusing a database created by a newer build: restore with that
build or newer), and in one transaction invalidates all pre-backup sessions, MFA challenges,
device pairings, and Web Push subscriptions while recording `restore.grants_invalidated`. It
also marks every end-to-end encryption one-time key claimed and deletes all to-device mail: a
key claimed after the backup would otherwise be handed out again although its device already
spent it, and restored mail was already read. The claimed keys stay as tombstones, so a device
retrying an old upload cannot publish them again. Fallback keys are retired too, since a device may
have rotated past the restored one. Devices upload new one-time keys when their count runs low,
and a new fallback key when the upload response says `has_fallback_key: false`.

It also revokes every guest link, and lets every room go on where no lost message can have been;
see [Guest links, rooms and encryption after a restore](#guest-links-rooms-and-encryption-after-a-restore).

If extraction or preparation fails, extracted files are removed via directory handle and the
command exits non-zero; nothing partial is left to serve. Repeat into a fresh empty directory.

## Restore chat attachments

Restore encrypted attachments before starting the server:

```sh
./kymessages restore-attachments \
  -mirror <KY_BACKUP_DIR>/attachments \
  -data-dir ./restored/data \
  -to <KY_ATTACHMENTS_DIR>
```

`KY_ATTACHMENTS_DIR` defaults to `<data dir>/attachments`. The command creates the directory
(`0700`), reads the attachment keys referenced by `<data-dir>/ky_server.db`, and restores only
referenced blobs from the mirror (falling back to `.pruned` for blobs deleted after the capsule
was sealed, without overwriting active blobs or resurrecting unreferenced ones). Until this runs,
attachment downloads return 404.

## Return to service

- Do not run old and restored servers simultaneously behind the same origin. Stop the old process
  before cutover and preserve its data directory and logs for investigation. Never copy a snapshot
  over a running SQLite file or mix old `-wal`/`-shm` files with a restored database.
- Match the original deployment configuration deliberately:
  - Same `KY_APP_NAME`, HTTPS `KY_APP_URL`, and KyIdentity OIDC callback registration.
  - Leave `KY_TENANCY_MODE` unset or set it to `single`. If the restored database records
    `tenancy.mode=multi`, preserve it for a release that supports multi-tenant startup.
  - Use the restored `data/encryption.key`; remove any stale `KY_ENCRYPTION_KEY` override that
    disagrees with it.
  - If using LiveKit SFU (`KY_LIVEKIT_*`) or an explicit KyCalendar pair (`KY_KYCALENDAR_URL`, `KY_KYCALENDAR_SECRET_FILE`),
    restore those environment variables before starting. Active calls are not restored across
    restarts; members can rejoin rooms immediately.
  - Keep restored key files private (`0600`) and data directories `0700`.
- All users must sign in freshly and re-enable browser push notifications if desired; sessions,
  MFA challenges, device pairings, and push subscriptions from before the backup are invalidated.
- Send new guest links (below).
- Review changes after the capsule timestamp using surviving audit logs and KyIdentity records:
  offboarded accounts, suspended orgs, passwords, or MFA enrollments may be newer than the
  snapshot. Resolve stale access before reopening traffic, then create a fresh sealed backup.

## Guest links, rooms and encryption after a restore

`kymessages restore` and `kymessages invalidate-grants` both do this. Check the server's clock first:
rooms are numbered from the time of the restore.

- **Update the apps after a restore**, before people use them again: an older app doesn't put anything
  back.
- **Every guest link stops working**, because one that was taken back after the backup would work
  again. Tell people to send new links: a link made in a channel is made again there, and a meeting
  from KyCalendar gets new ones when KyCalendar next sends that meeting, after a change to it. Also check whether each
  organization still allows guests as it should: the setting is the backup's.
- **Every room goes on at a much higher message number** (the time in milliseconds instead of the
  next count), so that apps that were open before the restore ask for the new messages. Everything
  restored counts as read. An export says at that place that the server was restored.
- **The period between the backup's newest message and the restore is recorded** (the setting
  `restore.lost_periods`; a later restore adds its own). `POST /api/v1/messages/state` answers `lost`
  for a message from that time that the server does not have, when the request names its room
  (`room_ids`) and the person is a member there, so apps can keep their own copy and say so instead of
  taking it for deleted.
- **People keep their devices.** A device remembers the newest signed list of its owner's devices and
  the newest set of checked colleagues, and puts both back when it is next opened, just as they were
  signed. Until then colleagues who saw the newer list go by that one. Each device also starts new
  keys for sending, and within some minutes reads the key backup once more and adds the keys it lost,
  at most once a day.
- **A device that was removed after the backup stays removed** for every device that saw the removal:
  the owner's put the newer list back, and take the device off again should it return; colleagues
  never send to it. If no device of the owner saw the removal, the device is on the list again: check
  the list under Settings, and remove it once more. **Known limit:** the first list signed after a
  restore has a much higher number, and colleagues can't tell from it whether a device is missing
  because it was removed or because its addition was lost. They send nothing to a device that is not on
  the newest list, but only the owner's device that did the removal remembers it for good.
- **A device added after the backup, which no other device had seen,** joins again when it is opened.
- **Encryption that somebody set up or reset after the backup** comes back when they next open the app
  on a device that has it. That needs a sign-in from the last minutes: if theirs is older, the app asks
  them to confirm it's them, and takes on nothing older meanwhile. After a reset, only the device where
  they did it puts the new one back, and never over one that they made in the meantime. Without such a
  device they set it up again, and their colleagues accept the change.
- **Owners check the devices of their bots again**, once the bot has its new token. The number of a
  bot's list rises by up to 100,000 with each restore. A browser signs it up to 1,000,000,000, which
  is 10,000 restores; beyond that it refuses, and the bot has to be made anew.

## Multi-tenant (`KY_TENANCY_MODE=multi`)

Multi mode runs several replicas on one PostgreSQL database. The capsule scheduler is off there
(backup status says so), and `kymessages restore` does not apply. In this order (details below):

1. Stop every replica, including any that still uses the database this one replaces.
2. Restore PostgreSQL, and make sure that the shared secrets are the ones that belong to it.
3. Check the clock of the database server.
4. Run `kymessages invalidate-grants -replicas-stopped`.
5. Run `kymessages resume-storage-reports -replicas-stopped`.
6. Compare the attachments. `kymessages adopt-attachments -replicas-stopped` only reports; **finish the step
   with a second run before you go on:**
   - The same bucket: if the report counts files that the database does not know, run it again with
     `-confirm -hide-without-row <number>`. Leave that out only while a restore to a later time is still
     possible, and then repeat step 6 with every replica stopped once that is decided
     ([The same bucket](#files-after-a-restore-with-the-same-bucket)).
   - Another bucket: run it again with `-confirm`, always, to record the new version numbers
     ([Files in another bucket](#files-in-another-bucket)).
7. Start the replicas. If step 6 counted files of organizations that the database does not know, stop them
   again later and repeat step 6 ([when](#files-after-a-restore-with-the-same-bucket)).

- **Database.** Back it up with PostgreSQL tooling: continuous WAL archiving plus base backups,
  copied off-host. Restore with the same tooling (point-in-time recovery), into a database no
  replica is using.
- **Shared secrets.** `KY_SESSION_SECRET`, `KY_ENCRYPTION_KEY` (or the shared
  `data/encryption.key`) and `KY_VAPID_PRIVATE_KEY` (or the shared `data/vapid.key`) live in the
  operator's secret store, never next to the database backup. A restored database needs the same
  encryption key, or stored TOTP secrets cannot be read. Multi mode never mints these at start.
- **Attachments.** Hosted multi mode requires S3-compatible object storage, with no disk-volume
  fallback. Public release builds refuse multi startup; the private `kyhosted` build runs it.
  Step 6 compares them with the restored database.
  A restored database may hold
  `retained_attachment_versions` rows whose versions the bucket has since removed, or rows the
  restore brought back after the expiry sweep released them. The sweep reconciles both: it
  releases a row's charge only once a version listing shows the version gone. If the restore
  made a *different* version current under the key, the sweep leaves it alone and counts it as
  `unexpected` in its log line, keeping it charged and findable by erasure until an operator
  resolves it. If it made the recorded version itself current again with no live attachment
  row, the sweep cannot tell that from a hide that failed: it writes a delete marker over it
  again, which starts the bucket's 32-day clock. Under lifecycle erasure (hosted) a restore can
  also bring back queued deletes and unpurged orgs whose objects the bucket has since removed;
  the sweep and the org purge confirm removal by listing versions and then finish them, and an
  object a restore made current again under a queued erasure is hidden again. The capsule attachment mirror remains
  single-tenant only. Org-layout disk/store-ID tests are internal migration checks, not a hosted
  backup or rolling-upgrade procedure.
- **Return to service.** Stop every replica before the restore, then start them all. Migrations
  take a PostgreSQL advisory lock, so replicas starting together apply each migration once.
  Restart every replica after any restore, including one made underneath running replicas: the
  server cannot detect a PostgreSQL restore, and every replica re-reads KyIdentity's org and
  erased lists in full before it serves, so deletions and erasures the restore undid are applied
  again. A replica refuses to start when KyIdentity cannot answer and the restored database's
  last recorded sync (`tenancy.kyidentity_synced_at`) is absent or older than 24 hours.
- **Restored grants.** A restored database still holds sessions, pairings, bot tokens, cached
  storage pool grants, active customer org flags, and a pre-restore `tenancy.kyidentity_synced_at`
  timestamp that may be newer than 24 hours. Before starting any replica, run
  `kymessages invalidate-grants -replicas-stopped` once with the same environment (without the flag,
  which confirms that every replica is stopped, it prints its usage and does not open the database; in
  single mode it refuses while the server runs instead). It does what `restore` does for
  a capsule: deletes sessions, MFA challenges, device pairings, push subscriptions and meeting
  guest sessions, revokes every guest link and lets rooms go on past the lost messages
  ([above](#guest-links-rooms-and-encryption-after-a-restore)), ends active calls, revokes bot tokens, clears KyIdentity sync freshness and
  cursors (`tenancy.kyidentity_synced_at`, `tenancy.full_sync_at`, `tenancy.orgs_revision`,
  `tenancy.erased_revision`), marks active customer orgs suspended until a fresh KyIdentity sync
  completes (leaving the default/staff orgs, deleted org tombstones, and `erased_subjects`
  intact), clears cached storage pool ceilings/expiry (preserving `pool_seq` and
  `pool_required_seq`), and audits `restore.grants_invalidated`. Even a backup younger than 24
  hours therefore fails closed offline until KyIdentity answers. Users sign in again.
  It also closes the active call server (`KY_CALL_SERVERS_FILE`): before you open one, restart
  LiveKit on every server that may still run calls ([Call_Servers.md](Call_Servers.md)).
  Run the next step too, still with every replica stopped. Then review the audit trail and KyIdentity for offboarding and org changes after the restore
  point, as above.
- **Storage reports.** Each org's storage reports to KyIdentity are numbered, and KyIdentity keeps
  the highest number. A restored database counts from an older one, so KyIdentity answers that its
  reports are out of date: the log says `[POOL] ALERT: report sequence requires offline operator
  reconciliation`, and that org's uploads stop with 503 `pool_unavailable`. With every replica
  stopped, including any that still uses the database this one replaces, run

  ```sh
  kymessages resume-storage-reports -replicas-stopped
  ```

  once with the same environment. For every org at once it raises the number to the current time in
  milliseconds (or keeps a higher one), clears the mark and what was left of the old storage grant,
  and audits `restore.storage_reports_resumed`. Then start the replicas: an org's uploads
  resume once KyIdentity accepts a report. If KyIdentity holds a number above the database's clock
  (that clock is behind, or was ahead before the restore), it refuses the first report once more, the
  same log line returns, and the number it holds is now recorded. Stop every replica, run the command
  again, which starts from that number, and start them. It is safe to repeat. No replica does this by itself, because one left
  running on an old database would then overwrite the current usage: keep such a replica stopped.

### Files after a restore with the same bucket

Files that were sent after the backup are still in the bucket, but the restored database does not know
them. Nobody can open them, and no sweep finds them: without this step they stay until their
organization is deleted, even if the person who sent them is deleted before. With every replica stopped
and the restored database in place:

```sh
kymessages adopt-attachments -replicas-stopped                                          # only reports
kymessages adopt-attachments -replicas-stopped -confirm -hide-without-row <number>      # hides them
```

- **The report** changes nothing. "Files the database does not know" is the number that the second
  command needs; it refuses any other. If it is 0, there is nothing to hide now. You are done only if
  "Files of organizations it does not know" is 0 too; if not, see below.
- **Never confirm while a restore to a later time is still possible:** that database may know these files.
  Confirm only when it is decided that this restored database stays. If you wait, note it down: the step
  needs every replica stopped again.
- **"Files there but hidden"** are files that were deleted after the backup. Their messages are back, and
  their downloads fail. The command ends with an error because of them, also after it hid the others
  ("Recorded." shows that it did). **Decide before the first replica starts:** as a rule they stay deleted,
  because somebody deleted them. If the restore is there to undo a deletion, bring back every file you need
  first: its content is in the bucket under the delete marker, for 32 days from the deletion. The app's key
  can't do that; the bucket's administrator removes the marker, and the next run counts the file as found.
  After the 32 days it is lost, and the report counts it as "Files missing in the bucket".
- **"The bucket has none of the files the database knows":** check the bucket and the prefix first. If they
  are right and all of these files were deleted after the backup, go on with the second command: it opens
  one of the files the database does not know, and hides nothing if it can't.
- **"Files of organizations it does not know"** belong to organizations that are newer than the backup. The
  directory brings those back when the first replica starts, without their old messages. If the number is
  not 0, start the replicas (step 7), stop every one of them once the organizations have been read, and run
  this step once more: the files now count as files the database does not know. "Ready" is not enough: if
  the log says `start-up read still running` or `KyIdentity read failed at start`, wait for
  `background start-up read finished`, or restart a replica once KyIdentity answers. Note the second run
  down, because nothing reminds you. What still counts here after it belongs to an organization that was
  not read yet or that KyIdentity does not list; nothing of it is hidden.
- **Hiding cannot be undone after 32 days.** The command writes a delete marker, and the bucket's
  lifecycle rule removes the content 32 days later. After that no database and no backup of one brings the
  files back.

### Files in another bucket

KyMessages finds a file by its address and records the object's version number, which the storage uses
to end the charge of deleted files. A copied object gets a new number. After the attachments moved to
another bucket, in this order:

1. **The new bucket.** Before the first file is copied it needs versioning, a lifecycle rule that
   removes noncurrent versions after 32 days (and then the delete marker left alone), and the policy of
   the app's key: read and write objects, list versions, write delete markers, never delete a version.
   Without the rule, nothing that is hidden is ever removed.
2. **Every file.** Copy all objects under `KY_ATTACHMENTS_S3_PREFIX` with their addresses
   unchanged (`<prefix>/cells/<cell>/orgs/<organization>/att/<key>`) into that
   bucket. The step refuses files copied before versioning was on, and they have to be copied again.
   Keep `KY_ATTACHMENTS_S3_SEAL_KEY_FILE`: a file opens only with that key, at that address. Without
   the old versions and delete markers, a file that was deleted may be visible in the copy again; the
   next step hides it.
3. **Then the step**, with every replica stopped, the restored database in place, and the
   `KY_ATTACHMENTS_S3_*` settings naming the new bucket:

   ```sh
   kymessages adopt-attachments -replicas-stopped            # compares and changes nothing
   kymessages adopt-attachments -replicas-stopped -confirm   # records the numbers
   ```

   First compare the bucket and the prefix it prints with the ones you copied to. It opens one file of
   each organization, to show that key and address are right. Files that are missing or have another
   size are counted, and the command then ends with an error: copy them and run it again. Go on without
   them only if they are lost; their downloads fail. "There but hidden" is a file the database still
   needs whose newest entry in the bucket is a delete marker: its content is underneath. Copy that file
   once more, so that it is the newest again.

   With `-confirm` it also hides the files of messages that were deleted before, and every file of a
   deleted organization, so that the bucket's lifecycle rule removes them.
4. **Files the database does not know** are only counted. They were sent after the backup, or belong to
   people who were erased or to data that was removed for good, and came along with the copy. Hiding
   them is the normal end: add `-hide-without-row <number>` to `-confirm`, with the number the command
   showed. Never do it while a restore to a later time is still possible: that database may know them.
   It hides exactly the files it counted and never deletes a version. If it found no file that the
   database does know, it first opens one of the others, to show that bucket and key are right. For files
   of organizations the database does not know, see
   [The same bucket](#files-after-a-restore-with-the-same-bucket).
5. **Before you give up the old bucket,** run it once with `-verify`: it reads every file and compares
   its checksum. That takes as long as downloading everything.
6. **Then the first replica.** An organization's files must not change while the step runs.

It is safe to repeat, and audits `restore.attachments_adopted`.

## Installer-managed console

When the restored database retains installer configuration, restore the sealed
`installer/client.secret` and `installer/directory.secret` files to their recorded protected paths
from `installer/credential-paths.json` (`0600`, process-owned) before restarting the server. See
[INSTALLER_SETUP.md](INSTALLER_SETUP.md).

## Verification

`go test -race ./cmd/server ./internal/store ./internal/backup/...` verifies a 2-of-3 capsule
round trip, wrong-service/key/threshold refusals, restored-grant invalidation, attachment mirror
restoration, and cleanup on failed preparation. `backup-drill` validates capsule sealing and
restore readiness with a disposable key; a periodic controlled restore using real custodian cards
remains an operator responsibility.
