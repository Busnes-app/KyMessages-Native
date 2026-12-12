package migrations

// Rank both key families against the original registrations. An earliest-time
// tie is only resolvable within one account, where device ID breaks the tie.
// The named check stops the transaction before any device or dependent is lost.
const auditHardeningSchema = `
CREATE TEMP TABLE audit_key_owners (
    user_id VARCHAR(64) NOT NULL,
    device_id VARCHAR(64) NOT NULL,
    owners INTEGER NOT NULL CONSTRAINT unambiguous_earliest_device_owner CHECK (owners = 1)
);
INSERT INTO audit_key_owners (user_id, device_id, owners)
SELECT MIN(user_id), MIN(device_id), COUNT(DISTINCT user_id)
FROM (
    SELECT user_id, device_id, 'curve' AS family, curve25519 AS identity_key,
           RANK() OVER (PARTITION BY curve25519 ORDER BY created_at) AS priority
    FROM e2ee_devices
    UNION ALL
    SELECT user_id, device_id, 'ed', ed25519,
           RANK() OVER (PARTITION BY ed25519 ORDER BY created_at)
    FROM e2ee_devices
) ranked
WHERE priority = 1
GROUP BY family, identity_key;

-- A device must retain both keys.
DELETE FROM e2ee_devices WHERE (user_id, device_id) NOT IN (
    SELECT user_id, device_id FROM audit_key_owners
    GROUP BY user_id, device_id HAVING COUNT(*) = 2
);
DROP TABLE audit_key_owners;
CREATE UNIQUE INDEX IF NOT EXISTS idx_e2ee_devices_curve25519 ON e2ee_devices(curve25519);
CREATE UNIQUE INDEX IF NOT EXISTS idx_e2ee_devices_ed25519 ON e2ee_devices(ed25519);

-- Both native producers used mtg_ plus a UUIDv7 and a native invitation key. KyCalendar uses a 32-character
-- opaque ID and may intentionally have no windows. Ownership can change, so
-- use the original meeting ID and room creation time, not the current owner.
INSERT INTO meeting_windows (tenant_id, meeting_id, starts_at, ends_at)
SELECT m.tenant_id, m.id, r.created_at, r.created_at + 86400000
FROM meetings m JOIN rooms r ON r.tenant_id = m.tenant_id AND r.id = m.room_id
WHERE substr(m.id, 1, 4) = 'mtg_'
  AND substr(m.id, 5) LIKE '________-____-7___-____-____________'
  AND EXISTS (SELECT 1 FROM meeting_guests g WHERE g.tenant_id = m.tenant_id AND g.meeting_id = m.id
              AND (g.guest_key = 'guest-1' OR g.guest_key LIKE 'invite-________'))
  AND NOT EXISTS (SELECT 1 FROM meeting_windows w WHERE w.tenant_id = m.tenant_id AND w.meeting_id = m.id);

-- Only the reusable channel meeting has a source. Legacy guest rooms
-- were independent and did not record which channel created them.
ALTER TABLE meetings ADD COLUMN source_room_id VARCHAR(64);
CREATE UNIQUE INDEX idx_meetings_source_room ON meetings(tenant_id, source_room_id)
    WHERE source_room_id IS NOT NULL;

ALTER TABLE meeting_guest_sessions ADD COLUMN admitted_after_seq BIGINT NOT NULL DEFAULT 0;
UPDATE meeting_guest_sessions
SET admitted_after_seq = (
    SELECT r.last_seq FROM rooms r
    WHERE r.tenant_id = meeting_guest_sessions.tenant_id AND r.id = meeting_guest_sessions.room_id
)
WHERE status = 'admitted';
`
