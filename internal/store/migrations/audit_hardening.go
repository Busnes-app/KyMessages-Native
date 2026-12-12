package migrations

// Migration 80 enforces unique Curve25519 and Ed25519 identity keys across
// registered E2EE devices (H-16) and records the room sequence floor captured
// when a meeting guest is admitted from the waiting room (H-29).
const auditHardeningSchema = `
CREATE UNIQUE INDEX IF NOT EXISTS idx_e2ee_devices_curve25519 ON e2ee_devices(curve25519);
CREATE UNIQUE INDEX IF NOT EXISTS idx_e2ee_devices_ed25519 ON e2ee_devices(ed25519);
ALTER TABLE meeting_guest_sessions ADD COLUMN admitted_after_seq BIGINT NOT NULL DEFAULT 0;
`
