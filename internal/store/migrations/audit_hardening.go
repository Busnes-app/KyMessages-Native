package migrations

// Migration 80 enforces unique Curve25519 and Ed25519 identity keys across
// registered E2EE devices (H-16) and records the room sequence floor captured
// when a meeting guest is admitted from the waiting room (H-29).
//
// Pre-existing databases that contain duplicate curve25519 or ed25519 keys are
// reconciled before creating the unique indexes: for each duplicate key, the
// preferred device is kept (master-cross-signed devices first, then earliest
// created_at, then lexicographically smallest (user_id, device_id)) and later
// duplicate rows are removed (cascading their one-time keys and pending mail).
const auditHardeningSchema = `
DELETE FROM e2ee_devices
WHERE EXISTS (
    SELECT 1 FROM e2ee_devices earlier
    WHERE earlier.curve25519 = e2ee_devices.curve25519
      AND (
          (earlier.master_signature <> '' AND e2ee_devices.master_signature = '')
          OR (
              (earlier.master_signature <> '') = (e2ee_devices.master_signature <> '')
              AND (
                  earlier.created_at < e2ee_devices.created_at
                  OR (earlier.created_at = e2ee_devices.created_at AND (
                      earlier.user_id < e2ee_devices.user_id
                      OR (earlier.user_id = e2ee_devices.user_id AND earlier.device_id < e2ee_devices.device_id)
                  ))
              )
          )
      )
);
DELETE FROM e2ee_devices
WHERE EXISTS (
    SELECT 1 FROM e2ee_devices earlier
    WHERE earlier.ed25519 = e2ee_devices.ed25519
      AND (
          (earlier.master_signature <> '' AND e2ee_devices.master_signature = '')
          OR (
              (earlier.master_signature <> '') = (e2ee_devices.master_signature <> '')
              AND (
                  earlier.created_at < e2ee_devices.created_at
                  OR (earlier.created_at = e2ee_devices.created_at AND (
                      earlier.user_id < e2ee_devices.user_id
                      OR (earlier.user_id = e2ee_devices.user_id AND earlier.device_id < e2ee_devices.device_id)
                  ))
              )
          )
      )
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_e2ee_devices_curve25519 ON e2ee_devices(curve25519);
CREATE UNIQUE INDEX IF NOT EXISTS idx_e2ee_devices_ed25519 ON e2ee_devices(ed25519);
ALTER TABLE meeting_guest_sessions ADD COLUMN admitted_after_seq BIGINT NOT NULL DEFAULT 0;
`
